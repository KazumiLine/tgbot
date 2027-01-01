package dispatch

import (
	"context"
	"strings"
	"testing"
	"time"
)

// Phase 3 proactive: watchlist due/cap accounting, stale
// steer-first, queued-stuck + deadline scans, digest due/render.

func TestWatchDueAndNormalize(t *testing.T) {
	now := time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)
	w := &WatchItem{Enabled: true, IntervalHours: 0}
	NormalizeWatchItem(w)
	if w.IntervalHours != DefaultWatchIntervalHours {
		t.Fatalf("default interval = %d", w.IntervalHours)
	}
	if !WatchDue(w, now) {
		t.Fatal("never-run item must be due")
	}
	w.LastRunAt = now.Add(-23 * time.Hour).Format(time.RFC3339)
	if WatchDue(w, now) {
		t.Fatal("23h < 24h interval must not be due")
	}
	w.LastRunAt = now.Add(-24 * time.Hour).Format(time.RFC3339)
	if !WatchDue(w, now) {
		t.Fatal("24h elapsed must be due")
	}
	w.Enabled = false
	if WatchDue(w, now) {
		t.Fatal("disabled item never due")
	}
	// Interval floor: 0<interval<1 impossible via int, but a
	// stored 0 must not patrol every tick.
	w2 := &WatchItem{Enabled: true, IntervalHours: 0,
		LastRunAt: now.Add(-30 * time.Minute).Format(time.RFC3339)}
	if WatchDue(w2, now) {
		t.Fatal("interval floor violated")
	}
}

