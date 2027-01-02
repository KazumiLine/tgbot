package pipeline

// Regression tests for the dispatcher audit fixes assigned to this
// partition: H1 cursor privilege, H2 subagent allowlist, H3 grant
// binding, H4 group identity/ownership, M1 progress, M5 handoff
// reply quote, M10 steer/resume, M11 idempotency + TG inbox,
// M18 grant expiry, M19 direct-notice audit, L5 cursor resume /
// paused-resume-repaused / forced rerun. All run production paths
// (dispatchTaskTool, executeDispatchTask, OnMessage, operator
// approval), no backdating.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/dispatch"
	"tgagent/internal/tools"
)

func auditParseTaskID(t *testing.T, out string) string {
	t.Helper()
	var parsed struct {
		TaskID string `json:"task_id"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil || parsed.TaskID == "" {
		t.Fatalf("dispatch ack %q err=%v", out, err)
	}
	return parsed.TaskID
}

func auditWaitStatus(t *testing.T, svc *Service, taskID string, want dispatch.Status) *dispatch.Task {
	t.Helper()
	reg := svc.dispatchRegistry()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		task, err := reg.GetTask(taskID)
		if err == nil && task.Status == want {
			return task
		}
		time.Sleep(20 * time.Millisecond)
	}
	task, _ := reg.GetTask(taskID)
	t.Fatalf("task %s status=%v want %s", taskID, task.Status, want)
	return task
}

// H1: kind=cursor from a non-full-access (or read-only) parent is
// refused and creates no task; a member subagent dispatch stays
// non-full-access with the minimal allowlist.
func TestAuditH1CursorDispatchRequiresFullAccess(t *testing.T) {
	fr := &steeringFakeRunner{onRun: func(_ context.Context, _ int, _ []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "ok"}, nil
	}}
	svc, _ := setupDispatchSvc(t, fr)
	ctx := context.Background()
	// Admission wiring: member dispatch requires an accepted chat
	// (production invariant from OnMessage); -100 is accepted but
	// not full-access.
	if _, err := svc.Store.DB().Exec(`INSERT INTO chat_policies(account_id,chat_id,accepted,full_access,selective,rules,lookback_count,created_at)
		VALUES('a1',-100,1,0,0,'',0,'2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	member := core.ToolContext{AccountID: "a1", ChatID: -100, ChatType: "group",
		SenderID: 42, Initiator: "member", FullAccess: false, Mentioned: true}
	brief := dispatch.Brief{OutputFormat: "摘要", Goal: "改程式", DoneCriteria: "done",
		Extra: map[string]any{"workspace": t.TempDir(), "prompt": "改程式"}}
	if _, err := svc.dispatchTaskTool(ctx, member, brief, "cursor", 0); err == nil ||
		!strings.Contains(err.Error(), "full-access") {
		t.Fatalf("member cursor dispatch not refused: %v", err)
	}
	ro := operatorTC()
	ro.ReadOnly = true
	if _, err := svc.dispatchTaskTool(ctx, ro, brief, "cursor", 0); err == nil {
		t.Fatal("read-only parent cursor dispatch not refused")
	}
	if _, err := svc.dispatchCursorTool(ctx, member,
		tools.CursorTaskRequest{Workspace: t.TempDir(), Prompt: "x"}, 0); err == nil {
		t.Fatal("member cursor_task background dispatch not refused")
	}
	var n int
	_ = svc.Store.DB().QueryRow(`SELECT COUNT(*) FROM agent_tasks WHERE kind='cursor'`).Scan(&n)
	if n != 0 {
		t.Fatalf("refused cursor dispatches created %d tasks", n)
	}
	// Member subagent: no full access, no bash in the allowlist.
	out, err := svc.dispatchTaskTool(ctx, member,
		dispatch.Brief{OutputFormat: "摘要", Goal: "查資料", DoneCriteria: "摘要"}, "subagent", 0)
	if err != nil {
		t.Fatal(err)
	}
	task := auditWaitStatus(t, svc, auditParseTaskID(t, out), dispatch.StatusDone)
	if task.FullAccess {
		t.Fatal("member subagent task upgraded to full access")
	}
	for _, name := range task.ToolAllowlist {
		if name == "bash" || name == "wallet_list" || name == "tg_send_message" {
			t.Fatalf("member subagent allowlist leaked %s: %v", name, task.ToolAllowlist)
		}
	}
	svc.WaitSubagents()
}

// H2: operator dispatch without allowlist persists the default
// minimal set; a specified allowlist force-merges the escape
// hatch; legacy flag-off subagent runs under the same set.
func TestAuditH2DefaultAllowlistPersistedAndLegacy(t *testing.T) {
	fr := &steeringFakeRunner{onRun: func(_ context.Context, _ int, _ []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "ok"}, nil
	}}
	svc, st := setupDispatchSvc(t, fr)
	ctx := context.Background()
	out, err := svc.dispatchTaskTool(ctx, operatorTC(),
		dispatch.Brief{OutputFormat: "摘要", Goal: "研究", DoneCriteria: "摘要"}, "subagent", 0)
	if err != nil {
		t.Fatal(err)
	}
	task := auditWaitStatus(t, svc, auditParseTaskID(t, out), dispatch.StatusDone)
	set := map[string]bool{}
	for _, n := range task.ToolAllowlist {
		set[n] = true
	}
	if len(task.ToolAllowlist) == 0 {
		t.Fatal("empty allowlist persisted (= all tools)")
	}
	for _, banned := range []string{"wallet_balances", "payment_propose", "browser_click", "cursor_task", "tg_send_message"} {
		if set[banned] {
			t.Errorf("default allowlist leaked %s", banned)
		}
	}
	for _, want := range []string{"bash", "memory_search", "history_search"} {
		if !set[want] {
			t.Errorf("default allowlist missing %s", want)
		}
	}
	// Specified allowlist: escape hatch merged, tg_send stripped.
	out, err = svc.dispatchTaskTool(ctx, operatorTC(),
		dispatch.Brief{OutputFormat: "摘要", Goal: "只跑 bash", DoneCriteria: "done",
			ToolAllowlist: []string{"bash", "tg_send_message"}}, "subagent", 0)
	if err != nil {
		t.Fatal(err)
	}
	task = auditWaitStatus(t, svc, auditParseTaskID(t, out), dispatch.StatusDone)
	set = map[string]bool{}
	for _, n := range task.ToolAllowlist {
		set[n] = true
	}
	if set["tg_send_message"] || !set["memory_search"] || !set["history_search"] || !set["bash"] {
		t.Fatalf("specified allowlist merge wrong: %v", task.ToolAllowlist)
	}
	svc.WaitSubagents()

	// Legacy flag-off path: same minimal set reaches the runner.
	_ = st.SetSetting("dispatcher_enabled", "0")
	legacy := &fakeRunner{}
	svc.Runner = legacy
	if _, err := svc.spawnSubagent(ctx, operatorTC(), "legacy 研究", "摘要", false, nil, 0); err != nil {
		t.Fatal(err)
	}
	svc.WaitSubagents()
	legacy.mu.Lock()
	toolsSeen := append([]string{}, legacy.lastTools...)
	legacy.mu.Unlock()
	seen := map[string]bool{}
	for _, n := range toolsSeen {
		seen[n] = true
	}
	if seen["wallet_balances"] || seen["tg_send_message"] || seen["cursor_task"] {
		t.Fatalf("legacy subagent saw banned tools: %v", toolsSeen)
	}
	if !seen["memory_search"] {
		t.Fatalf("legacy subagent missing escape hatch: %v", toolsSeen)
	}
}

