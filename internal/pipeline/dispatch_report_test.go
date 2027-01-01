package pipeline

// Audit M4/M15/M16/M17 tests: delivery reliability (send-then-mark,
// outbox redelivery, inbox replay), per-chat single-writer default,
// flag-off delivery收尾, unified boolean parsing.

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

func backdateOutbox(t *testing.T, svc *Service, taskID string, age time.Duration) {
	t.Helper()
	old := time.Now().Add(-age).UTC().Format(time.RFC3339)
	if _, err := svc.Store.DB().Exec(
		`UPDATE outbox SET created_at=? WHERE task_id=?`, old, taskID); err != nil {
		t.Fatal(err)
	}
}

func backdateInbox(t *testing.T, svc *Service, taskID string, age time.Duration) {
	t.Helper()
	old := time.Now().Add(-age).UTC().Format(time.RFC3339)
	if _, err := svc.Store.DB().Exec(
		`UPDATE inbox SET created_at=? WHERE task_id=?`, old, taskID); err != nil {
		t.Fatal(err)
	}
}

// M4 crash window 1: task claimed delivered (delivered_at set) but
// the send never happened and the outbox intent is still pending.
// Heartbeat sweep must redeliver exactly once; a second sweep must
// not repeat it.
func TestM4OutboxSweepRedeliversClaimedButUnsent(t *testing.T) {
	var relayed atomic.Int32
	fr := &steeringFakeRunner{onRun: func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		if strings.Contains(historyText(history), "status=ok") {
			relayed.Add(1)
		}
		return &agent.Result{Text: "relayed"}, nil
	}}
	svc, _ := phase2Svc(t, fr)
	task := mkDoneTask(t, svc, "崩潰窗任務", "結果 R", nil)
	reg := svc.dispatchRegistry()
	// Simulate claim-before-send crash: delivered_at stamped,
	// outbox intent pending, nothing injected/sent.
	if !reg.MarkDelivered(task.ID) {
		t.Fatal("claim failed")
	}
	if _, err := reg.AddOutbox(dispatch.OutboxEvent{
		AccountID: "a1", ChatID: 100, TaskID: task.ID,
		DedupeKey: "deliver:" + task.ID, PayloadJSON: "{}",
	}); err != nil {
		t.Fatal(err)
	}
	backdateOutbox(t, svc, task.ID, 10*time.Minute)

	if n := svc.redeliverPendingOutbox(time.Now()); n != 1 {
		t.Fatalf("sweep resolved %d, want 1", n)
	}
	deadline := time.Now().Add(5 * time.Second)
	for relayed.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if relayed.Load() != 1 {
		t.Fatalf("redelivered %d times, want exactly 1", relayed.Load())
	}
	// Second sweep: outbox marked sent, no repeat.
	if n := svc.redeliverPendingOutbox(time.Now()); n != 0 {
		t.Fatalf("second sweep resolved %d, want 0", n)
	}
	time.Sleep(300 * time.Millisecond)
	if relayed.Load() != 1 {
		t.Fatalf("duplicate redelivery: %d", relayed.Load())
	}
}

// M4 crash window 2: merged digest send fails (no bridge). Tasks
// must stay undelivered; once the bridge is back, heartbeat
// redelivers the batch exactly once.
func TestM4MergedDigestSendFailureStaysUndelivered(t *testing.T) {
	fr := &steeringFakeRunner{onRun: func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "x"}, nil
	}}
	svc, bridge := phase2Svc(t, fr)
	t1 := mkDoneTask(t, svc, "任務甲", "甲結論", nil)
	t2 := mkDoneTask(t, svc, "任務乙", "乙結論", nil)

	svc.BridgeFor = nil // bridge down: sendBubbles returns 0
	svc.flushReportTasks([]*dispatch.Task{t1, t2})
	reg := svc.dispatchRegistry()
	for _, task := range []*dispatch.Task{t1, t2} {
		cur, _ := reg.GetTask(task.ID)
		if cur.DeliveredAt != "" {
			t.Fatalf("task %s marked delivered despite send failure", task.ID)
		}
	}
	if len(bridge.sent) != 0 {
		t.Fatalf("sent while bridge down: %v", bridge.sent)
	}

	// Bridge back: heartbeat due-report flush redelivers once.
	svc.BridgeFor = func(string) (core.Bridge, bool) { return bridge, true }
	_ = svc.Store.SetSetting("dispatch_merge_window_seconds", "0")
	svc.flushDueReports(time.Now())
	if len(bridge.sent) != 1 {
		t.Fatalf("redelivered bubbles=%d want 1 digest: %v", len(bridge.sent), bridge.sent)
	}
	for _, task := range []*dispatch.Task{t1, t2} {
		cur, _ := reg.GetTask(task.ID)
		if cur.DeliveredAt == "" {
			t.Errorf("task %s not delivered after redelivery", task.ID)
		}
	}
	// No duplicate on the next flush.
	svc.flushDueReports(time.Now())
	svc.flushReportTasks([]*dispatch.Task{t1, t2})
	if len(bridge.sent) != 1 {
		t.Fatalf("duplicate digest after success: %v", bridge.sent)
	}
}

