package pipeline

// Phase-2 dispatch tests (design §7/§8/§10): selective reporting
// (merge window, silence, must-report), heartbeat zero-cost idle,
// approval awakeable end-to-end, payment signal, memory-proposal
// consolidation, merged context-select judgment, flag-off fallback.

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/dispatch"
	"tgagent/internal/tools"
)

func phase2Svc(t *testing.T, fr *steeringFakeRunner) (*Service, *fakeBridge) {
	t.Helper()
	svc, st := setupDispatchSvc(t, fr)
	// Deterministic policy in tests: no quiet hours.
	_ = st.SetSetting("dispatch_quiet_start", "0")
	_ = st.SetSetting("dispatch_quiet_end", "0")
	bridge := &fakeBridge{}
	svc.BridgeFor = func(string) (core.Bridge, bool) { return bridge, true }
	return svc, bridge
}

func mkDoneTask(t *testing.T, svc *Service, title, result string, mut func(*dispatch.Task)) *dispatch.Task {
	t.Helper()
	reg := svc.dispatchRegistry()
	task := &dispatch.Task{
		AccountID: "a1", ChatID: 100, ChatType: "private", SenderID: 100,
		Initiator: "operator", Kind: dispatch.KindSubagent, Title: title,
		Brief:        dispatch.Brief{Goal: title, DoneCriteria: "done"},
		DeliveryMode: "wake", MaxAttempts: 2,
	}
	if mut != nil {
		mut(task)
	}
	stored, _, err := reg.CreateTask(task)
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := reg.ClaimTask(stored.ID, 10, time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim %v %v", ok, err)
	}
	done, err := reg.Transition(stored.ID, dispatch.StatusDone, dispatch.TransitionOpts{
		LeaseOwner: claimed.LeaseOwner, ResultSummary: result})
	if err != nil {
		t.Fatal(err)
	}
	return done
}

// §7 merge: three completions inside the window become ONE digest
// bubble; delivered_at claimed once each; no foreground model turn.
func TestPhase2MergeWindowDigest(t *testing.T) {
	var runs atomic.Int32
	fr := &steeringFakeRunner{onRun: func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		runs.Add(1)
		return &agent.Result{Text: "relayed"}, nil
	}}
	svc, bridge := phase2Svc(t, fr)
	_ = svc.Store.SetSetting("dispatch_merge_window_seconds", "30")
	// A still-running sibling holds the merge window open.
	reg := svc.dispatchRegistry()
	sibling, _, _ := reg.CreateTask(&dispatch.Task{
		AccountID: "a1", ChatID: 100, ChatType: "private", Initiator: "operator",
		Kind: dispatch.KindSubagent, Title: "查 D",
		Brief: dispatch.Brief{Goal: "查 D", DoneCriteria: "done"}, DeliveryMode: "wake",
	})
	siblingClaim, _, _ := reg.ClaimTask(sibling.ID, 10, time.Minute)
	tasks := []*dispatch.Task{
		mkDoneTask(t, svc, "查 A", "A 結論", nil),
		mkDoneTask(t, svc, "查 B", "B 結論", nil),
		mkDoneTask(t, svc, "查 C", "C 結論", nil),
	}
	for _, task := range tasks {
		if !svc.deliverDispatchTask(task) {
			t.Fatalf("deliver %s", task.ID)
		}
		// Duplicate delivery inside the window dedupes.
		svc.deliverDispatchTask(task)
	}
	if len(bridge.sent) != 0 {
		t.Fatalf("digest sent while sibling still running: %v", bridge.sent)
	}
	// Sibling completes: batch flushes immediately as one digest.
	siblingDone, err := reg.Transition(sibling.ID, dispatch.StatusDone, dispatch.TransitionOpts{
		LeaseOwner: siblingClaim.LeaseOwner, ResultSummary: "D 結論"})
	if err != nil {
		t.Fatal(err)
	}
	tasks = append(tasks, siblingDone)
	svc.deliverDispatchTask(siblingDone)
	if len(bridge.sent) != 1 {
		t.Fatalf("bubbles=%d want exactly 1 merged digest: %v", len(bridge.sent), bridge.sent)
	}
	for _, want := range []string{"4 件完成", "查 A", "查 B", "查 C", "查 D"} {
		if !strings.Contains(bridge.sent[0], want) {
			t.Errorf("digest missing %q: %s", want, bridge.sent[0])
		}
	}
	for _, task := range tasks {
		cur, _ := svc.dispatchRegistry().GetTask(task.ID)
		if cur.DeliveredAt == "" {
			t.Errorf("task %s not marked delivered", task.ID)
		}
	}
	if runs.Load() != 0 {
		t.Errorf("merged digest spent %d foreground model turns, want 0", runs.Load())
	}
	// Re-delivery after flush: still one bubble total (dedupe).
	for _, task := range tasks {
		svc.deliverDispatchTask(task)
	}
	time.Sleep(200 * time.Millisecond)
	if len(bridge.sent) != 1 {
		t.Errorf("redelivery produced extra bubbles: %v", bridge.sent)
	}
	t.Logf("merge: 4 completions -> 1 digest bubble, 0 model turns, dedupe ok")
}