// H3: parallel approvals from two chats bind to their own chat;
// a chat-scoped grant auto-approves only its own chat.
func TestAuditH3GrantBindingParallelChats(t *testing.T) {
	fr := &steeringFakeRunner{onRun: func(_ context.Context, _ int, _ []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "ok"}, nil
	}}
	svc, _ := setupDispatchSvc(t, fr)
	pattern := "taint:tg_send_message:chat=200"
	if err := svc.CreateGrant("a1", "chat", 555, "taint", pattern); err != nil {
		t.Fatal(err)
	}
	payload := pattern + " :: 外送需核准"
	type res struct {
		chat   int64
		id     string
		status string
	}
	results := make(chan res, 2)
	var wg sync.WaitGroup
	for _, chat := range []int64{555, 999} {
		wg.Add(1)
		go func(chat int64) {
			defer wg.Done()
			tc := core.ToolContext{AccountID: "a1", ChatID: chat, ChatType: "group",
				SenderID: 42, Initiator: "member", TaskID: fmt.Sprintf("sub_%d", chat)}
			id, err := svc.RequestApproval(context.Background(), tc, "taint", payload)
			if err != nil {
				t.Error(err)
				return
			}
			var status string
			_ = svc.Store.DB().QueryRow(`SELECT status FROM approvals WHERE id=?`, id).Scan(&status)
			results <- res{chat, id, status}
		}(chat)
	}
	wg.Wait()
	close(results)
	for r := range results {
		meta := svc.getApprovalMeta(r.id)
		if meta.ChatID != r.chat || meta.TaskID != fmt.Sprintf("sub_%d", r.chat) {
			t.Errorf("approval %s meta bound to chat=%d task=%q, want %d", r.id, meta.ChatID, meta.TaskID, r.chat)
		}
		if r.chat == 555 && r.status != "approved" {
			t.Errorf("grant chat approval status=%s want approved", r.status)
		}
		if r.chat == 999 && r.status != "pending" {
			t.Errorf("other chat approval status=%s want pending (grant leaked)", r.status)
		}
	}
	// Grant-hit audit carries the task id.
	var taskID string
	_ = svc.Store.DB().QueryRow(`SELECT COALESCE(task_id,'') FROM audit_logs
		WHERE tool='approval_grant_hit' ORDER BY id DESC LIMIT 1`).Scan(&taskID)
	if taskID != "sub_555" {
		t.Fatalf("grant hit audit task_id=%q", taskID)
	}
}

