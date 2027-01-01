package pipeline

// Phase-3 dispatch tests (design §8/§9/§10): proactive watchlist
// patrols (opt-in, daily cap, silent no-anomaly), Feed morning
// digest (once/day, empty silent), stale steer-first via
// heartbeatTick, and the taint approval flow (approve mints
// once-token + scoped grant, parked task signalled).

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/dispatch"
)

func phase3Svc(t *testing.T, reply string) (*Service, *fakeBridge, *atomic.Int32) {
	t.Helper()
	var runs atomic.Int32
	fr := &steeringFakeRunner{onRun: func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		runs.Add(1)
		return &agent.Result{Text: reply}, nil
	}}
	svc, bridge := phase2Svc(t, fr)
	return svc, bridge, &runs
}

func operatorTC() core.ToolContext {
	return core.ToolContext{AccountID: "a1", ChatID: 100, ChatType: "private",
		Initiator: "operator", SenderID: 100, FullAccess: true}
}

// Watchlist patrol: opt-in gate, dispatch as read-only heartbeat
// patrol, daily cap, no-anomaly result silent.
func TestPhase3WatchlistPatrol(t *testing.T) {
	svc, bridge, _ := phase3Svc(t, "全部正常")
	ctx := context.Background()
	// Non-operator cannot manage the watchlist.
	member := operatorTC()
	member.Initiator = "member"
	if _, err := svc.watchManageTool(ctx, member, "add", "", "x", "check", 1, true); err == nil {
		t.Fatal("member watch add allowed")
	}
	if _, err := svc.watchManageTool(ctx, operatorTC(), "add", "", "服務健康", "檢查服務是否正常", 1, true); err != nil {
		t.Fatal(err)
	}
	// Proactive off by default: no patrol.
	res := svc.proactivePass(time.Now())
	if res.PatrolsDispatched != 0 {
		t.Fatalf("patrol dispatched while proactive off: %+v", res)
	}
	_ = svc.Store.SetSetting("dispatch_proactive_enabled", "1")
	// Isolate from the digest (covered by its own test).
	_ = svc.Store.SetSetting("dispatch_digest_last:a1",
		time.Now().In(svc.reportLocation()).Format("2006-01-02"))
	res = svc.proactivePass(time.Now())
	if res.PatrolsDispatched != 1 {
		t.Fatalf("patrols=%+v", res)
	}
	svc.WaitDispatchTasks()
	reg := svc.dispatchRegistry()
	tasks, _ := reg.ListTasks("a1", 100, 10, dispatch.StatusDone)
	if len(tasks) != 1 || !dispatch.IsPatrol(tasks[0]) {
		t.Fatalf("patrol task=%+v", tasks)
	}
	// No-anomaly patrol is silent: delivered claimed, nothing sent.
	if tasks[0].DeliveredAt == "" {
		t.Fatal("patrol result not claimed delivered (silent path)")
	}
	if len(bridge.sent) != 0 {
		t.Fatalf("silent patrol sent bubbles: %v", bridge.sent)
	}
	// Second pass same day: daily accounting dedupes the item.
	res = svc.proactivePass(time.Now())
	if res.PatrolsDispatched != 0 {
		t.Fatalf("patrol re-dispatched same day: %+v", res)
	}
}

// Patrol cap: cap=1 with two due items dispatches one.
func TestPhase3PatrolDailyCap(t *testing.T) {
	svc, _, _ := phase3Svc(t, "正常")
	_ = svc.Store.SetSetting("dispatch_proactive_enabled", "1")
	_ = svc.Store.SetSetting("dispatch_proactive_daily_cap", "1")
	ctx := context.Background()
	for _, title := range []string{"巡檢甲", "巡檢乙"} {
		if _, err := svc.watchManageTool(ctx, operatorTC(), "add", "", title, "檢查"+title, 1, true); err != nil {
			t.Fatal(err)
		}
	}
	res := svc.proactivePass(time.Now())
	if res.PatrolsDispatched != 1 || res.PatrolsCapped != 1 {
		t.Fatalf("cap result=%+v", res)
	}
	svc.WaitDispatchTasks()
}