// §7 silence: patrol-ok and own-cancel send nothing but claim delivery.
func TestPhase2SilentClasses(t *testing.T) {
	fr := &steeringFakeRunner{onRun: func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "relayed"}, nil
	}}
	svc, bridge := phase2Svc(t, fr)
	_ = svc.Store.SetSetting("dispatch_merge_window_seconds", "0")
	patrol := mkDoneTask(t, svc, "巡檢", "全部正常", func(task *dispatch.Task) {
		task.ReadOnly = true
		task.Initiator = "routine"
	})
	svc.deliverDispatchTask(patrol)
	reg := svc.dispatchRegistry()
	cancelled, _, _ := reg.CreateTask(&dispatch.Task{
		AccountID: "a1", ChatID: 100, ChatType: "private", Initiator: "operator",
		Kind: dispatch.KindSubagent, Title: "不要了",
		Brief: dispatch.Brief{Goal: "x", DoneCriteria: "y"}, DeliveryMode: "wake",
	})
	cancelled, _ = reg.RequestCancel(cancelled.ID, "operator")
	svc.deliverDispatchTask(cancelled)
	time.Sleep(100 * time.Millisecond)
	if len(bridge.sent) != 0 {
		t.Fatalf("silent classes sent bubbles: %v", bridge.sent)
	}
	for _, id := range []string{patrol.ID, cancelled.ID} {
		cur, _ := reg.GetTask(id)
		if cur.DeliveredAt == "" {
			t.Errorf("silent task %s not claimed delivered", id)
		}
	}
}

// §7 must-report: terminal failure wakes the foreground immediately
// (no merge window), exactly once.
func TestPhase2MustReportFailure(t *testing.T) {
	var relayed atomic.Int32
	fr := &steeringFakeRunner{onRun: func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		if strings.Contains(historyText(history), "status=error") {
			relayed.Add(1)
		}
		return &agent.Result{Text: "任務失敗了，要重試嗎？"}, nil
	}}
	svc, _ := phase2Svc(t, fr)
	_ = svc.Store.SetSetting("dispatch_merge_window_seconds", "60")
	reg := svc.dispatchRegistry()
	task, _, _ := reg.CreateTask(&dispatch.Task{
		AccountID: "a1", ChatID: 100, ChatType: "private", Initiator: "operator",
		Kind: dispatch.KindSubagent, Title: "會失敗",
		Brief: dispatch.Brief{Goal: "x", DoneCriteria: "y"}, DeliveryMode: "wake",
	})
	claimed, _, _ := reg.ClaimTask(task.ID, 10, time.Minute)
	failed, err := reg.Transition(task.ID, dispatch.StatusFailed, dispatch.TransitionOpts{
		LeaseOwner: claimed.LeaseOwner, ErrorClass: "permanent", ErrorText: "boom"})
	if err != nil {
		t.Fatal(err)
	}
	svc.deliverDispatchTask(failed)
	svc.deliverDispatchTask(failed) // dedupe
	deadline := time.Now().Add(5 * time.Second)
	for relayed.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if relayed.Load() != 1 {
		t.Fatalf("failure relayed %d times, want exactly 1 immediate", relayed.Load())
	}
}

