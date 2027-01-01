package dispatch

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// §7 selective-reporting table: every class decided deterministically.
func TestDecideReportTable(t *testing.T) {
	day := ReportContext{Now: time.Date(2027, 1, 1, 14, 0, 0, 0, time.UTC),
		LastUserAt: time.Date(2027, 1, 1, 13, 55, 0, 0, time.UTC), LocalHour: 14}
	night := ReportContext{Now: time.Date(2027, 1, 1, 3, 0, 0, 0, time.UTC),
		LastUserAt: time.Date(2026, 12, 31, 20, 0, 0, 0, time.UTC), LocalHour: 3}
	nightActive := night
	nightActive.LastUserAt = time.Date(2027, 1, 1, 2, 50, 0, 0, time.UTC)

	mk := func(status Status, mut func(*Task)) *Task {
		task := &Task{ID: "sub_x", AccountID: "a1", ChatID: 100, Status: status,
			Initiator: "operator", DeliveryMode: "wake", ResultSummary: "結論"}
		if mut != nil {
			mut(task)
		}
		return task
	}
	cases := []struct {
		name string
		task *Task
		ctx  ReportContext
		want ReportAction
		must bool
	}{
		{"progress-running", mk(StatusRunning, nil), day, ReportSilent, false},
		{"queued", mk(StatusQueued, nil), day, ReportSilent, false},
		{"question", mk(StatusWaitingInput, nil), night, ReportNow, true},
		{"approval", mk(StatusWaitingApproval, nil), night, ReportNow, true},
		{"failed", mk(StatusFailed, nil), night, ReportNow, true},
		{"paused-budget", mk(StatusPaused, nil), night, ReportNow, true},
		{"cancelled-own", mk(StatusCancelled, nil), day, ReportSilent, false},
		{"cancelled-notify", mk(StatusCancelled, func(t *Task) { t.Brief.Notify = true }), day, ReportNow, true},
		{"done-day", mk(StatusDone, nil), day, ReportMerge, false},
		{"done-night-inactive", mk(StatusDone, nil), night, ReportDefer, false},
		{"done-night-active", mk(StatusDone, nil), nightActive, ReportDefer, false}, // defer is OR: quiet hours alone defers (M21)
		{"done-explicit-notify-night", mk(StatusDone, func(t *Task) { t.Brief.Notify = true }), night, ReportNow, true},
		{"done-silent-mode", mk(StatusDone, func(t *Task) { t.DeliveryMode = "silent" }), day, ReportSilent, false},
		{"patrol-ok", mk(StatusDone, func(t *Task) {
			t.ReadOnly, t.Initiator, t.ResultSummary = true, "routine", "全部正常"
		}), day, ReportSilent, false},
		{"patrol-anomaly", mk(StatusDone, func(t *Task) {
			t.ReadOnly, t.Initiator, t.ResultSummary = true, "heartbeat", "發現異常：服務 down"
		}), day, ReportMerge, false},
		{"patrol-failed", mk(StatusFailed, func(t *Task) {
			t.ReadOnly, t.Initiator = true, "routine"
		}), day, ReportNow, true},
		{"group-done", mk(StatusDone, func(t *Task) { t.ChatType = "group" }), day, ReportMerge, false},
	}
	correct := 0
	for _, c := range cases {
		dec := DecideReport(c.task, c.ctx)
		ok := dec.Action == c.want && dec.MustReport == c.must
		if ok {
			correct++
		} else {
			t.Errorf("%s: got %s must=%v (%s), want %s must=%v",
				c.name, dec.Action, dec.MustReport, dec.Reason, c.want, c.must)
		}
	}
	// Ambiguous patrol anomaly is the only judgment class.
	dec := DecideReport(mk(StatusDone, func(t *Task) {
		t.ReadOnly, t.Initiator, t.ResultSummary = true, "routine", "警告：延遲升高"
	}), day)
	if !dec.NeedsJudgment {
		t.Error("patrol anomaly must flag NeedsJudgment for merged utility call")
	}
	t.Logf("report policy accuracy %d/%d", correct, len(cases))
}