// Morning digest: sent once per day when there is content; empty
// digest silent; second tick same day no repeat.
func TestPhase3MorningDigest(t *testing.T) {
	svc, bridge, _ := phase3Svc(t, "ok")
	_ = svc.Store.SetSetting("dispatch_proactive_enabled", "1")
	loc := svc.reportLocation()
	morning := time.Date(2027, 1, 2, 9, 0, 0, 0, loc)
	// Account exists but nothing in the digest window: silent.
	done := mkDoneTask(t, svc, "研究 X", "X 結論", nil)
	_, _ = svc.Store.DB().Exec(`UPDATE agent_tasks SET finished_at=? WHERE id=?`,
		morning.Add(-48*time.Hour).UTC().Format(time.RFC3339), done.ID)
	res := svc.proactivePass(morning)
	if res.DigestsSent != 0 || len(bridge.sent) != 0 {
		t.Fatalf("empty digest sent: %+v %v", res, bridge.sent)
	}
	// Next day with a fresh completion: one digest bubble.
	next := morning.Add(24 * time.Hour)
	_, _ = svc.Store.DB().Exec(`UPDATE agent_tasks SET finished_at=? WHERE id=?`,
		next.Add(-time.Hour).UTC().Format(time.RFC3339), done.ID)
	res = svc.proactivePass(next)
	if res.DigestsSent != 1 {
		t.Fatalf("digest not sent: %+v", res)
	}
	joined := strings.Join(bridge.sent, "\n")
	found := strings.Contains(joined, "晨間彙報") && strings.Contains(joined, "研究 X")
	if !found {
		t.Fatalf("digest bubble missing: %v", bridge.sent)
	}
	before := len(bridge.sent)
	res = svc.proactivePass(next.Add(time.Hour))
	if res.DigestsSent != 0 || len(bridge.sent) != before {
		t.Fatalf("digest repeated same day: %+v", res)
	}
}

// Stale steer-first through heartbeatTick: first tick steers the
// subagent (inbox event), operator not notified.
func TestPhase3StaleSteerFirstTick(t *testing.T) {
	svc, bridge, _ := phase3Svc(t, "ok")
	reg := svc.dispatchRegistry()
	task, _, _ := reg.CreateTask(&dispatch.Task{
		AccountID: "a1", ChatID: 100, ChatType: "private", Initiator: "operator",
		Kind: dispatch.KindSubagent, Title: "長任務",
		Brief: dispatch.Brief{Goal: "長任務", DoneCriteria: "done"}, DeliveryMode: "wake",
	})
	claimed, ok, _ := reg.ClaimTask(task.ID, 10, time.Hour)
	if !ok {
		t.Fatal("claim")
	}
	// progress_at basis (audit M1): stamp real progress through the
	// production path, then inject a clock 31m later. No backdating
	// updated_at — lease renewals must not mask staleness, and the
	// scan keys on progress_at.
	if err := reg.UpdateProgress(task.ID, claimed.LeaseOwner, "started: attempt 1"); err != nil {
		t.Fatal(err)
	}
	res := svc.heartbeatTick(time.Now().Add(31 * time.Minute))
	if res == nil || len(res.StaleSteered) != 1 || len(res.StaleNotified) != 0 {
		t.Fatalf("tick res=%+v", res)
	}
	if len(bridge.sent) != 0 {
		t.Fatalf("operator notified on first stale sighting: %v", bridge.sent)
	}
	events, _ := reg.InboxForTask(task.ID, dispatch.EventSteer)
	if len(events) != 1 {
		t.Fatalf("steer events=%d", len(events))
	}
	if res.ModelCalls != 0 {
		t.Fatal("heartbeat model calls must stay 0")
	}
}

