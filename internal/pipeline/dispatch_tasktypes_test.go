package pipeline

// Phase-1 dispatch task-type tests (design §11): long task vs
// foreground, interrupt/redispatch, context-pack override/retention,
// budget guardrails. Crash recovery is covered in internal/dispatch
// (TestKill9Recovery).

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/dispatch"
)

func verifyTC() core.ToolContext {
	return core.ToolContext{AccountID: "a1", ChatID: 100, ChatType: "private",
		SenderID: 100, SenderName: "Boss", Initiator: "operator", FullAccess: true}
}

func parseTaskID(t *testing.T, out string) string {
	t.Helper()
	var parsed struct {
		TaskID string `json:"task_id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil || parsed.TaskID == "" {
		t.Fatalf("dispatch ack: %q err=%v", out, err)
	}
	return parsed.TaskID
}

func waitStatus(t *testing.T, svc *Service, id string, want dispatch.Status, timeout time.Duration) *dispatch.Task {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		task, err := svc.dispatchRegistry().GetTask(id)
		if err == nil && task.Status == want {
			return task
		}
		time.Sleep(20 * time.Millisecond)
	}
	task, _ := svc.dispatchRegistry().GetTask(id)
	t.Fatalf("task %s status=%v want %v", id, task.Status, want)
	return task
}

// §11.1 long task must not block foreground: dispatch ack fast, short
// foreground question answered correctly while background still running.
func TestVerifyLongTaskForeground(t *testing.T) {
	release := make(chan struct{})
	var subStarted atomic.Int32
	fr := &steeringFakeRunner{}
	fr.onRun = func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		text := historyText(history)
		if strings.Contains(text, "任務簡報") {
			subStarted.Add(1)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return &agent.Result{Text: "長任務結論"}, nil
		}
		if strings.Contains(text, "2+2") {
			return &agent.Result{Text: "4"}, nil
		}
		return &agent.Result{Text: "relayed"}, nil
	}
	svc, _ := setupDispatchSvc(t, fr)
	start := time.Now()
	out, err := svc.dispatchTaskTool(context.Background(), verifyTC(), dispatch.Brief{
		Goal: "長分析", DoneCriteria: "給結論", OutputFormat: "結論摘要",
	}, "subagent", 0)
	ack := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	id := parseTaskID(t, out)
	// Wait until background actually running.
	deadline := time.Now().Add(5 * time.Second)
	for subStarted.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if subStarted.Load() == 0 {
		t.Fatal("background task never started")
	}
	start = time.Now()
	_, err = svc.ProcessMessageSync(context.Background(), core.IncomingMessage{
		AccountID: "a1", ChatID: 100, ChatType: "private", SenderID: 100,
		SenderName: "Boss", IsOperator: true, Text: "2+2 等於多少？", At: time.Now(),
	})
	fg := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	// Foreground reply recorded; background still running at that point.
	var replies int
	_ = svc.Store.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE role='assistant' AND content LIKE '%4%'`).Scan(&replies)
	task, _ := svc.dispatchRegistry().GetTask(id)
	t.Logf("ack=%v foreground=%v replies_with_4=%d bg_status=%s", ack, fg, replies, task.Status)
	if ack > time.Second {
		t.Errorf("dispatch ack too slow: %v", ack)
	}
	if fg > 2*time.Second {
		t.Errorf("foreground blocked by long task: %v", fg)
	}
	if replies == 0 {
		t.Error("foreground short answer not recorded")
	}
	if task.Status != dispatch.StatusRunning {
		t.Errorf("background should still be running, got %s", task.Status)
	}
	close(release)
	waitStatus(t, svc, id, dispatch.StatusDone, 10*time.Second)
	svc.WaitSubagents()
}