// M4 inbox replay: handoff event pending, task done but never
// delivered (crash between Emit and delivery). Heartbeat replay
// delivers once and marks the event processed.
func TestM4InboxReplayDeliversUndeliveredHandoff(t *testing.T) {
	var relayed atomic.Int32
	fr := &steeringFakeRunner{onRun: func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		if strings.Contains(historyText(history), "inbox 結果") {
			relayed.Add(1)
		}
		return &agent.Result{Text: "relayed"}, nil
	}}
	svc, _ := phase2Svc(t, fr)
	task := mkDoneTask(t, svc, "inbox 任務", "inbox 結果", nil)
	reg := svc.dispatchRegistry()
	if _, err := reg.Emit(task, dispatch.EventHandoff, "handoff:"+task.ID,
		map[string]any{"result_summary": "inbox 結果"}); err != nil {
		t.Fatal(err)
	}
	backdateInbox(t, svc, task.ID, 10*time.Minute)

	if n := svc.replayPendingInbox(time.Now()); n != 1 {
		t.Fatalf("replay resolved %d, want 1", n)
	}
	deadline := time.Now().Add(5 * time.Second)
	for relayed.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if relayed.Load() != 1 {
		t.Fatalf("handoff relayed %d times, want 1", relayed.Load())
	}
	cur, _ := reg.GetTask(task.ID)
	if cur.DeliveredAt == "" {
		t.Fatal("task not marked delivered after replay")
	}
	if n := svc.replayPendingInbox(time.Now()); n != 0 {
		t.Fatalf("second replay resolved %d, want 0", n)
	}
}

// M16: flag switched off with an undelivered merged report pending:
// heartbeat tick still finishes delivery （收尾） but returns nil and
// runs no proactive pass.
func TestM16FlagOffHeartbeatStillDeliversExisting(t *testing.T) {
	fr := &steeringFakeRunner{onRun: func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "x"}, nil
	}}
	svc, bridge := phase2Svc(t, fr)
	_ = svc.Store.SetSetting("dispatch_merge_window_seconds", "0")
	t1 := mkDoneTask(t, svc, "收尾甲", "甲", nil)
	t2 := mkDoneTask(t, svc, "收尾乙", "乙", nil)
	_ = svc.Store.SetSetting("dispatcher_enabled", "0")
	_ = svc.Store.SetSetting("dispatch_proactive_enabled", "1")

	if res := svc.heartbeatTick(time.Now()); res != nil {
		t.Fatalf("disabled tick must return nil, got %+v", res)
	}
	if len(bridge.sent) != 1 {
		t.Fatalf("existing tasks not delivered after flag off: %v", bridge.sent)
	}
	reg := svc.dispatchRegistry()
	for _, task := range []*dispatch.Task{t1, t2} {
		cur, _ := reg.GetTask(task.ID)
		if cur.DeliveredAt == "" {
			t.Errorf("task %s undelivered after flag-off收尾", task.ID)
		}
	}
	// New dispatch still refused while off.
	if _, err := svc.dispatchTaskTool(context.Background(), verifyTC(),
		dispatch.Brief{Goal: "x", DoneCriteria: "y"}, "subagent", 0); err == nil {
		t.Fatal("dispatch_task must refuse when dispatcher_enabled=0")
	}
	// Re-enable: full tick resumes without restart.
	_ = svc.Store.SetSetting("dispatcher_enabled", "1")
	if res := svc.heartbeatTick(time.Now()); res == nil {
		t.Fatal("re-enabled tick must run full heartbeat")
	}
}