// Taint approval flow: approve once mints a consumable token;
// approve chat creates a recipient-scoped grant; parked task is
// signalled awakeable-style.
func TestPhase3TaintApproveFlow(t *testing.T) {
	svc, _, _ := phase3Svc(t, "ok")
	reg := svc.dispatchRegistry()
	// Parked background task waiting on the taint approval.
	task, _, _ := reg.CreateTask(&dispatch.Task{
		AccountID: "a1", ChatID: 100, ChatType: "private", Initiator: "operator",
		Kind: dispatch.KindSubagent, Title: "外送任務",
		Brief: dispatch.Brief{Goal: "外送", DoneCriteria: "done"}, DeliveryMode: "wake",
	})
	if _, ok, _ := reg.ClaimTask(task.ID, 10, time.Hour); !ok {
		t.Fatal("claim")
	}
	pattern := "taint:tg_send_message:chat=200"
	payload := pattern + " :: 本對話讀過私人資料（wallet），tg_send_message 要對外傳送，需操作者核准。"
	_, _ = svc.Store.DB().Exec(`INSERT INTO approvals(id,kind,payload,status,created_at)
		VALUES('taint1','taint',?,'pending',?)`, payload, time.Now().UTC().Format(time.RFC3339))
	svc.SetApprovalMetaFull("taint1", approvalMeta{AccountID: "a1", ChatID: 100, Initiator: "subagent", TaskID: task.ID})
	tc := operatorTC()
	tc.TaskID = task.ID
	tc.Initiator = "subagent"
	if err := svc.parkTaskForApproval(tc, "taint1", "外送核准"); err != nil {
		t.Fatal(err)
	}
	parked, _ := reg.GetTask(task.ID)
	if parked.Status != dispatch.StatusWaitingApproval {
		t.Fatalf("task not parked: %s", parked.Status)
	}
	// Operator approves once.
	msg := core.IncomingMessage{AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, Text: "approve taint1", IsOperator: true, At: time.Now()}
	if !svc.handleOperatorCommand(msg) {
		t.Fatal("approve not handled")
	}
	if svc.ConsumeTaintOnce("a1", 999, task.ID, pattern) {
		t.Fatal("once token spent from another chat")
	}
	if svc.ConsumeTaintOnce("a1", 100, "sub_other", pattern) {
		t.Fatal("once token spent by another task")
	}
	if !svc.ConsumeTaintOnce("a1", 100, task.ID, pattern) {
		t.Fatal("once token not minted")
	}
	if svc.ConsumeTaintOnce("a1", 100, task.ID, pattern) {
		t.Fatal("once token reused")
	}
	if svc.CheckGrant("a1", 100, "taint", pattern) {
		t.Fatal("once approve must not create a standing grant")
	}
	// Parked task signalled back to queued.
	woken, _ := reg.GetTask(task.ID)
	if woken.Status != dispatch.StatusQueued {
		t.Fatalf("task not woken: %s", woken.Status)
	}
	// approve chat creates the scoped grant (revocable via admin).
	_, _ = svc.Store.DB().Exec(`INSERT INTO approvals(id,kind,payload,status,created_at)
		VALUES('taint2','taint',?,'pending',?)`, payload, time.Now().UTC().Format(time.RFC3339))
	svc.SetApprovalMeta("taint2", "a1", 100, "subagent")
	msg.Text = "approve taint2 chat"
	if !svc.handleOperatorCommand(msg) {
		t.Fatal("approve chat not handled")
	}
	if !svc.CheckGrant("a1", 100, "taint", pattern) {
		t.Fatal("scoped grant not created")
	}
	if svc.CheckGrant("a1", 999, "taint", pattern) {
		t.Fatal("chat-scoped grant leaked to other chats")
	}
	if svc.CheckGrant("a1", 100, "taint", "taint:tg_send_message:chat=201") {
		t.Fatal("grant leaked to another recipient")
	}
	// Revoke (admin delete path equivalent): blocked again.
	_, _ = svc.Store.DB().Exec(`DELETE FROM approval_grants WHERE kind='taint'`)
	if svc.CheckGrant("a1", 100, "taint", pattern) {
		t.Fatal("revoked grant still hits")
	}
	// PatternFor extraction.
	if got := PatternFor("taint", payload); got != pattern {
		t.Fatalf("PatternFor=%q", got)
	}
}