// §11.2 steer/cancel/redispatch: duplicate dispatch (same trigger) runs
// once; cancel running task -> cancelled + final checkpoint, no done
// delivery; steer on waiting task resumes with steer text (manager-level
// covered in dispatch pkg; here pipeline cancel + idempotent redispatch).
func TestVerifyInterruptAndRedispatch(t *testing.T) {
	var subRuns atomic.Int32
	release := make(chan struct{})
	fr := &steeringFakeRunner{}
	fr.onRun = func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		if strings.Contains(historyText(history), "任務簡報") {
			subRuns.Add(1)
			select {
			case <-release:
				return &agent.Result{Text: "done"}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &agent.Result{Text: "relayed"}, nil
	}
	svc, _ := setupDispatchSvc(t, fr)
	tc := verifyTC()
	tc.TriggerMsgID = 4242
	tc.RunID = "run-1"
	brief := dispatch.Brief{Goal: "可取消任務", DoneCriteria: "d", OutputFormat: "摘要"}
	out1, err := svc.dispatchTaskTool(context.Background(), tc, brief, "subagent", 0)
	if err != nil {
		t.Fatal(err)
	}
	id1 := parseTaskID(t, out1)
	// Duplicate dispatch = retry in a new run, same trigger message
	// (audit M11: same-run parallel dispatches are distinct tasks).
	retryTC := tc
	retryTC.RunID = "run-2"
	out2, err := svc.dispatchTaskTool(context.Background(), retryTC, brief, "subagent", 0)
	if err != nil {
		t.Fatal(err)
	}
	id2 := parseTaskID(t, out2)
	if id1 != id2 {
		t.Fatalf("duplicate dispatch must be idempotent: %s vs %s", id1, id2)
	}
	deadline := time.Now().Add(5 * time.Second)
	for subRuns.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := svc.taskCancelTool(context.Background(), tc, id1, "stop"); err != nil {
		t.Fatal(err)
	}
	task := waitStatus(t, svc, id1, dispatch.StatusCancelled, 10*time.Second)
	svc.WaitSubagents()
	if _, err := svc.dispatchRegistry().GetStep(id1, "cancel:final"); err != nil {
		t.Errorf("cancel final checkpoint missing: %v", err)
	}
	t.Logf("dup_dispatch_same_id=true sub_runs=%d status=%s delivered_at=%q", subRuns.Load(), task.Status, task.DeliveredAt)
	if subRuns.Load() != 1 {
		t.Errorf("side-effect run count=%d want 1", subRuns.Load())
	}
	// Redispatch in a new turn (new trigger) creates a fresh task that
	// can complete; the cancelled one stays cancelled.
	close(release)
	tc.TriggerMsgID = 4243
	tc.RunID = "run-3"
	out3, err := svc.dispatchTaskTool(context.Background(), tc, brief, "subagent", 0)
	if err != nil {
		t.Fatal(err)
	}
	id3 := parseTaskID(t, out3)
	if id3 == id1 {
		t.Fatal("redispatch after cancel must create a new task")
	}
	waitStatus(t, svc, id3, dispatch.StatusDone, 10*time.Second)
	svc.WaitSubagents()
	old, _ := svc.dispatchRegistry().GetTask(id1)
	t.Logf("redispatch_new_id=true old_status=%s total_sub_runs=%d", old.Status, subRuns.Load())
	if old.Status != dispatch.StatusCancelled {
		t.Errorf("cancelled task changed state: %s", old.Status)
	}
}

// §11.5 context pack: superseded old value absent, new value present,
// unrelated retention rule present.
func TestVerifyContextPackOverrideRetention(t *testing.T) {
	var mu sync.Mutex
	var pack string
	fr := &steeringFakeRunner{}
	fr.onRun = func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		text := historyText(history)
		if strings.Contains(text, "任務簡報") {
			mu.Lock()
			pack = text
			mu.Unlock()
			return &agent.Result{Text: "ok"}, nil
		}
		return &agent.Result{Text: "relayed"}, nil
	}
	svc, _ := setupDispatchSvc(t, fr)
	old, err := svc.Memory.AddApproved("a1", "global", 0, "報價幣別一律用 USD", "operator:100")
	if err != nil {
		t.Fatal(err)
	}
	neu, err := svc.Memory.AddApproved("a1", "global", 0, "報價幣別一律用 TWD", "operator:100")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Memory.SupersedeMemory(old.ID, neu.ID, "operator:100"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Memory.AddApproved("a1", "global", 0, "回覆一律用繁體中文", "operator:100"); err != nil {
		t.Fatal(err)
	}
	// History still contains the old statement verbatim.
	_ = svc.Memory.Record("a1", 100, "private", 100, "Boss", "user", "記住：報價幣別一律用 USD", 0)
	out, err := svc.dispatchTaskTool(context.Background(), verifyTC(), dispatch.Brief{
		Goal: "寫報價", DoneCriteria: "給報價", OutputFormat: "報價表",
	}, "subagent", 0)
	if err != nil {
		t.Fatal(err)
	}
	id := parseTaskID(t, out)
	waitStatus(t, svc, id, dispatch.StatusDone, 10*time.Second)
	svc.WaitSubagents()
	mu.Lock()
	defer mu.Unlock()
	t.Logf("pack_has_TWD=%v pack_has_USD=%v pack_has_retention=%v pack_runes=%d",
		strings.Contains(pack, "TWD"), strings.Contains(pack, "USD"),
		strings.Contains(pack, "繁體中文"), len([]rune(pack)))
	if !strings.Contains(pack, "報價幣別一律用 TWD") {
		t.Error("pack missing new (override) value")
	}
	if strings.Contains(pack, "USD") {
		t.Error("pack leaked superseded old value USD")
	}
	if !strings.Contains(pack, "回覆一律用繁體中文") {
		t.Error("pack missing retention rule")
	}
}

// §11.6 budget: per-task over-budget -> paused with token_used recorded;
// foreground reserve: background may not reserve the last 20% of the
// daily budget.
func TestVerifyBudgetPausedAndForegroundReserve(t *testing.T) {
	fr := &steeringFakeRunner{}
	fr.onRun = func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		if strings.Contains(historyText(history), "任務簡報") {
			if hooks := agent.RunHooksFromContext(ctx); hooks != nil && hooks.OnModelEnd != nil {
				hooks.OnModelEnd(ctx, 1, 1, "partial", nil, 80, 50)
			}
			return &agent.Result{Text: "partial"}, nil
		}
		return &agent.Result{Text: "relayed"}, nil
	}
	svc, st := setupDispatchSvc(t, fr)
	out, err := svc.dispatchTaskTool(context.Background(), verifyTC(), dispatch.Brief{
		Goal: "燒預算", DoneCriteria: "d", OutputFormat: "摘要", TokenBudget: 100,
	}, "subagent", 0)
	if err != nil {
		t.Fatal(err)
	}
	id := parseTaskID(t, out)
	task := waitStatus(t, svc, id, dispatch.StatusPaused, 10*time.Second)
	svc.WaitSubagents()
	t.Logf("over_budget_status=%s token_used=%d token_budget=%d error_class=%s",
		task.Status, task.TokenUsed, task.TokenBudget, task.ErrorClass)
	if task.TokenUsed != 130 {
		t.Errorf("token_used=%d want 130", task.TokenUsed)
	}

	// Foreground reserve: daily budget 100k, nothing used yet.
	// Background reservation cap should be 80k (20% kept for foreground).
	if _, err := st.DB().Exec(`UPDATE accounts SET daily_token_budget=100000 WHERE id='a1'`); err != nil {
		t.Fatal(err)
	}
	rem := svc.dailyBudgetRemaining("a1")
	t.Logf("daily=100000 used=0 background_reservable=%d", rem)
	if rem != 80000 {
		t.Errorf("foreground reserve: background reservable=%d want 80000 (20%% kept)", rem)
	}
	// A 90k background task must be refused; a 70k one accepted.
	if _, err := svc.dispatchTaskTool(context.Background(), verifyTC(), dispatch.Brief{
		Goal: "大任務", DoneCriteria: "d", OutputFormat: "摘要", TokenBudget: 90000,
	}, "subagent", 0); err == nil {
		t.Error("90k background task must be refused by foreground reserve")
	} else {
		t.Logf("90k refused: %v", err)
	}
	// Active reservations count: a queued 30k task leaves 50k reservable.
	if _, _, err := svc.dispatchRegistry().CreateTask(&dispatch.Task{
		AccountID: "a1", ChatID: 100, ChatType: "private", SenderID: 100,
		Initiator: "operator", Kind: dispatch.KindSubagent, Title: "seeded",
		Brief:       dispatch.Brief{Goal: "g", DoneCriteria: "d", TokenBudget: 30000},
		TokenBudget: 30000, MaxAttempts: 2, DeliveryMode: "wake",
	}); err != nil {
		t.Fatal(err)
	}
	if rem := svc.dailyBudgetRemaining("a1"); rem != 50000 {
		t.Errorf("active reservation: reservable=%d want 50000", rem)
	} else {
		t.Logf("active_reservation_30k reservable=50000")
	}
}