// Progress events throttle to ≥60s or stage change; registry note
// always updates.
func TestProgressThrottle(t *testing.T) {
	reg := testRegistry(t)
	task, _, err := reg.CreateTask(mkTask("prog1"))
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := reg.ClaimTask(task.ID, 2, time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim %v %v", ok, err)
	}
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	env := &ExecEnv{Registry: reg, Task: claimed, Owner: claimed.LeaseOwner,
		NowFunc: func() time.Time { return now }}
	env.Progress("階段一: 開始")
	now = now.Add(10 * time.Second)
	env.Progress("階段一: 還在跑")
	env.Progress("階段一: 又一則")
	now = now.Add(10 * time.Second)
	env.Progress("階段二: 換階段")
	now = now.Add(61 * time.Second)
	env.Progress("階段二: 逾 60 秒")
	events, err := reg.InboxForTask(task.ID, EventProgress)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 3 {
		t.Fatalf("progress events=%d want 3 (first, stage change, >60s)", len(events))
	}
	cur, _ := reg.GetTask(task.ID)
	if cur.ProgressNote != "階段二: 逾 60 秒" {
		t.Errorf("registry note=%q", cur.ProgressNote)
	}
}

// Heartbeat idle tick: zero deliveries, zero model calls.
func TestHeartbeatIdleZeroCost(t *testing.T) {
	reg := testRegistry(t)
	deliveries := 0
	mgr := &Manager{Registry: reg, Deliver: func(*Task) bool { deliveries++; return true }}
	res, err := mgr.HeartbeatOnce(time.Now(), HeartbeatConfig{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Scan.Empty() || deliveries != 0 || res.ModelCalls != 0 {
		t.Fatalf("idle heartbeat not zero-cost: scan=%+v deliveries=%d calls=%d",
			res.Scan, deliveries, res.ModelCalls)
	}
}

// Heartbeat: overdue waiting parks+reports, stale capped/deduped,
// undelivered silent claimed without send, undelivered done past
// grace delivered once (crash backstop, no double delivery).
func TestHeartbeatActions(t *testing.T) {
	reg := testRegistry(t)
	now := time.Date(2027, 1, 1, 14, 0, 0, 0, time.UTC)
	past := now.Add(-time.Hour).Format(time.RFC3339)

	mkDone := func(idem string, mut func(*Task)) *Task {
		task := mkTask(idem)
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
		done, err := reg.Transition(stored.ID, StatusDone, TransitionOpts{
			LeaseOwner: claimed.LeaseOwner, ResultSummary: "結論"})
		if err != nil {
			t.Fatal(err)
		}
		// Backdate finish so grace has expired.
		if _, err := reg.db.Exec(`UPDATE agent_tasks SET finished_at=? WHERE id=?`,
			past, stored.ID); err != nil {
			t.Fatal(err)
		}
		return done
	}
	doneTask := mkDone("hb-done", nil)
	patrol := mkDone("hb-patrol", func(t *Task) {
		t.ReadOnly, t.Initiator = true, "routine"
	})
	if _, err := reg.db.Exec(`UPDATE agent_tasks SET result_summary='全部正常' WHERE id=?`,
		patrol.ID); err != nil {
		t.Fatal(err)
	}

	// Waiting overdue.
	waiting, _, _ := reg.CreateTask(mkTask("hb-wait"))
	wc, _, _ := reg.ClaimTask(waiting.ID, 10, time.Minute)
	if _, err := reg.Transition(waiting.ID, StatusWaitingInput, TransitionOpts{
		LeaseOwner: wc.LeaseOwner, WakeAt: past, ProgressNote: "問題?"}); err != nil {
		t.Fatal(err)
	}
	// Stale running x4 (cap 3).
	var staleIDs []string
	for i := 0; i < 4; i++ {
		st, _, _ := reg.CreateTask(mkTask(fmt.Sprintf("hb-stale-%d", i)))
		if _, ok, err := reg.ClaimTask(st.ID, 10, time.Hour); err != nil || !ok {
			t.Fatalf("stale claim %v %v", ok, err)
		}
		if _, err := reg.db.Exec(`UPDATE agent_tasks SET progress_at=?, started_at=?, lease_until=? WHERE id=?`,
			now.Add(-30*time.Minute).Format(time.RFC3339),
			now.Add(-30*time.Minute).Format(time.RFC3339),
			now.Add(time.Hour).Format(time.RFC3339), st.ID); err != nil {
			t.Fatal(err)
		}
		staleIDs = append(staleIDs, st.ID)
	}

	var delivered []string
	var staleNotified []string
	mgr := &Manager{Registry: reg,
		Deliver: func(task *Task) bool {
			delivered = append(delivered, task.ID)
			reg.MarkDelivered(task.ID)
			return true
		},
		OnStale: func(task *Task) { staleNotified = append(staleNotified, task.ID) },
	}
	res, err := mgr.HeartbeatOnce(now, HeartbeatConfig{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.ParkedOverdue) != 1 || res.ParkedOverdue[0].ID != waiting.ID {
		t.Errorf("parked=%v", res.ParkedOverdue)
	}
	cur, _ := reg.GetTask(waiting.ID)
	if cur.Status != StatusPaused {
		t.Errorf("waiting overdue status=%s want paused", cur.Status)
	}
	if len(res.Silenced) != 1 || res.Silenced[0].ID != patrol.ID {
		t.Errorf("silenced=%v want patrol only", res.Silenced)
	}
	joined := strings.Join(delivered, ",")
	if !strings.Contains(joined, doneTask.ID) || !strings.Contains(joined, waiting.ID) {
		t.Errorf("delivered=%v want done+parked", delivered)
	}
	if strings.Contains(joined, patrol.ID) {
		t.Errorf("patrol-ok must not be delivered: %v", delivered)
	}
	if len(staleNotified) != 3 || res.StaleSuppressed != 1 {
		t.Errorf("stale notified=%d suppressed=%d want 3/1 (daily cap)",
			len(staleNotified), res.StaleSuppressed)
	}
	if res.ModelCalls != 0 {
		t.Errorf("model calls=%d want 0", res.ModelCalls)
	}
	// Second tick: nothing redelivers (delivered_at dedupe), stale
	// notices deduped/capped.
	delivered = nil
	res2, err := mgr.HeartbeatOnce(now.Add(time.Minute), HeartbeatConfig{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(delivered) != 0 || len(res2.Delivered) != 0 || len(res2.StaleNotified) != 0 {
		t.Errorf("second tick redelivered: delivered=%v res=%+v", delivered, res2)
	}
	t.Logf("heartbeat: parked=1 silenced=1 delivered=2 stale=3 suppressed=1 model_calls=0; tick2 clean")
}

// Waiting task holds no goroutine; signal resumes it to completion.
func TestWaitingAwakeableNoGoroutine(t *testing.T) {
	reg := testRegistry(t)
	runs := 0
	mgr := &Manager{Registry: reg, PollInterval: 10 * time.Millisecond,
		Executor: func(ctx context.Context, task *Task, env *ExecEnv) (Outcome, error) {
			runs++
			if runs == 1 {
				return Outcome{Waiting: true, Question: "選 A 還是 B?"}, nil
			}
			steer := env.DrainSteer()
			return Outcome{Result: "答案收到: " + strings.Join(steer, ",")}, nil
		},
		Deliver: func(*Task) bool { return true },
	}
	task, _, _ := reg.CreateTask(mkTask("awake1"))
	mgr.Start()
	defer mgr.Stop()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ := reg.GetTask(task.ID)
		if cur.Status == StatusWaitingInput {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mgr.Wait()
	if got := mgr.RunningCount(); got != 0 {
		t.Fatalf("waiting task holds %d goroutines", got)
	}
	cur, _ := reg.GetTask(task.ID)
	if cur.Status != StatusWaitingInput || cur.LeaseOwner != "" {
		t.Fatalf("waiting state=%s lease=%q", cur.Status, cur.LeaseOwner)
	}
	if _, err := mgr.SignalTask(task.ID, EventSteer, "", map[string]any{"text": "A"}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ = reg.GetTask(task.ID)
		if cur.Status == StatusDone {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if cur.Status != StatusDone || !strings.Contains(cur.ResultSummary, "A") {
		t.Fatalf("after signal: status=%s result=%q", cur.Status, cur.ResultSummary)
	}
}