// §8 heartbeat idle tick: zero sends, zero model calls.
func TestPhase2HeartbeatIdleZeroCost(t *testing.T) {
	var runs atomic.Int32
	fr := &steeringFakeRunner{onRun: func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		runs.Add(1)
		return &agent.Result{Text: "x"}, nil
	}}
	svc, bridge := phase2Svc(t, fr)
	res := svc.heartbeatTick(time.Now())
	if res == nil || !res.Scan.Empty() {
		t.Fatalf("idle scan not empty: %+v", res)
	}
	if res.ModelCalls != 0 || runs.Load() != 0 || len(bridge.sent) != 0 {
		t.Fatalf("idle heartbeat cost: model_calls=%d runs=%d sent=%v",
			res.ModelCalls, runs.Load(), bridge.sent)
	}
}

// §5.4 awakeable end-to-end: subagent asks, parks (no goroutine),
// operator DM gets the question, natural reply signals the task,
// resumed run completes with the answer.
func TestPhase2ApprovalAwakeableE2E(t *testing.T) {
	var subRuns atomic.Int32
	var svc *Service
	fr := &steeringFakeRunner{onRun: func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		text := historyText(history)
		if strings.Contains(text, "任務簡報") {
			n := subRuns.Add(1)
			if n == 1 {
				tasks, _ := svc.dispatchRegistry().ListTasks("a1", 100, 5, dispatch.StatusRunning)
				if len(tasks) == 0 {
					return &agent.Result{Text: "no task"}, nil
				}
				tc := core.ToolContext{AccountID: "a1", ChatID: 100, ChatType: "private",
					SenderID: 100, Initiator: "subagent", TaskID: tasks[0].ID}
				out, err := svc.taskQuestionTool(ctx, tc, "選 A 還是 B？", []string{"A", "B"}, false)
				if err != nil {
					return nil, err
				}
				return &agent.Result{Text: out}, nil
			}
			return &agent.Result{Text: "依回答完成：" + text[strings.LastIndex(text, "operator 回答"):]}, nil
		}
		return &agent.Result{Text: "relayed"}, nil
	}}
	var bridge *fakeBridge
	svc, bridge = phase2Svc(t, fr)
	_ = svc.Store.SetSetting("dispatch_merge_window_seconds", "0")
	out, err := svc.dispatchTaskTool(context.Background(), verifyTC(), dispatch.Brief{
		Goal: "需要決策的任務", DoneCriteria: "依回答完成", OutputFormat: "結論一句",
	}, "subagent", 0)
	if err != nil {
		t.Fatal(err)
	}
	id := parseTaskID(t, out)
	waitStatus(t, svc, id, dispatch.StatusWaitingInput, 10*time.Second)
	svc.WaitDispatchTasks()
	if got := svc.dispatchManager().RunningCount(); got != 0 {
		t.Fatalf("waiting task holds %d goroutines", got)
	}
	// Operator DM question sent.
	var questionMsgID int
	for i, sent := range bridge.sent {
		if strings.Contains(sent, "選 A 還是 B") {
			questionMsgID = i + 1
		}
	}
	if questionMsgID == 0 {
		t.Fatalf("operator question not sent: %v", bridge.sent)
	}
	// Natural reply to the question signals the parked task.
	msg := core.IncomingMessage{AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, SenderName: "Boss", IsOperator: true, MsgID: 900,
		ReplyToID: questionMsgID, Text: "選 A", At: time.Now()}
	if !svc.matchAskReply(msg) {
		t.Fatal("operator reply not matched to waiting task")
	}
	done := waitStatus(t, svc, id, dispatch.StatusDone, 10*time.Second)
	if !strings.Contains(done.ResultSummary, "選 A") {
		t.Fatalf("resumed result missing answer: %q", done.ResultSummary)
	}
	t.Logf("awakeable: parked goroutine=0, DM question, reply signal, resumed done")
}