func TestWatchlistCRUDAndDue(t *testing.T) {
	reg := testRegistry(t)
	now := time.Now()
	item, err := reg.AddWatchItem(&WatchItem{
		AccountID: "a1", ChatID: 100, Title: "服務健康",
		Prompt: "檢查服務是否正常", IntervalHours: 6, Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	items, err := reg.ListWatchItems("a1")
	if err != nil || len(items) != 1 {
		t.Fatalf("list %v %v", items, err)
	}
	due, _ := reg.DueWatchItems(now)
	if len(due) != 1 {
		t.Fatalf("due=%d want 1", len(due))
	}
	reg.MarkWatchRun(item.ID, "sub_x", now)
	due, _ = reg.DueWatchItems(now.Add(time.Hour))
	if len(due) != 0 {
		t.Fatalf("due after run=%d want 0", len(due))
	}
	if !reg.SetWatchEnabled(item.ID, false) {
		t.Fatal("toggle failed")
	}
	due, _ = reg.DueWatchItems(now.Add(48 * time.Hour))
	if len(due) != 0 {
		t.Fatal("disabled item due")
	}
	if !reg.DeleteWatchItem(item.ID) || reg.DeleteWatchItem(item.ID) {
		t.Fatal("delete semantics wrong")
	}
}

func TestDecideStaleAction(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	if got := DecideStaleAction(now, time.Time{}, 15*time.Minute); got != StaleSteer {
		t.Fatalf("never steered: %s", got)
	}
	if got := DecideStaleAction(now, now.Add(-5*time.Minute), 15*time.Minute); got != StaleNone {
		t.Fatalf("steered 5m ago: %s", got)
	}
	if got := DecideStaleAction(now, now.Add(-16*time.Minute), 15*time.Minute); got != StaleNotify {
		t.Fatalf("steered 16m ago: %s", got)
	}
}

// Stale steer-first end to end at the registry/manager level:
// first heartbeat steers (no operator notice), a heartbeat inside
// the window does nothing, after the window it notifies once.
func TestHeartbeatStaleSteerFirst(t *testing.T) {
	reg := testRegistry(t)
	task, _, _ := reg.CreateTask(mkTask("stale1"))
	claimed, ok, _ := reg.ClaimTask(task.ID, 2, time.Hour)
	if !ok {
		t.Fatal("claim")
	}
	_ = claimed
	// No progress since 30m ago (progress_at basis), lease valid.
	// The real claim->renew->stale sequence is covered by
	// TestStaleRealRenewalSequence; this fixture sets the progress
	// basis directly to exercise steer-first policy.
	now := time.Now()
	staleAt := now.Add(-30 * time.Minute).UTC().Format(time.RFC3339)
	if _, err := reg.db.Exec(`UPDATE agent_tasks SET progress_at=?, started_at=? WHERE id=?`,
		staleAt, staleAt, task.ID); err != nil {
		t.Fatal(err)
	}
	var steered, notified int
	mgr := &Manager{Registry: reg,
		OnStaleSteer: func(*Task) { steered++ },
		OnStale:      func(*Task) { notified++ },
	}
	cfg := HeartbeatConfig{StaleSteerFirst: true}
	res, err := mgr.HeartbeatOnce(now, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if steered != 1 || notified != 0 || len(res.StaleSteered) != 1 {
		t.Fatalf("first tick steered=%d notified=%d res=%+v", steered, notified, res)
	}
	// Inside the window: no repeat steer, no notice.
	res, _ = mgr.HeartbeatOnce(now.Add(5*time.Minute), cfg, nil)
	if steered != 1 || notified != 0 || len(res.StaleSteered) != 0 {
		t.Fatalf("window tick steered=%d notified=%d", steered, notified)
	}
	// After another stale window with no progress: notify once.
	res, _ = mgr.HeartbeatOnce(now.Add(20*time.Minute), cfg, nil)
	if notified != 1 || len(res.StaleNotified) != 1 {
		t.Fatalf("notify tick notified=%d res=%+v", notified, res)
	}
	res, _ = mgr.HeartbeatOnce(now.Add(40*time.Minute), cfg, nil)
	if notified != 1 {
		t.Fatalf("notice repeated: %d", notified)
	}
	if res.ModelCalls != 0 {
		t.Fatal("heartbeat must never call a model")
	}
}

func TestHeartbeatQueuedStuckAndDeadline(t *testing.T) {
	reg := testRegistry(t)
	now := time.Now()
	// Queued 1h, claimable.
	stuck, _, _ := reg.CreateTask(mkTask("stuck1"))
	old := now.Add(-time.Hour).UTC().Format(time.RFC3339)
	_, _ = reg.db.Exec(`UPDATE agent_tasks SET created_at=? WHERE id=?`, old, stuck.ID)
	// Running with deadline in 10m.
	dl, _, _ := reg.CreateTask(mkTask("dl1"))
	if _, ok, _ := reg.ClaimTask(dl.ID, 10, time.Hour); !ok {
		t.Fatal("claim dl")
	}
	_, _ = reg.db.Exec(`UPDATE agent_tasks SET deadline_at=? WHERE id=?`,
		now.Add(10*time.Minute).UTC().Format(time.RFC3339), dl.ID)

	var stuckNotices, deadlineActs int
	var deadlineOverdue bool
	mgr := &Manager{Registry: reg,
		OnQueuedStuck: func(*Task) { stuckNotices++ },
		OnDeadlineSoon: func(_ *Task, overdue bool) {
			deadlineActs++
			deadlineOverdue = overdue
		},
		Executor: func(ctx context.Context, task *Task, env *ExecEnv) (Outcome, error) {
			return Outcome{Result: "ok"}, nil
		},
	}
	res, err := mgr.HeartbeatOnce(now, HeartbeatConfig{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if stuckNotices != 1 || len(res.QueuedStuckNotified) != 1 {
		t.Fatalf("stuck notices=%d res=%+v", stuckNotices, res)
	}
	if deadlineActs != 1 || deadlineOverdue {
		t.Fatalf("deadline acts=%d overdue=%v", deadlineActs, deadlineOverdue)
	}
	// Second tick: dedupe holds both.
	_, _ = mgr.HeartbeatOnce(now.Add(time.Minute), HeartbeatConfig{}, nil)
	if stuckNotices != 1 || deadlineActs != 1 {
		t.Fatalf("dedupe failed stuck=%d deadline=%d", stuckNotices, deadlineActs)
	}
}

func TestDigestDueAndBuild(t *testing.T) {
	loc, _ := time.LoadLocation("Asia/Taipei")
	morning := time.Date(2027, 1, 2, 8, 30, 0, 0, loc)
	if !DigestDue(morning, loc, 8, "2027-01-01") {
		t.Fatal("morning digest due")
	}
	if DigestDue(morning, loc, 8, "2027-01-02") {
		t.Fatal("already sent today")
	}
	early := time.Date(2027, 1, 2, 7, 30, 0, 0, loc)
	if DigestDue(early, loc, 8, "") {
		t.Fatal("before digest hour")
	}
	if got := BuildDigest(&DigestInput{Date: "2027-01-02"}); got != "" {
		t.Fatalf("empty digest must render empty, got %q", got)
	}
	text := BuildDigest(&DigestInput{
		Date: "2027-01-02",
		Waiting: []*Task{{ID: "sub_1", Title: "等核准", ProgressNote: "要付嗎",
			CreatedAt: "2027-01-02T00:00:00Z"}},
		Completed: []*Task{{ID: "sub_2", Title: "研究", ResultSummary: "結論 A",
			CreatedAt: "2027-01-02T01:00:00Z"}},
		PendingProposals: 2,
	})
	for _, want := range []string{"晨間彙報", "需要你處理", "等核准", "已完成", "結論 A", "待審記憶提案：2"} {
		if !strings.Contains(text, want) {
			t.Fatalf("digest missing %q:\n%s", want, text)
		}
	}
}

func TestProactiveActionAccounting(t *testing.T) {
	reg := testRegistry(t)
	key := "proactive-patrol:a1:2027-01-01:watch_1"
	if !reg.RecordProactiveAction("a1", 100, "", key, "patrol") {
		t.Fatal("first record")
	}
	if reg.RecordProactiveAction("a1", 100, "", key, "patrol") {
		t.Fatal("duplicate must dedupe")
	}
	if n := reg.ProactiveActionsToday("a1", "2027-01-01", "proactive-patrol"); n != 1 {
		t.Fatalf("count=%d", n)
	}
	if reg.LastProactiveActionAt(key).IsZero() {
		t.Fatal("last action time missing")
	}
}