// M17: one boolean parser for dispatch settings.
func TestM17DispatchSettingBoolParsing(t *testing.T) {
	fr := &steeringFakeRunner{onRun: func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		return &agent.Result{Text: "x"}, nil
	}}
	svc, _ := phase2Svc(t, fr)
	cases := []struct {
		raw  string
		def  bool
		want bool
	}{
		{"1", false, true}, {"true", false, true}, {"YES", false, true}, {"on", false, true},
		{"0", true, false}, {"false", true, false}, {"No", true, false}, {"off", true, false},
		{"", true, true}, {"", false, false},
		{"garbage", true, true}, {"garbage", false, false},
	}
	for _, c := range cases {
		_ = svc.Store.SetSetting("dispatch_report_judge", c.raw)
		if got := svc.dispatchSettingBool("dispatch_report_judge", c.def); got != c.want {
			t.Errorf("raw=%q def=%v got %v want %v", c.raw, c.def, got, c.want)
		}
	}
	// Wired switches follow the same parser.
	_ = svc.Store.SetSetting("dispatch_proactive_enabled", "true")
	if !svc.proactiveEnabled() {
		t.Error("proactive_enabled=true must enable")
	}
	_ = svc.Store.SetSetting("dispatch_stale_steer_first", "off")
	if svc.staleSteerFirst() {
		t.Error("stale_steer_first=off must disable")
	}
}

// M15: default per-chat foreground single-writer — same chat turns
// never run concurrently; different chats may.
func TestM15PerChatSingleWriterDefault(t *testing.T) {
	if DefaultMaxConcurrentSessions != 1 {
		t.Fatalf("default max concurrent sessions=%d want 1", DefaultMaxConcurrentSessions)
	}
	var activeNow, maxSameChat atomic.Int32
	release := make(chan struct{})
	started := make(chan int64, 10)
	fr := &steeringFakeRunner{onRun: func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		cur := activeNow.Add(1)
		for {
			prev := maxSameChat.Load()
			if cur <= prev || maxSameChat.CompareAndSwap(prev, cur) {
				break
			}
		}
		started <- int64(call)
		defer activeNow.Add(-1)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &agent.Result{Text: "done"}, nil
	}}
	svc, _ := phase2Svc(t, fr)
	pol := svc.policy("a1", 100)
	if pol.MaxConcurrentSessions != 1 {
		t.Fatalf("resolved policy max sessions=%d want 1 (default)", pol.MaxConcurrentSessions)
	}
	msg := func(chatID int64, text string, id int) core.IncomingMessage {
		return core.IncomingMessage{AccountID: "a1", ChatID: chatID, ChatType: "private",
			SenderID: 100, SenderName: "Boss", IsOperator: true, Text: text, MsgID: id, At: time.Now()}
	}
	// Two batches same chat: second must queue, not run parallel.
	svc.dispatchTurnBatch([]core.IncomingMessage{msg(100, "第一件", 1)}, pol)
	<-started
	svc.dispatchTurnBatch([]core.IncomingMessage{msg(100, "第二件", 2)}, pol)
	select {
	case <-started:
		t.Fatal("second same-chat turn started concurrently (single-writer violated)")
	case <-time.After(300 * time.Millisecond):
	}
	if got := maxSameChat.Load(); got != 1 {
		t.Fatalf("same-chat max concurrent=%d want 1", got)
	}
	// Different chat may run in parallel.
	pol2 := svc.policy("a1", 200)
	svc.dispatchTurnBatch([]core.IncomingMessage{msg(200, "別的聊天室", 3)}, pol2)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("different-chat turn did not run in parallel")
	}
	close(release)
	// Queued same-chat turn eventually runs.
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("queued same-chat turn never ran after release")
	}
}
