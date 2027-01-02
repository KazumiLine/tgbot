package pipeline

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/dispatch"
)

// Authz wiring tests (docs/design/002/003): pipeline dispatch entry
// points classify admission, record mandates/subscriptions, gate
// inferred work under observe, revalidate on resume, and route
// follow-ups — through the real tool/message entry points.

func authzSvc(t *testing.T) *Service {
	t.Helper()
	fr := &steeringFakeRunner{}
	fr.onRun = func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "完成"}, nil
	}
	svc, _ := setupDispatchSvc(t, fr)
	return svc
}

func authzBrief(goal string) dispatch.Brief {
	return dispatch.Brief{Goal: goal, DoneCriteria: "給結論", OutputFormat: "摘要"}
}

func dispatchAndParse(t *testing.T, svc *Service, tc core.ToolContext, goal string) string {
	t.Helper()
	out, err := svc.dispatchTaskTool(context.Background(), tc, authzBrief(goal), "subagent", 0)
	if err != nil {
		t.Fatalf("dispatch %q: %v", goal, err)
	}
	var parsed struct {
		TaskID string `json:"task_id"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil || parsed.TaskID == "" {
		t.Fatalf("dispatch ack %q err=%v", out, err)
	}
	return parsed.TaskID
}

func addChatPolicy(t *testing.T, svc *Service, chatID int64, accepted, fullAccess int) {
	t.Helper()
	_, err := svc.Store.DB().Exec(`INSERT INTO chat_policies(account_id,chat_id,accepted,full_access,selective,rules,lookback_count,created_at)
		VALUES('a1',?,?,?,0,'',0,'2026-01-01T00:00:00Z')
		ON CONFLICT(account_id,chat_id) DO UPDATE SET accepted=excluded.accepted, full_access=excluded.full_access`,
		chatID, accepted, fullAccess)
	if err != nil {
		t.Fatal(err)
	}
}

// Operator DM dispatch: explicit mandate + owner subscription.
func TestAuthzWiringOperatorDispatchMandateSubscription(t *testing.T) {
	svc := authzSvc(t)
	tc := core.ToolContext{AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, SenderName: "Boss", Initiator: "operator", FullAccess: true}
	taskID := dispatchAndParse(t, svc, tc, "研究授權接線")
	svc.WaitSubagents()

	reg := svc.dispatchRegistry()
	m, err := reg.GetMandate(taskID)
	if err != nil {
		t.Fatalf("mandate: %v", err)
	}
	if m.Strength != dispatch.StrengthExplicit || m.Source != dispatch.SourceOperatorDM ||
		m.Scope != dispatch.ScopeFullAccess {
		t.Fatalf("mandate=%+v want explicit/operator_dm/full_access", m)
	}
	subs, err := reg.ListSubscriptions(100)
	if err != nil || len(subs) != 1 {
		t.Fatalf("subscriptions=%+v err=%v", subs, err)
	}
	if subs[0].TaskID != taskID || subs[0].Owner != 100 || subs[0].ContextOnly {
		t.Fatalf("subscription=%+v want owner=100 follow-up", subs[0])
	}
}

// Member ambient in a full-access accepted group: inferred, brief
// narrowed to standard scope, acceptance decision recorded. Member
// addressing: explicit. Non-accepted group member: ignore, refused.
// Bot sender: capped inferred even when addressing.
func TestAuthzWiringAdmissionClassification(t *testing.T) {
	svc := authzSvc(t)
	addChatPolicy(t, svc, -200, 1, 1) // accepted, full_access
	reg := svc.dispatchRegistry()

	ambient := core.ToolContext{AccountID: "a1", ChatID: -200, ChatType: "supergroup",
		SenderID: 42, SenderName: "Member", Initiator: "member", FullAccess: true}
	taskID := dispatchAndParse(t, svc, ambient, "ambient 工作")
	svc.WaitSubagents()
	task, err := reg.GetTask(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if task.FullAccess {
		t.Fatal("inferred dispatch inherited full_access")
	}
	m, err := reg.GetMandate(taskID)
	if err != nil || m.Strength != dispatch.StrengthInferred ||
		m.Source != dispatch.SourceAcceptedChat || m.Scope != dispatch.ScopeStandard {
		t.Fatalf("ambient mandate=%+v err=%v", m, err)
	}
	decisions, err := reg.ListDecisions("a1", 10)
	if err != nil || len(decisions) == 0 || decisions[0].Source != dispatch.SourceAcceptedChat ||
		!decisions[0].WouldAccept {
		t.Fatalf("inferred acceptance decision not recorded: %+v err=%v", decisions, err)
	}

	addressing := ambient
	addressing.Mentioned = true
	taskID = dispatchAndParse(t, svc, addressing, "addressing 工作")
	svc.WaitSubagents()
	m, err = reg.GetMandate(taskID)
	if err != nil || m.Strength != dispatch.StrengthExplicit || m.Scope != dispatch.ScopeFullAccess {
		t.Fatalf("addressing mandate=%+v err=%v want explicit/full_access", m, err)
	}

	// Non-accepted group: ignore strength, dispatch refused, no task.
	outsider := core.ToolContext{AccountID: "a1", ChatID: -300, ChatType: "supergroup",
		SenderID: 43, Initiator: "member", Mentioned: true}
	if _, err := svc.dispatchTaskTool(context.Background(), outsider,
		authzBrief("不該派工"), "subagent", 0); err == nil ||
		!strings.Contains(err.Error(), "admission ignore") {
		t.Fatalf("group_other dispatch err=%v want admission ignore", err)
	}
	if tasks, _ := reg.ListTasks("a1", -300, 10); len(tasks) != 0 {
		t.Fatalf("ignore dispatch created tasks: %+v", tasks)
	}

	// Bot sender (people username ends in "bot"): inferred cap.
	if err := svc.Memory.TouchPersonSeen("a1", 777, "HelperBot", "helper_bot"); err != nil {
		t.Fatal(err)
	}
	bot := core.ToolContext{AccountID: "a1", ChatID: -200, ChatType: "supergroup",
		SenderID: 777, SenderName: "HelperBot", Initiator: "member",
		FullAccess: true, Mentioned: true}
	taskID = dispatchAndParse(t, svc, bot, "bot 工作")
	svc.WaitSubagents()
	m, err = reg.GetMandate(taskID)
	if err != nil || m.Source != dispatch.SourceBot || m.Strength != dispatch.StrengthInferred ||
		m.Scope != dispatch.ScopeStandard {
		t.Fatalf("bot mandate=%+v err=%v want bot/inferred/standard", m, err)
	}
}

// Observe mode: inferred (routine) dispatch records a would-accept
// decision and creates nothing; explicit operator dispatch is not
// gated. Back to auto, the same routine dispatch proceeds.
func TestAuthzWiringObserveGatesInferredDispatch(t *testing.T) {
	svc := authzSvc(t)
	reg := svc.dispatchRegistry()
	if _, err := reg.SetPolicy(dispatch.AcceptObserve, "rollout"); err != nil {
		t.Fatal(err)
	}
	routine := core.ToolContext{AccountID: "a1", ChatID: 100, ChatType: "private",
		Initiator: "routine", FullAccess: true}
	if _, err := svc.dispatchTaskTool(context.Background(), routine,
		authzBrief("排程工作"), "subagent", 0); err == nil ||
		!strings.Contains(err.Error(), "not accepted") {
		t.Fatalf("observe routine dispatch err=%v want not accepted", err)
	}
	if tasks, _ := reg.ListTasks("a1", 100, 10); len(tasks) != 0 {
		t.Fatalf("observe created tasks: %+v", tasks)
	}
	decisions, _ := reg.ListDecisions("a1", 10)
	found := false
	for _, d := range decisions {
		if d.Source == dispatch.SourceSchedule && d.AcceptMode == dispatch.AcceptObserve && d.WouldAccept {
			found = true
		}
	}
	if !found {
		t.Fatalf("observe would-accept decision missing: %+v", decisions)
	}

	// Explicit operator dispatch bypasses the acceptance gate.
	op := core.ToolContext{AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, Initiator: "operator", FullAccess: true}
	dispatchAndParse(t, svc, op, "operator 明示工作")
	svc.WaitSubagents()

	if _, err := reg.SetPolicy(dispatch.AcceptAuto, "go"); err != nil {
		t.Fatal(err)
	}
	taskID := dispatchAndParse(t, svc, routine, "排程工作")
	svc.WaitSubagents()
	m, err := reg.GetMandate(taskID)
	if err != nil || m.Source != dispatch.SourceSchedule || m.Strength != dispatch.StrengthInferred {
		t.Fatalf("routine mandate=%+v err=%v", m, err)
	}
	// Routine has no sender: context-only subscription.
	subs, _ := reg.ListSubscriptions(100)
	for _, sub := range subs {
		if sub.TaskID == taskID && (!sub.ContextOnly || sub.Owner != 0) {
			t.Fatalf("routine subscription=%+v want context-only owner=0", sub)
		}
	}
}

// Revoked authorization blocks resume through the pipeline entry;
// the operator DM can still resume. Blocked resume changes nothing
// (status and budget untouched).
func TestAuthzWiringResumeRevokedBlocked(t *testing.T) {
	svc := authzSvc(t)
	addChatPolicy(t, svc, -200, 1, 0) // accepted, not full_access
	reg := svc.dispatchRegistry()
	member := core.ToolContext{AccountID: "a1", ChatID: -200, ChatType: "supergroup",
		SenderID: 42, SenderName: "Member", Initiator: "member", Mentioned: true}
	taskID := dispatchAndParse(t, svc, member, "成員工作")
	svc.WaitSubagents()
	if _, err := svc.Store.DB().Exec(
		`UPDATE agent_tasks SET status='paused' WHERE id=?`, taskID); err != nil {
		t.Fatal(err)
	}
	before, err := reg.GetTask(taskID)
	if err != nil {
		t.Fatal(err)
	}

	// Revoke: chat leaves the accepted list.
	addChatPolicy(t, svc, -200, 0, 0)
	if _, err := svc.taskResumeTool(context.Background(), member, taskID, 5000, 0, false); err == nil ||
		!strings.Contains(err.Error(), "resume blocked") {
		t.Fatalf("revoked resume err=%v want resume blocked", err)
	}
	after, err := reg.GetTask(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != dispatch.StatusPaused || after.TokenBudget != before.TokenBudget {
		t.Fatalf("blocked resume changed task: status=%s budget %d->%d",
			after.Status, before.TokenBudget, after.TokenBudget)
	}

	// Operator private resume revalidates explicit and proceeds.
	op := core.ToolContext{AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, Initiator: "operator", FullAccess: true}
	if _, err := svc.taskResumeTool(context.Background(), op, taskID, 5000, 0, false); err != nil {
		t.Fatalf("operator resume: %v", err)
	}
	svc.WaitSubagents()
	done, err := reg.GetTask(taskID)
	if err != nil || done.Status != dispatch.StatusDone {
		t.Fatalf("resumed task=%+v err=%v", done, err)
	}
	if done.TokenBudget != before.TokenBudget+5000 {
		t.Fatalf("budget append after resume: %d want %d", done.TokenBudget, before.TokenBudget+5000)
	}
}

// Mandate creation failure rolls the task back to cancelled; no
// executable unmandated task is left behind.
func TestAuthzWiringMandateFailureRollsBack(t *testing.T) {
	svc := authzSvc(t)
	reg := svc.dispatchRegistry()
	// Break the mandates table shape so CreateMandate fails.
	if _, err := svc.Store.DB().Exec(`DROP TABLE dispatch_mandates`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Store.DB().Exec(`CREATE TABLE dispatch_mandates(x TEXT)`); err != nil {
		t.Fatal(err)
	}
	op := core.ToolContext{AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, Initiator: "operator", FullAccess: true}
	_, err := svc.dispatchTaskTool(context.Background(), op, authzBrief("會失敗的工作"), "subagent", 0)
	if err == nil || !strings.Contains(err.Error(), "mandate creation failed") {
		t.Fatalf("dispatch err=%v want mandate creation failed", err)
	}
	tasks, _ := reg.ListTasks("a1", 100, 10)
	if len(tasks) != 1 || tasks[0].Status != dispatch.StatusCancelled {
		t.Fatalf("rollback tasks=%+v want one cancelled", tasks)
	}
}

// Follow-up routing at the message entry: owner answer to a waiting
// task is consumed as steer; non-owner and handback phrases fall
// through; context-only attaches context without consuming; owner
// follow-up to a running task is not hijacked.
func TestAuthzWiringFollowUpRouting(t *testing.T) {
	svc := authzSvc(t)
	reg := svc.dispatchRegistry()
	op := core.ToolContext{AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, Initiator: "operator", FullAccess: true}
	taskID := dispatchAndParse(t, svc, op, "等回答的工作")
	svc.WaitSubagents()
	setStatus := func(status string) {
		t.Helper()
		if _, err := svc.Store.DB().Exec(
			`UPDATE agent_tasks SET status=? WHERE id=?`, status, taskID); err != nil {
			t.Fatal(err)
		}
	}
	msg := func(sender int64, text string) core.IncomingMessage {
		return core.IncomingMessage{AccountID: "a1", ChatID: 100, ChatType: "private",
			SenderID: sender, SenderName: "Boss", Text: text, At: time.Now()}
	}

	setStatus("waiting_input")
	if svc.routeFollowUpMessage(msg(42, "別人的回答")) {
		t.Fatal("non-owner follow-up consumed")
	}
	if svc.routeFollowUpMessage(msg(100, "這是新任務，交回前台")) {
		t.Fatal("handback follow-up consumed")
	}
	if !svc.routeFollowUpMessage(msg(100, "答案是選 A")) {
		t.Fatal("owner answer to waiting task not consumed")
	}
	svc.WaitSubagents()
	task, err := reg.GetTask(taskID)
	if err != nil {
		t.Fatal(err)
	}
	hist, _ := task.Brief.Extra["steer_history"].([]any)
	found := false
	for _, h := range hist {
		if h == "答案是選 A" {
			found = true
		}
	}
	if !found {
		t.Fatalf("steer_history=%v missing owner answer", hist)
	}

	// Running task: owner chatter is not hijacked.
	setStatus("running")
	if svc.routeFollowUpMessage(msg(100, "順便聊聊")) {
		t.Fatal("running-task follow-up hijacked")
	}
	setStatus("done")

	// Context-only subscription: attach, never consume.
	ctxTask := &dispatch.Task{AccountID: "a1", ChatID: 100, ChatType: "private",
		Initiator: "heartbeat", Kind: dispatch.KindSubagent, Title: "巡檢",
		Brief: authzBrief("巡檢工作"), ReadOnly: true, Depth: 1,
		TokenBudget: 20000, MaxAttempts: 2, DeliveryMode: "wake",
		IdempotencyKey: "authz-ctx-test"}
	stored, _, err := reg.CreateTask(ctxTask)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.AddSubscription(dispatch.Subscription{
		ChatID: 100, TaskID: stored.ID, Owner: 0, ContextOnly: true}); err != nil {
		t.Fatal(err)
	}
	if svc.routeFollowUpMessage(msg(42, "上下文補充一則")) {
		t.Fatal("context-only follow-up consumed")
	}
	fresh, err := reg.GetTask(stored.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctxHist, _ := fresh.Brief.Extra["context_history"].([]any)
	if len(ctxHist) != 1 || !strings.Contains(ctxHist[0].(string), "上下文補充一則") {
		t.Fatalf("context_history=%v want attached follow-up", ctxHist)
	}
}

// Patrol through the pipeline: observe records the decision and
// creates no task; auto dispatches with a patrol mandate and a
// context-only subscription.
func TestAuthzWiringPatrolObserveThenAuto(t *testing.T) {
	svc, _, _ := phase3Svc(t, "全部正常")
	reg := svc.dispatchRegistry()
	if _, err := svc.watchManageTool(context.Background(), operatorTC(),
		"add", "", "服務健康", "檢查服務是否正常", 1, true); err != nil {
		t.Fatal(err)
	}
	_ = svc.Store.SetSetting("dispatch_proactive_enabled", "1")
	_ = svc.Store.SetSetting("dispatch_digest_last:a1",
		time.Now().In(svc.reportLocation()).Format("2006-01-02"))

	if _, err := reg.SetPolicy(dispatch.AcceptObserve, "watch first"); err != nil {
		t.Fatal(err)
	}
	if res := svc.proactivePass(time.Now()); res.PatrolsDispatched != 0 {
		t.Fatalf("observe patrol dispatched: %+v", res)
	}
	if tasks, _ := reg.ListTasks("a1", 100, 10); len(tasks) != 0 {
		t.Fatalf("observe patrol created tasks: %+v", tasks)
	}
	decisions, _ := reg.ListDecisions("a1", 10)
	found := false
	for _, d := range decisions {
		if d.Source == dispatch.SourcePatrol && d.AcceptMode == dispatch.AcceptObserve && d.WouldAccept {
			found = true
		}
	}
	if !found {
		t.Fatalf("observe patrol decision missing: %+v", decisions)
	}

	if _, err := reg.SetPolicy(dispatch.AcceptAuto, "go"); err != nil {
		t.Fatal(err)
	}
	if res := svc.proactivePass(time.Now()); res.PatrolsDispatched != 1 {
		t.Fatalf("auto patrol=%+v want 1 dispatched", res)
	}
	svc.WaitDispatchTasks()
	tasks, _ := reg.ListTasks("a1", 100, 10, dispatch.StatusDone)
	if len(tasks) != 1 {
		t.Fatalf("patrol tasks=%+v", tasks)
	}
	m, err := reg.GetMandate(tasks[0].ID)
	if err != nil || m.Source != dispatch.SourcePatrol ||
		m.Strength != dispatch.StrengthInferred || m.Scope != dispatch.ScopeReadOnly {
		t.Fatalf("patrol mandate=%+v err=%v", m, err)
	}
	subs, _ := reg.ListSubscriptions(100)
	if len(subs) != 1 || !subs[0].ContextOnly || subs[0].Owner != 0 {
		t.Fatalf("patrol subscription=%+v want context-only owner=0", subs)
	}
}