// Payment decision signals a task parked on the intent.
func TestPhase2PaymentSignalWakesTask(t *testing.T) {
	fr := &steeringFakeRunner{onRun: func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "relayed"}, nil
	}}
	svc, _ := phase2Svc(t, fr)
	reg := svc.dispatchRegistry()
	task, _, _ := reg.CreateTask(&dispatch.Task{
		AccountID: "a1", ChatID: 100, ChatType: "private", Initiator: "operator",
		Kind: dispatch.KindSubagent, Title: "付款任務",
		Brief: dispatch.Brief{Goal: "pay", DoneCriteria: "paid"}, DeliveryMode: "wake",
	})
	claimed, _, _ := reg.ClaimTask(task.ID, 10, time.Minute)
	if _, err := reg.Transition(task.ID, dispatch.StatusWaitingApproval, dispatch.TransitionOpts{
		LeaseOwner: claimed.LeaseOwner, ProgressNote: "付款待核准"}); err != nil {
		t.Fatal(err)
	}
	// Payment intent row + link, operator approves in private chat.
	if _, err := svc.Store.DB().Exec(`INSERT INTO payment_intents(id,wallet_id,chain,asset,to_address,amount,status,created_at,updated_at)
		VALUES('pay1','w1','tron','USDT','TAddr','10','proposed',datetime('now'),datetime('now'))`); err != nil {
		t.Fatal(err)
	}
	_ = svc.Store.SetSetting("payment_task:pay1", task.ID)
	svc.ApprovePayment = func(ctx context.Context, accountID, intentID string) (string, error) {
		return "付款已執行", nil
	}
	msg := core.IncomingMessage{AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, IsOperator: true, Text: "approve pay1", At: time.Now()}
	if !svc.handleOperatorCommand(msg) {
		t.Fatal("approve command not handled")
	}
	cur, _ := reg.GetTask(task.ID)
	if cur.Status != dispatch.StatusQueued && cur.Status != dispatch.StatusRunning {
		t.Fatalf("task not woken by payment approval: %s", cur.Status)
	}
	events, _ := reg.InboxForTask(task.ID, dispatch.EventSteer)
	found := false
	for _, ev := range events {
		if strings.Contains(ev.PayloadJSON, "pay1") {
			found = true
		}
	}
	if !found {
		t.Fatal("payment outcome steer not recorded")
	}
}

