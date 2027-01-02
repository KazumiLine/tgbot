package pipeline

import (
	"context"
	"strings"
	"testing"

	"tgagent/internal/core"
	"tgagent/internal/dispatch"
)

// Group mandate relaxation: in a group, the triggering message also
// counts as an explicit mandate when the per-message addressee
// judgment selected it as the turn target, or when the configured
// operator sent it. @mention / reply-to-bot keep working.

func cursorDispatchMandate(t *testing.T, svc *Service, tc core.ToolContext) (*dispatch.Mandate, error) {
	t.Helper()
	brief := authzBrief("請 Cursor 修改")
	brief.FullAccess = true
	out, err := svc.dispatchTaskTool(context.Background(), tc, brief, "cursor", 0)
	if err != nil {
		return nil, err
	}
	id := ""
	for _, f := range strings.FieldsFunc(out, func(r rune) bool {
		return !(r == '_' || r == '-' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'))
	}) {
		if strings.HasPrefix(f, "task_") || len(f) >= 8 {
			id = f
			break
		}
	}
	reg := svc.dispatchRegistry()
	tasks, _ := reg.ListTasks("a1", tc.ChatID, 50)
	var newest *dispatch.Task
	for _, tk := range tasks {
		if tk.Kind == dispatch.KindCursor && (newest == nil || tk.CreatedAt >= newest.CreatedAt) {
			newest = tk
		}
	}
	if newest == nil {
		t.Fatalf("no cursor task created, ack=%q id=%q", out, id)
	}
	m, merr := reg.GetMandate(newest.ID)
	if merr != nil {
		t.Fatalf("mandate: %v", merr)
	}
	return m, nil
}

func groupMemberTC() core.ToolContext {
	return core.ToolContext{AccountID: "a1", ChatID: -200, ChatType: "supergroup",
		SenderID: 42, SenderName: "Member", Initiator: "member", FullAccess: true, TriggerMsgID: 501}
}

func TestGroupMandateSelectedOpenQuestionCanDispatchCursor(t *testing.T) {
	svc := authzSvc(t)
	addChatPolicy(t, svc, -200, 1, 1)
	tc := groupMemberTC()
	tc.JudgmentSelected = true // open_question, in_scope, not already_handled, selected
	m, err := cursorDispatchMandate(t, svc, tc)
	if err != nil {
		t.Fatalf("selected open question refused cursor: %v", err)
	}
	if m.Strength != dispatch.StrengthExplicit || m.Scope != dispatch.ScopeCursor {
		t.Fatalf("mandate=%+v want explicit/cursor", m)
	}
	svc.WaitSubagents()
}

func TestGroupMandateUnselectedMessageCannotDispatchCursor(t *testing.T) {
	svc := authzSvc(t)
	addChatPolicy(t, svc, -200, 1, 1)
	tc := groupMemberTC() // not mentioned, not selected, not operator
	brief := authzBrief("請 Cursor 修改")
	brief.FullAccess = true
	if _, err := svc.dispatchTaskTool(context.Background(), tc, brief, "cursor", 0); err == nil ||
		(!strings.Contains(err.Error(), "cursor dispatch requires explicit authorization") && !strings.Contains(err.Error(), "full_access denied")) {
		t.Fatalf("unselected group message cursor err=%v want explicit authorization refusal", err)
	}
	if tasks, _ := svc.dispatchRegistry().ListTasks("a1", -200, 10); len(tasks) != 0 {
		t.Fatalf("refused cursor dispatch created tasks: %d", len(tasks))
	}
	// Full-permission background task is narrowed, not explicit.
	taskID := dispatchAndParse(t, svc, tc, "未選中的訊息")
	svc.WaitSubagents()
	m, err := svc.dispatchRegistry().GetMandate(taskID)
	if err != nil || m.Strength != dispatch.StrengthInferred {
		t.Fatalf("unselected mandate=%+v err=%v want inferred", m, err)
	}
}

func TestGroupMandateOperatorMessageCanDispatchCursor(t *testing.T) {
	svc := authzSvc(t)
	addChatPolicy(t, svc, -200, 1, 1)
	tc := groupMemberTC()
	tc.SenderID = 100 // configured operator (accounts.operator_user_id)
	tc.SenderName = "Boss"
	tc.Initiator = "operator"
	m, err := cursorDispatchMandate(t, svc, tc)
	if err != nil {
		t.Fatalf("operator group message refused cursor: %v", err)
	}
	if m.Strength != dispatch.StrengthExplicit || m.Scope != dispatch.ScopeCursor {
		t.Fatalf("mandate=%+v want explicit/cursor", m)
	}
	svc.WaitSubagents()
}

func TestGroupMandateToBotJudgmentCanDispatchCursor(t *testing.T) {
	svc := authzSvc(t)
	addChatPolicy(t, svc, -200, 1, 1)
	tc := groupMemberTC()
	tc.JudgmentSelected = true // label to_bot selected as target
	m, err := cursorDispatchMandate(t, svc, tc)
	if err != nil {
		t.Fatalf("to_bot selected message refused cursor: %v", err)
	}
	if m.Strength != dispatch.StrengthExplicit {
		t.Fatalf("mandate=%+v want explicit", m)
	}
	svc.WaitSubagents()

	// @mention still counts without any judgment.
	mentioned := groupMemberTC()
	mentioned.Mentioned = true
	m, err = cursorDispatchMandate(t, svc, mentioned)
	if err != nil || m.Strength != dispatch.StrengthExplicit {
		t.Fatalf("mention mandate=%+v err=%v want explicit", m, err)
	}
	svc.WaitSubagents()
}

func TestGroupMandateSelectedFlagIgnoredOutsideGroups(t *testing.T) {
	svc := authzSvc(t)
	// Non-accepted group stays ignore even if flagged.
	tc := core.ToolContext{AccountID: "a1", ChatID: -300, ChatType: "supergroup",
		SenderID: 43, Initiator: "member", JudgmentSelected: true}
	if _, err := svc.dispatchTaskTool(context.Background(), tc, authzBrief("x"), "subagent", 0); err == nil ||
		!strings.Contains(err.Error(), "admission ignore") {
		t.Fatalf("non-accepted group err=%v want admission ignore", err)
	}
}

func TestGroupMandateJudgmentTiedToSelectedTarget(t *testing.T) {
	labels := map[int]addresseeLabel{
		1: {ID: 1, Label: labelToPerson},
		2: {ID: 2, Label: labelOpenQuestion, InScope: true},
		3: {ID: 3, Label: labelOpenQuestion, InScope: true, AlreadyHandled: true},
		4: {ID: 4, Label: labelOpenQuestion, InScope: false},
	}
	for id, want := range map[int]bool{1: false, 2: true, 3: false, 4: false} {
		if got := labels[id].qualifies(); got != want {
			t.Errorf("label %d qualifies=%v want %v", id, got, want)
		}
	}
	if !(addresseeLabel{Label: labelToBot}).qualifies() {
		t.Error("to_bot must qualify")
	}
}