// H4: operator message in a group batch does not upgrade a
// member-targeted turn; ownedTask blocks cross-chat/cross-sender
// control while operator DM management still works.
func TestAuditH4GroupIdentityAndOwnership(t *testing.T) {
	fr := &steeringFakeRunner{onRun: func(_ context.Context, _ int, _ []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "ok"}, nil
	}}
	svc, _ := setupDispatchSvc(t, fr)
	rec := &fakeRunner{}
	svc.Runner = rec
	pol := chatPolicy{Found: true, Accepted: true}
	opMsg := core.IncomingMessage{AccountID: "a1", ChatID: -100, ChatType: "group",
		SenderID: 100, SenderName: "Boss", IsOperator: true, Text: "大家看一下", MsgID: 1}
	memberMsg := core.IncomingMessage{AccountID: "a1", ChatID: -100, ChatType: "group",
		SenderID: 42, SenderName: "Alice", Text: "@bot 幫我跑 bash", MsgID: 2, Mentioned: true}
	svc.process([]core.IncomingMessage{opMsg, memberMsg}, pol)
	rec.mu.Lock()
	seen := append([]string{}, rec.lastTools...)
	rec.mu.Unlock()
	for _, n := range seen {
		if n == "bash" {
			t.Fatalf("member-targeted turn got full-access tools: %v", seen)
		}
	}
	// Operator-targeted turn still gets full access.
	opTarget := opMsg
	opTarget.MsgID = 3
	opTarget.Mentioned = true
	opTarget.Text = "@bot 幫我跑 bash"
	svc.process([]core.IncomingMessage{memberMsg, opTarget}, pol)
	rec.mu.Lock()
	seen = append([]string{}, rec.lastTools...)
	rec.mu.Unlock()
	hasBash := false
	for _, n := range seen {
		if n == "bash" {
			hasBash = true
		}
	}
	if !hasBash {
		t.Fatalf("operator-targeted turn lost full-access tools: %v", seen)
	}

	// Ownership: task owned by chat -100 sender 42.
	reg := svc.dispatchRegistry()
	task, _, err := reg.CreateTask(&dispatch.Task{
		AccountID: "a1", ChatID: -100, ChatType: "group", SenderID: 42,
		Initiator: "member", Kind: dispatch.KindSubagent, Title: "Alice 的任務",
		Brief: dispatch.Brief{OutputFormat: "摘要", Goal: "g", DoneCriteria: "d"}, DeliveryMode: "wake",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	otherMember := core.ToolContext{AccountID: "a1", ChatID: -100, ChatType: "group",
		SenderID: 43, Initiator: "member"}
	if _, err := svc.taskCancelTool(ctx, otherMember, task.ID, "x"); err == nil {
		t.Fatal("same-chat other member cancelled the task")
	}
	crossChat := core.ToolContext{AccountID: "a1", ChatID: -200, ChatType: "group",
		SenderID: 42, Initiator: "member"}
	if _, err := svc.taskSteerTool(ctx, crossChat, task.ID, "改需求"); err == nil {
		t.Fatal("cross-chat steer allowed")
	}
	if _, err := svc.taskStatusTool(ctx, crossChat, task.ID); err == nil {
		t.Fatal("cross-chat status allowed")
	}
	if _, err := svc.taskResumeTool(ctx, crossChat, task.ID, 0, 0, true); err == nil {
		t.Fatal("cross-chat resume allowed")
	}
	// Owner can steer; operator DM can manage.
	owner := core.ToolContext{AccountID: "a1", ChatID: -100, ChatType: "group",
		SenderID: 42, Initiator: "member"}
	if _, err := svc.taskSteerTool(ctx, owner, task.ID, "補充需求"); err != nil {
		t.Fatalf("owner steer refused: %v", err)
	}
	if _, err := svc.taskStatusTool(ctx, operatorTC(), task.ID); err != nil {
		t.Fatalf("operator DM status refused: %v", err)
	}
	if _, err := svc.taskCancelTool(ctx, operatorTC(), task.ID, "operator cancel"); err != nil {
		t.Fatalf("operator DM cancel refused: %v", err)
	}
	// Terminal steer is an error, not a silent success (M10).
	if _, err := svc.taskSteerTool(ctx, owner, task.ID, "太晚了"); err == nil {
		t.Fatal("terminal task steer returned success")
	}
	// Brief carries the steer + version (M10).
	fresh, _ := reg.GetTask(task.ID)
	if v, _ := fresh.Brief.Extra["brief_version"].(float64); v != 1 {
		t.Fatalf("brief_version=%v want 1", fresh.Brief.Extra["brief_version"])
	}
}

// toolCallingRunner invokes one real tool and reports model-end
// hooks, like the production agent loop does.
type toolCallingRunner struct {
	mu       sync.Mutex
	prompts  []string
	tokens   int
	failWith error
	calls    int
}

func (r *toolCallingRunner) Run(ctx context.Context, _ string, _ agent.Profile, _ string,
	history []*agent.Message, toolList []agent.Tool, _ int) (*agent.Result, error) {
	text := historyText(history)
	r.mu.Lock()
	r.calls++
	r.prompts = append(r.prompts, text)
	fail := r.failWith
	tokens := r.tokens
	r.mu.Unlock()
	if strings.Contains(text, "任務簡報") {
		for _, tl := range toolList {
			info, err := tl.Info(ctx)
			if err != nil || info.Name != "memory_search" {
				continue
			}
			if inv, ok := tl.(interface {
				InvokableRun(context.Context, string, ...tool.Option) (string, error)
			}); ok {
				_, _ = inv.InvokableRun(ctx, `{"query":"progress"}`)
			}
		}
		if h := agent.RunHooksFromContext(ctx); h != nil && h.OnModelEnd != nil {
			h.OnModelEnd(ctx, 1, 1, "thinking", []string{"memory_search"}, tokens, 0)
		}
	}
	if fail != nil {
		return nil, fail
	}
	return &agent.Result{Text: "done-result"}, nil
}
func (r *toolCallingRunner) Generate(_ context.Context, _ string, _ agent.Profile, _, _ string) (string, error) {
	return "reply", nil
}

// M1: checkpoint/tool completion stamp real progress (note +
// progress_at + progress event), not just lease renewal.
func TestAuditM1ProgressFromToolAndCheckpoint(t *testing.T) {
	fr := &steeringFakeRunner{onRun: func(_ context.Context, _ int, _ []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "ok"}, nil
	}}
	svc, _ := setupDispatchSvc(t, fr)
	runner := &toolCallingRunner{tokens: 10}
	svc.Runner = runner
	out, err := svc.dispatchTaskTool(context.Background(), operatorTC(),
		dispatch.Brief{OutputFormat: "摘要", Goal: "查 progress", DoneCriteria: "摘要"}, "subagent", 0)
	if err != nil {
		t.Fatal(err)
	}
	task := auditWaitStatus(t, svc, auditParseTaskID(t, out), dispatch.StatusDone)
	svc.WaitSubagents()
	if task.ProgressAt == "" {
		t.Fatal("progress_at empty after real work")
	}
	if !strings.Contains(task.ProgressNote, "done") {
		t.Fatalf("progress_note=%q", task.ProgressNote)
	}
	events, err := svc.dispatchRegistry().InboxForTask(task.ID, dispatch.EventProgress)
	if err != nil || len(events) == 0 {
		t.Fatalf("progress events=%v err=%v", events, err)
	}
	joined := ""
	for _, ev := range events {
		joined += ev.PayloadJSON + "\n"
	}
	if !strings.Contains(joined, "llm") && !strings.Contains(joined, "tool") {
		t.Fatalf("progress events carry no work stage: %s", joined)
	}
}