// §4.5 proposal queue: dedupe, conflict stays operator-only, novel
// auto-approves only when enabled, subagent proposal never supersedes
// the operator-approved value.
func TestPhase2ProposalConsolidation(t *testing.T) {
	fr := &steeringFakeRunner{onRun: func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "x"}, nil
	}}
	svc, _ := phase2Svc(t, fr)
	approved, err := svc.Memory.AddApproved("a1", "global", 0,
		"專案代號是 BLUE-7，部署在台北機房", "operator:100")
	if err != nil {
		t.Fatal(err)
	}
	propose := func(content string) string {
		lt, err := svc.Memory.Propose("a1", "global", 100, content, "subagent:sub_x:100:bot")
		if err != nil {
			t.Fatal(err)
		}
		return lt.ID
	}
	dup1 := propose("使用者喜歡喝手沖咖啡")
	dup2 := propose("使用者喜歡喝手沖咖啡")
	conflict := propose("專案代號是 RED-9，部署在台北機房")
	novel := propose("使用者週末固定去爬山")
	_ = dup1

	stats := svc.ConsolidateMemoryProposals("a1")
	if stats.Pending != 4 || stats.Deduped != 1 || stats.Conflicts != 1 || stats.AutoApproved != 0 {
		t.Fatalf("stats=%+v want pending=4 deduped=1 conflicts=1 auto=0", stats)
	}
	if lt, _ := svc.Memory.GetFull(dup2); lt.Status != "rejected" {
		t.Errorf("duplicate status=%s want rejected", lt.Status)
	}
	if lt, _ := svc.Memory.GetFull(conflict); lt.Status != "pending" {
		t.Errorf("conflict status=%s want pending (operator-only)", lt.Status)
	}
	// Even operator approval of the conflict cannot supersede the
	// operator-approved value (subagent source guard).
	if _, err := svc.Store.DB().Exec(`UPDATE memories SET replaces_id=? WHERE id=?`,
		approved.ID, conflict); err != nil {
		t.Fatal(err)
	}
	superseded, err := svc.Memory.ApproveMemory(conflict)
	if err != nil || superseded {
		t.Fatalf("subagent proposal superseded operator value: %v %v", superseded, err)
	}
	if lt, _ := svc.Memory.GetFull(approved.ID); lt.Status != "approved" {
		t.Fatalf("operator value status=%s want approved", lt.Status)
	}
	// Auto-approve enabled: novel approves, nothing else changes.
	_ = svc.Store.SetSetting("dispatch_proposal_autoapprove", "1")
	stats = svc.ConsolidateMemoryProposals("a1")
	if stats.AutoApproved != 2 {
		t.Fatalf("auto stats=%+v want auto=2 (kept dup + novel, both non-conflicting)", stats)
	}
	if lt, _ := svc.Memory.GetFull(novel); lt.Status != "approved" {
		t.Errorf("novel status=%s want approved", lt.Status)
	}
	t.Logf("proposals: dedupe=1 conflict operator-only, supersede blocked, auto-approve gated")
}

// Merged judgment parse + deterministic category selector.
func TestPhase2MergedJudgmentParse(t *testing.T) {
	sel, ok := parseContextSelectionJSON(
		`{"should_handle":true,"selected_message_ids":[],"mode":"react","dispatch_mode":"dispatch","tool_categories":["host","bogus","chat","host"],"task_summary":"x","ack_text":"好","reason":"r"}`,
		map[int]bool{}, map[int]bool{})
	if !ok || sel.DispatchMode != "dispatch" {
		t.Fatalf("parse dispatch_mode: ok=%v sel=%+v", ok, sel)
	}
	if len(sel.ToolCategories) != 2 {
		t.Fatalf("categories=%v want [host chat] deduped/filtered", sel.ToolCategories)
	}
	selector := categoryToolSelector([]string{"host"})
	names := selector("anything", tools.Catalog())
	has := map[string]bool{}
	for _, n := range names {
		has[n] = true
	}
	if !has["bash"] && !has["search_tools"] {
		t.Errorf("category selector missing host/core tools: %v", names)
	}
	if has["payment_propose"] {
		t.Errorf("wallet tool leaked into host category selection")
	}
}

// Flag off: dispatcher paths refuse, heartbeat inert (production
// fallback unchanged).
func TestPhase2FlagOffFallback(t *testing.T) {
	fr := &steeringFakeRunner{onRun: func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "x"}, nil
	}}
	svc, _ := phase2Svc(t, fr)
	_ = svc.Store.SetSetting("dispatcher_enabled", "0")
	if _, err := svc.dispatchTaskTool(context.Background(), verifyTC(),
		dispatch.Brief{Goal: "x", DoneCriteria: "y"}, "subagent", 0); err == nil {
		t.Fatal("dispatch_task must refuse when dispatcher_enabled=0")
	}
	if res := svc.heartbeatTick(time.Now()); res != nil {
		t.Fatalf("heartbeat must be inert when disabled: %+v", res)
	}
}