// §11.2 steer a running task: steer text reaches the executor's
// steering drain in the same run (no restart, no duplicate run).
func TestVerifySteerRunningTask(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var subRuns atomic.Int32
	fr := &steeringFakeRunner{}
	fr.onRun = func(ctx context.Context, call int, history []*agent.Message) (*agent.Result, error) {
		if strings.Contains(historyText(history), "任務簡報") {
			subRuns.Add(1)
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			var steer []string
			if hooks := agent.RunHooksFromContext(ctx); hooks != nil && hooks.DrainSteering != nil {
				for _, m := range hooks.DrainSteering() {
					steer = append(steer, m.Text)
				}
			}
			return &agent.Result{Text: "已依 steer 調整: " + strings.Join(steer, ",")}, nil
		}
		return &agent.Result{Text: "relayed"}, nil
	}
	svc, _ := setupDispatchSvc(t, fr)
	out, err := svc.dispatchTaskTool(context.Background(), verifyTC(), dispatch.Brief{
		Goal: "查方案", DoneCriteria: "d", OutputFormat: "方案比較",
	}, "subagent", 0)
	if err != nil {
		t.Fatal(err)
	}
	id := parseTaskID(t, out)
	<-started
	if _, err := svc.taskSteerTool(context.Background(), verifyTC(), id, "改查 B 方案"); err != nil {
		t.Fatal(err)
	}
	close(release)
	task := waitStatus(t, svc, id, dispatch.StatusDone, 10*time.Second)
	svc.WaitSubagents()
	t.Logf("steer_result=%q sub_runs=%d attempts=%d", task.ResultSummary, subRuns.Load(), task.Attempts)
	if !strings.Contains(task.ResultSummary, "改查 B 方案") {
		t.Errorf("steer text did not reach running task: %q", task.ResultSummary)
	}
	if subRuns.Load() != 1 || task.Attempts != 1 {
		t.Errorf("steer must not restart task: runs=%d attempts=%d", subRuns.Load(), task.Attempts)
	}
}