// M5: single-task handoff reply quotes the origin message.
type replySpyBridge struct {
	fakeBridge
	mu       sync.Mutex
	replyTos []int
}

func (b *replySpyBridge) SendText(_ context.Context, _ int64, text string, replyTo int) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent = append(b.sent, text)
	b.replyTos = append(b.replyTos, replyTo)
	return len(b.sent), nil
}

func TestAuditM5HandoffQuotesOrigin(t *testing.T) {
	fr := &steeringFakeRunner{onRun: func(_ context.Context, _ int, _ []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "整理好了"}, nil
	}}
	svc, bridge := phase2Svc(t, fr)
	_ = bridge
	spy := &replySpyBridge{}
	svc.BridgeFor = func(string) (core.Bridge, bool) { return spy, true }
	reg := svc.dispatchRegistry()
	task, _, err := reg.CreateTask(&dispatch.Task{
		AccountID: "a1", ChatID: 100, ChatType: "private", SenderID: 100,
		Initiator: "operator", Kind: dispatch.KindSubagent, Title: "查 X",
		Brief:        dispatch.Brief{OutputFormat: "摘要", Goal: "查 X", DoneCriteria: "d", OriginMsgID: 4242},
		DeliveryMode: "wake", MaxAttempts: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, _ := reg.ClaimTask(task.ID, 10, time.Minute)
	if !ok {
		t.Fatal("claim")
	}
	done, err := reg.Transition(task.ID, dispatch.StatusDone, dispatch.TransitionOpts{
		LeaseOwner: claimed.LeaseOwner, ResultSummary: "結論"})
	if err != nil {
		t.Fatal(err)
	}
	if !svc.injectDispatchNotice(done) {
		t.Fatal("inject failed")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		spy.mu.Lock()
		n := len(spy.replyTos)
		spy.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	spy.mu.Lock()
	defer spy.mu.Unlock()
	if len(spy.replyTos) == 0 || spy.replyTos[0] != 4242 {
		t.Fatalf("handoff reply_to=%v want [4242]", spy.replyTos)
	}
	// Direct-notice audit row exists with task id (M19).
	var n int
	_ = svc.Store.DB().QueryRow(`SELECT COUNT(*) FROM audit_logs
		WHERE tool='direct_notice' AND initiator='dispatch' AND task_id=?`, task.ID).Scan(&n)
	if n == 0 {
		t.Fatal("direct notice audit missing")
	}
}

// M10: steer is appended once, survives a transient failure
// (not marked before consumption), and is not re-appended after.
func TestAuditM10SteerNotLostNotDuplicated(t *testing.T) {
	fr := &steeringFakeRunner{onRun: func(_ context.Context, _ int, _ []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "ok"}, nil
	}}
	svc, _ := setupDispatchSvc(t, fr)
	runner := &toolCallingRunner{failWith: fmt.Errorf("temporary connection failure")}
	svc.Runner = runner
	reg := svc.dispatchRegistry()
	task, _, err := reg.CreateTask(&dispatch.Task{
		AccountID: "a1", ChatID: 100, ChatType: "private", SenderID: 100,
		Initiator: "operator", Kind: dispatch.KindSubagent, Title: "steer 任務",
		Brief:        dispatch.Brief{OutputFormat: "摘要", Goal: "做事", DoneCriteria: "done"},
		DeliveryMode: "wake", MaxAttempts: 3,
		ToolAllowlist: []string{"memory_search"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.taskSteerTool(context.Background(), operatorTC(), task.ID, "改用藍色方案"); err != nil {
		t.Fatal(err)
	}
	env := &dispatch.ExecEnv{Registry: reg, Task: task, Owner: ""}
	// Attempt 1 fails transiently: steer must remain pending.
	if _, err := svc.executeDispatchTask(context.Background(), task, env); err == nil {
		t.Fatal("expected transient failure")
	}
	if pending := svc.pendingSteerEvents(task.ID); len(pending) != 1 {
		t.Fatalf("steer lost after transient failure: pending=%d", len(pending))
	}
	// Attempt 2 succeeds and consumes it exactly once in the prompt.
	runner.mu.Lock()
	runner.failWith = nil
	runner.mu.Unlock()
	task.Attempts = 2
	if _, err := svc.executeDispatchTask(context.Background(), task, env); err != nil {
		t.Fatal(err)
	}
	if pending := svc.pendingSteerEvents(task.ID); len(pending) != 0 {
		t.Fatalf("steer not marked after consumption: %d", len(pending))
	}
	// Attempt 3 prompt must not re-append history steer.
	task.Attempts = 3
	if _, err := svc.executeDispatchTask(context.Background(), task, env); err != nil {
		t.Fatal(err)
	}
	runner.mu.Lock()
	defer runner.mu.Unlock()
	counts := []int{}
	for _, p := range runner.prompts {
		if strings.Contains(p, "任務簡報") {
			counts = append(counts, strings.Count(p, "改用藍色方案"))
		}
	}
	if len(counts) != 3 || counts[0] != 1 || counts[1] != 1 || counts[2] != 0 {
		t.Fatalf("steer append counts per attempt=%v want [1 1 0]", counts)
	}
}

// M10/L5: budget-paused resume without budget re-pauses, with
// appended budget completes; failed permanent needs force.
func TestAuditM10ResumeBudgetAndForce(t *testing.T) {
	fr := &steeringFakeRunner{onRun: func(_ context.Context, _ int, _ []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "ok"}, nil
	}}
	svc, _ := setupDispatchSvc(t, fr)
	runner := &toolCallingRunner{tokens: 100}
	svc.Runner = runner
	ctx := context.Background()
	out, err := svc.dispatchTaskTool(ctx, operatorTC(),
		dispatch.Brief{OutputFormat: "摘要", Goal: "燒預算", DoneCriteria: "done", TokenBudget: 10}, "subagent", 0)
	if err != nil {
		t.Fatal(err)
	}
	taskID := auditParseTaskID(t, out)
	auditWaitStatus(t, svc, taskID, dispatch.StatusPaused)
	svc.WaitSubagents()
	// Resume without extra budget: pauses again.
	if _, err := svc.taskResumeTool(ctx, operatorTC(), taskID, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	auditWaitStatus(t, svc, taskID, dispatch.StatusPaused)
	svc.WaitSubagents()
	// Resume with appended budget: completes.
	if _, err := svc.taskResumeTool(ctx, operatorTC(), taskID, 100000, 0, false); err != nil {
		t.Fatal(err)
	}
	task := auditWaitStatus(t, svc, taskID, dispatch.StatusDone)
	svc.WaitSubagents()
	if task.TokenBudget < 100000 {
		t.Fatalf("token budget not appended: %d", task.TokenBudget)
	}
	// Done tasks do not resume.
	if _, err := svc.taskResumeTool(ctx, operatorTC(), taskID, 0, 0, true); err == nil {
		t.Fatal("done task resumed")
	}
	// Failed permanent: refused without force, allowed with force.
	reg := svc.dispatchRegistry()
	failed, _, _ := reg.CreateTask(&dispatch.Task{
		AccountID: "a1", ChatID: 100, ChatType: "private", SenderID: 100,
		Initiator: "operator", Kind: dispatch.KindSubagent, Title: "永久失敗",
		Brief: dispatch.Brief{OutputFormat: "摘要", Goal: "g", DoneCriteria: "d"}, DeliveryMode: "wake",
	})
	claimed, _, _ := reg.ClaimTask(failed.ID, 10, time.Minute)
	_, _ = reg.Transition(failed.ID, dispatch.StatusFailed, dispatch.TransitionOpts{
		LeaseOwner: claimed.LeaseOwner, ErrorClass: "permanent", ErrorText: "boom"})
	if _, err := svc.taskResumeTool(ctx, operatorTC(), failed.ID, 0, 0, false); err == nil {
		t.Fatal("permanent failure resumed without force")
	}
	runner.mu.Lock()
	runner.tokens = 1
	runner.mu.Unlock()
	if _, err := svc.taskResumeTool(ctx, operatorTC(), failed.ID, 0, 0, true); err != nil {
		t.Fatalf("forced resume refused: %v", err)
	}
	auditWaitStatus(t, svc, failed.ID, dispatch.StatusDone)
	svc.WaitSubagents()
}

// M11: parallel same-goal dispatches from one message are distinct
// tasks; a retry of the first dedupes while active; after terminal
// a re-dispatch creates a new task. TG inbox dedupes redelivery.
func TestAuditM11IdempotencyAndTGInbox(t *testing.T) {
	release := make(chan struct{})
	var subRuns atomic.Int32
	fr := &steeringFakeRunner{onRun: func(_ context.Context, _ int, history []*agent.Message) (*agent.Result, error) {
		if strings.Contains(historyText(history), "任務簡報") {
			subRuns.Add(1)
			<-release
			return &agent.Result{Text: "sub done"}, nil
		}
		return &agent.Result{Text: "relayed"}, nil
	}}
	svc, _ := setupDispatchSvc(t, fr)
	ctx := context.Background()
	tc := operatorTC()
	tc.TriggerMsgID = 777
	tc.RunID = "run-1"
	brief := dispatch.Brief{OutputFormat: "摘要", Goal: "平行查", DoneCriteria: "done"}
	out1, err := svc.dispatchTaskTool(ctx, tc, brief, "subagent", 0)
	if err != nil {
		t.Fatal(err)
	}
	out2, err := svc.dispatchTaskTool(ctx, tc, brief, "subagent", 0)
	if err != nil {
		t.Fatal(err)
	}
	id1, id2 := auditParseTaskID(t, out1), auditParseTaskID(t, out2)
	if id1 == id2 {
		t.Fatal("parallel same-goal dispatches swallowed into one task")
	}
	// Retry of the first call (new run, same trigger) dedupes.
	retryTC := tc
	retryTC.RunID = "run-2"
	out3, err := svc.dispatchTaskTool(ctx, retryTC, brief, "subagent", 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := auditParseTaskID(t, out3); got != id1 {
		t.Fatalf("retry dedupe got %s want %s", got, id1)
	}
	close(release)
	auditWaitStatus(t, svc, id1, dispatch.StatusDone)
	auditWaitStatus(t, svc, id2, dispatch.StatusDone)
	svc.WaitSubagents()
	// After terminal, re-dispatch creates a fresh task.
	out4, err := svc.dispatchTaskTool(ctx, retryTC, brief, "subagent", 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := auditParseTaskID(t, out4); got == id1 || got == id2 {
		t.Fatalf("terminal re-dispatch swallowed: %s", got)
	}
	svc.WaitSubagents()

	// TG inbox: same message delivered twice runs one turn.
	var turns atomic.Int32
	fr2 := &steeringFakeRunner{onRun: func(_ context.Context, _ int, _ []*agent.Message) (*agent.Result, error) {
		turns.Add(1)
		return &agent.Result{Text: "hi"}, nil
	}}
	svc2, _ := setupDispatchSvc(t, fr2)
	msg := core.IncomingMessage{AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, SenderName: "Boss", IsOperator: true, Text: "在嗎", MsgID: 9001}
	svc2.OnMessage(msg)
	svc2.OnMessage(msg) // redelivery
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && turns.Load() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if turns.Load() != 1 {
		t.Fatalf("redelivered TG message ran %d turns", turns.Load())
	}
	var inboxRows int
	_ = svc2.Store.DB().QueryRow(`SELECT COUNT(*) FROM inbox WHERE dedupe_key='tg:a1:100:9001'`).Scan(&inboxRows)
	if inboxRows != 1 {
		t.Fatalf("tg inbox rows=%d", inboxRows)
	}
}

// M18: taint grants expire, re-approval refreshes, revoke works.
func TestAuditM18GrantExpiry(t *testing.T) {
	fr := &steeringFakeRunner{onRun: func(_ context.Context, _ int, _ []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "ok"}, nil
	}}
	svc, _ := setupDispatchSvc(t, fr)
	pattern := "taint:tg_send_message:chat=200"
	if err := svc.CreateGrant("a1", "chat", 555, "taint", pattern); err != nil {
		t.Fatal(err)
	}
	var expires string
	_ = svc.Store.DB().QueryRow(`SELECT COALESCE(expires_at,'') FROM approval_grants
		WHERE kind='taint' AND pattern=?`, pattern).Scan(&expires)
	if expires == "" {
		t.Fatal("taint grant has no expiry")
	}
	exp, err := time.Parse(time.RFC3339, expires)
	if err != nil || time.Until(exp) < 29*24*time.Hour || time.Until(exp) > 31*24*time.Hour {
		t.Fatalf("chat taint grant expiry=%s err=%v", expires, err)
	}
	if !svc.CheckGrant("a1", 555, "taint", pattern) {
		t.Fatal("live taint grant does not hit")
	}
	// Expire it: no longerpass.
	_, _ = svc.Store.DB().Exec(`UPDATE approval_grants SET expires_at=? WHERE kind='taint'`,
		time.Now().UTC().Add(-time.Hour).Format(time.RFC3339))
	if svc.CheckGrant("a1", 555, "taint", pattern) {
		t.Fatal("expired taint grant stillpass")
	}
	// Re-approval refreshes the same row.
	if err := svc.CreateGrant("a1", "chat", 555, "taint", pattern); err != nil {
		t.Fatal(err)
	}
	if !svc.CheckGrant("a1", 555, "taint", pattern) {
		t.Fatal("refreshed taint grant does not hit")
	}
	var rows int
	_ = svc.Store.DB().QueryRow(`SELECT COUNT(*) FROM approval_grants WHERE kind='taint'`).Scan(&rows)
	if rows != 1 {
		t.Fatalf("grant rows=%d want 1 (refresh, not duplicate)", rows)
	}
	// Revoke (admin delete shape) still works.
	_, _ = svc.Store.DB().Exec(`DELETE FROM approval_grants WHERE kind='taint'`)
	if svc.CheckGrant("a1", 555, "taint", pattern) {
		t.Fatal("revoked grant still hits")
	}
	// Account-scope taint grant lives longer; sudo grant no expiry.
	if err := svc.CreateGrant("a1", "account", 0, "taint", pattern); err != nil {
		t.Fatal(err)
	}
	_ = svc.Store.DB().QueryRow(`SELECT COALESCE(expires_at,'') FROM approval_grants
		WHERE kind='taint' AND scope='account'`).Scan(&expires)
	exp, _ = time.Parse(time.RFC3339, expires)
	if time.Until(exp) < 89*24*time.Hour {
		t.Fatalf("account taint grant expiry too short: %s", expires)
	}
	if err := svc.CreateGrant("a1", "chat", 555, "sudo", "sudo:echo"); err != nil {
		t.Fatal(err)
	}
	_ = svc.Store.DB().QueryRow(`SELECT COALESCE(expires_at,'') FROM approval_grants
		WHERE kind='sudo'`).Scan(&expires)
	if expires != "" {
		t.Fatalf("sudo grant unexpectedly expires: %s", expires)
	}
}

// L5: cursor resume polls the launched agent (no duplicate POST);
// local-CLI started-without-agent pauses instead of re-running.
func TestAuditL5CursorResumeFake(t *testing.T) {
	var posts, gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			posts.Add(1)
			http.Error(w, "must not create", http.StatusInternalServerError)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/runs/run-9"):
			gets.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "run-9", "agentId": "bc-9", "status": "FINISHED",
				"result": "cursor resumed and finished",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	fr := &steeringFakeRunner{onRun: func(_ context.Context, _ int, _ []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "ok"}, nil
	}}
	svc, _ := setupDispatchSvc(t, fr)
	ws := t.TempDir()
	svc.ToolsDeps = func(string) *tools.Deps {
		return &tools.Deps{Store: svc.Store, Memory: svc.Memory,
			CursorKey: "test-key", CursorAPIBaseURL: srv.URL,
			CursorPollInterval: time.Millisecond}
	}
	reg := svc.dispatchRegistry()
	mkCursor := func(title string) *dispatch.Task {
		task, _, err := reg.CreateTask(&dispatch.Task{
			AccountID: "a1", ChatID: 100, ChatType: "private", SenderID: 100,
			Initiator: "operator", Kind: dispatch.KindCursor, Title: title,
			Brief: dispatch.Brief{OutputFormat: "摘要", Goal: "修 bug", DoneCriteria: "done", FullAccess: true,
				Extra: map[string]any{"workspace": ws, "prompt": "修 bug"}},
			FullAccess: true, DeliveryMode: "wake", MaxAttempts: 3,
		})
		if err != nil {
			t.Fatal(err)
		}
		claimed, ok, _ := reg.ClaimTask(task.ID, 10, time.Minute)
		if !ok {
			t.Fatal("claim cursor")
		}
		return claimed
	}
	// Launched checkpoint exists: resume polls, never re-creates.
	task := mkCursor("resume poll")
	_, _, _ = reg.CheckpointStep(task.ID, task.LeaseOwner, dispatch.Step{
		StepName:      "cursor:launched",
		OutputSummary: `{"agent_id":"bc-9","run_id":"run-9","url":"https://cursor.com/agents/bc-9"}`,
	})
	task.Attempts = 2
	env := &dispatch.ExecEnv{Registry: reg, Task: task, Owner: task.LeaseOwner}
	outcome, err := svc.executeDispatchTask(context.Background(), task, env)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(outcome.Result, "cursor resumed and finished") {
		t.Fatalf("resume outcome=%q", outcome.Result)
	}
	if posts.Load() != 0 || gets.Load() == 0 {
		t.Fatalf("cursor resume posts=%d gets=%d", posts.Load(), gets.Load())
	}
	// Started (local CLI) without agent id on a later attempt: pause.
	task2 := mkCursor("local cli paused")
	_, _, _ = reg.CheckpointStep(task2.ID, task2.LeaseOwner, dispatch.Step{
		StepName: "cursor:started", OutputSummary: ws})
	task2.Attempts = 2
	env2 := &dispatch.ExecEnv{Registry: reg, Task: task2, Owner: task2.LeaseOwner}
	outcome, err = svc.executeDispatchTask(context.Background(), task2, env2)
	if err != nil {
		t.Fatal(err)
	}
	if !outcome.Paused {
		t.Fatalf("local CLI resume outcome=%+v want paused", outcome)
	}
	if posts.Load() != 0 {
		t.Fatalf("paused cursor task re-dispatched: posts=%d", posts.Load())
	}
}
