package dispatch

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func testRegistry(t *testing.T) *Registry {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	reg, err := NewRegistry(db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return reg
}

func mkTask(idem string) *Task {
	return &Task{
		AccountID: "a1", ChatID: 100, ChatType: "private", SenderID: 7,
		Initiator: "operator", Kind: KindSubagent, Title: "test",
		Brief:          Brief{Goal: "do it", DoneCriteria: "done", OutputFormat: "summary", TokenBudget: 60000},
		TokenBudget:    60000,
		MaxAttempts:    3,
		DeliveryMode:   "wake",
		IdempotencyKey: idem,
	}
}

func TestStateMachineAndIdempotentCreate(t *testing.T) {
	reg := testRegistry(t)
	task, created, err := reg.CreateTask(mkTask("k1"))
	if err != nil || !created {
		t.Fatalf("create: %v created=%v", err, created)
	}
	if !strings.HasPrefix(task.ID, "sub_") || task.Status != StatusQueued {
		t.Fatalf("unexpected task %+v", task)
	}
	dup, created, err := reg.CreateTask(mkTask("k1"))
	if err != nil || created || dup.ID != task.ID {
		t.Fatalf("idempotent create failed: %v created=%v dup=%s", err, created, dup.ID)
	}
	// queued -> done is illegal.
	if _, err := reg.Transition(task.ID, StatusDone, TransitionOpts{}); err == nil {
		t.Fatal("queued->done must be rejected")
	}
	// queued -> running -> waiting -> queued via signal.
	if _, claimed, err := reg.ClaimTask(task.ID, 2, time.Minute); err != nil || !claimed {
		t.Fatalf("claim: claimed=%v err=%v", claimed, err)
	}
	if _, err := reg.Transition(task.ID, StatusWaitingInput, TransitionOpts{ProgressNote: "q?"}); err != nil {
		t.Fatal(err)
	}
	updated, err := reg.Signal(task.ID, EventSteer, "", map[string]any{"text": "answer"})
	if err != nil || updated.Status != StatusQueued {
		t.Fatalf("signal wake: %v status=%v", err, updated.Status)
	}
	// cancel queued.
	cancelled, err := reg.RequestCancel(task.ID, "no")
	if err != nil || cancelled.Status != StatusCancelled {
		t.Fatalf("cancel queued: %v %v", err, cancelled.Status)
	}
	// terminal is final.
	if _, err := reg.Transition(task.ID, StatusQueued, TransitionOpts{}); err == nil {
		t.Fatal("cancelled->queued must be rejected")
	}
}

func TestEnvelopeVersioning(t *testing.T) {
	for _, kind := range []EventKind{EventDispatch, EventProgress, EventQuestion, EventHandoff,
		EventFailure, EventSteer, EventCancel, EventApprovalRequest} {
		raw, err := MarshalEnvelope(kind, "sub_x", map[string]any{"a": 1})
		if err != nil {
			t.Fatal(err)
		}
		env, err := ParseEnvelope(raw)
		if err != nil || env.Version != PayloadVersion || env.Kind != kind {
			t.Fatalf("envelope %s: %v %+v", kind, err, env)
		}
	}
	// v1 payloads already stored in old DBs remain readable.
	if env, err := ParseEnvelope(`{"v":1,"kind":"handoff","task_id":"sub_x","data":{"a":1}}`); err != nil || env.Version != 1 {
		t.Fatalf("v1 envelope must stay readable: %v %+v", err, env)
	}
	if _, err := ParseEnvelope(`{"v":99,"kind":"handoff"}`); err == nil {
		t.Fatal("unknown version must be rejected")
	}
	if _, err := ParseEnvelope(`{"v":1,"kind":"bogus"}`); err == nil {
		t.Fatal("unknown kind must be rejected")
	}
}

func TestClaimCapLeaseFencingAndExpiry(t *testing.T) {
	reg := testRegistry(t)
	var ids []string
	for i := 0; i < 3; i++ {
		task, _, err := reg.CreateTask(mkTask(fmt.Sprintf("cap-%d", i)))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, task.ID)
	}
	claimed := 0
	var first *Task
	for _, id := range ids {
		task, ok, err := reg.ClaimTask(id, 2, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			claimed++
			if first == nil {
				first = task
			}
		}
	}
	if claimed != 2 {
		t.Fatalf("global cap 2: claimed=%d", claimed)
	}
	// Fencing: wrong owner cannot checkpoint or transition.
	if _, _, err := reg.CheckpointStep(first.ID, "wrong-owner", Step{StepName: "llm:1", OutputSummary: "x"}); err == nil {
		t.Fatal("fencing must reject wrong lease owner")
	}
	if _, err := reg.Transition(first.ID, StatusDone, TransitionOpts{LeaseOwner: "wrong-owner"}); err == nil {
		t.Fatal("fencing must reject wrong-owner transition")
	}
	// Checkpoint idempotency: second write returns original.
	if _, existed, err := reg.CheckpointStep(first.ID, first.LeaseOwner, Step{StepName: "llm:1", OutputSummary: "first"}); err != nil || existed {
		t.Fatalf("checkpoint: %v existed=%v", err, existed)
	}
	step, existed, err := reg.CheckpointStep(first.ID, first.LeaseOwner, Step{StepName: "llm:1", OutputSummary: "second"})
	if err != nil || !existed || step.OutputSummary != "first" {
		t.Fatalf("checkpoint must be idempotent: %+v existed=%v err=%v", step, existed, err)
	}
	// Lease expiry: force expiry, reclaim with a new owner/attempt.
	if _, err := reg.db.Exec(`UPDATE agent_tasks SET lease_until=? WHERE id=?`,
		time.Now().UTC().Add(-time.Minute).Format(time.RFC3339), first.ID); err != nil {
		t.Fatal(err)
	}
	reclaimed, ok, err := reg.ClaimTask(first.ID, 2, time.Minute)
	if err != nil || !ok {
		t.Fatalf("expired lease reclaim: ok=%v err=%v", ok, err)
	}
	if reclaimed.LeaseOwner == first.LeaseOwner || reclaimed.Attempts != first.Attempts+1 {
		t.Fatalf("reclaim must rotate owner and bump attempt: %+v vs %+v", reclaimed, first)
	}
	// Old owner is now fenced out.
	if _, _, err := reg.CheckpointStep(first.ID, first.LeaseOwner, Step{StepName: "llm:2", OutputSummary: "stale"}); err == nil {
		t.Fatal("stale owner must be fenced after reclaim")
	}
}

func TestInboxOutboxDedupeAndDeliveryOnce(t *testing.T) {
	reg := testRegistry(t)
	task, _, _ := reg.CreateTask(mkTask("dedupe"))
	ev := InboxEvent{AccountID: "a1", ChatID: 100, TaskID: task.ID, Kind: EventHandoff, DedupeKey: "handoff:" + task.ID, PayloadJSON: "{}"}
	if inserted, _ := reg.AddInbox(ev); !inserted {
		t.Fatal("first inbox insert must land")
	}
	if inserted, _ := reg.AddInbox(ev); inserted {
		t.Fatal("duplicate dedupe_key must be a no-op")
	}
	out := OutboxEvent{AccountID: "a1", ChatID: 100, TaskID: task.ID, DedupeKey: "deliver:" + task.ID, PayloadJSON: "{}"}
	if inserted, _ := reg.AddOutbox(out); !inserted {
		t.Fatal("first outbox insert must land")
	}
	if inserted, _ := reg.AddOutbox(out); inserted {
		t.Fatal("duplicate outbox dedupe_key must be a no-op")
	}
	if !reg.MarkDelivered(task.ID) || reg.MarkDelivered(task.ID) {
		t.Fatal("MarkDelivered must succeed exactly once")
	}
}

func TestRecoveryParksPoisonAndReplays(t *testing.T) {
	reg := testRegistry(t)
	poison, _, _ := reg.CreateTask(mkTask("poison"))
	if _, err := reg.db.Exec(`UPDATE agent_tasks SET status='running', attempts=3, max_attempts=3, lease_until=? WHERE id=?`,
		time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), poison.ID); err != nil {
		t.Fatal(err)
	}
	queued, _, _ := reg.CreateTask(mkTask("queued-1"))
	rec, err := reg.Recover()
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Paused) != 1 || rec.Paused[0].ID != poison.ID {
		t.Fatalf("poison task must park paused: %+v", rec.Paused)
	}
	foundQueued := false
	for _, tsk := range rec.Queued {
		if tsk.ID == queued.ID {
			foundQueued = true
		}
	}
	if !foundQueued {
		t.Fatal("queued task must surface in recovery")
	}
	if len(rec.PendingInbox) == 0 {
		t.Fatal("pending inbox must replay")
	}
}

func TestManagerWaitingSteerResumeAndCancelCheckpoint(t *testing.T) {
	reg := testRegistry(t)
	var mu sync.Mutex
	var delivered []Status
	mgr := &Manager{Registry: reg, Cap: 2, Deliver: func(task *Task) bool {
		mu.Lock()
		delivered = append(delivered, task.Status)
		mu.Unlock()
		return true
	}}
	task, _, _ := reg.CreateTask(mkTask("wait-1"))
	// Executor parks waiting on first attempt, completes after steer.
	mgr.Executor = func(ctx context.Context, tsk *Task, env *ExecEnv) (Outcome, error) {
		if tsk.Attempts == 1 {
			if _, err := reg.Transition(tsk.ID, StatusWaitingInput, TransitionOpts{ProgressNote: "which one?"}); err != nil {
				return Outcome{}, err
			}
			return Outcome{Waiting: true}, nil
		}
		steer := env.DrainSteer()
		return Outcome{Result: "answer was: " + strings.Join(steer, ",")}, nil
	}
	if st, err := mgr.ClaimAndStart(task.ID); err != nil || st != StatusRunning {
		t.Fatalf("claim: %v %v", st, err)
	}
	mgr.Wait()
	cur, _ := reg.GetTask(task.ID)
	if cur.Status != StatusWaitingInput {
		t.Fatalf("waiting task must hold no goroutine and stay waiting_input, got %s", cur.Status)
	}
	if _, err := mgr.SignalTask(task.ID, EventSteer, "", map[string]any{"text": "the blue one"}); err != nil {
		t.Fatal(err)
	}
	mgr.Start()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ = reg.GetTask(task.ID)
		if cur.Status == StatusDone {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mgr.Stop()
	if cur.Status != StatusDone || !strings.Contains(cur.ResultSummary, "blue one") {
		t.Fatalf("steer resume failed: %s %q", cur.Status, cur.ResultSummary)
	}

	// Cancel a running task: checkpoint written before finalizing.
	task2, _, _ := reg.CreateTask(mkTask("cancel-1"))
	started := make(chan struct{})
	mgr2 := &Manager{Registry: reg, Cap: 2, Deliver: func(task *Task) bool { return true },
		Executor: func(ctx context.Context, tsk *Task, env *ExecEnv) (Outcome, error) {
			close(started)
			<-ctx.Done()
			return Outcome{}, ctx.Err()
		}}
	if _, err := mgr2.ClaimAndStart(task2.ID); err != nil {
		t.Fatal(err)
	}
	<-started
	if _, err := mgr2.CancelTask(task2.ID, "stop"); err != nil {
		t.Fatal(err)
	}
	mgr2.Wait()
	cur2, _ := reg.GetTask(task2.ID)
	if cur2.Status != StatusCancelled {
		t.Fatalf("cancelled task status=%s", cur2.Status)
	}
	if _, err := reg.GetStep(task2.ID, "cancel:final"); err != nil {
		t.Fatalf("cancel must write final checkpoint: %v", err)
	}
}

func TestGuard(t *testing.T) {
	known := map[string]bool{"bash": true, "memory_search": true, "dispatch_task": true}
	readOnly := map[string]bool{"memory_search": true}
	full := map[string]bool{"bash": true}
	base := GuardInput{
		Brief: Brief{Goal: "g", DoneCriteria: "d", OutputFormat: "summary"}, ParentFullAccess: true,
		KnownTools: known, ReadOnlyTools: readOnly, FullAccessTools: full,
	}
	if _, err := GuardDispatch(base); err != nil {
		t.Fatalf("valid brief refused: %v", err)
	}
	bad := base
	bad.Brief = Brief{DoneCriteria: "d"}
	if _, err := GuardDispatch(bad); err == nil {
		t.Fatal("missing goal must be refused")
	}
	// Completeness is AND: either missing field alone refuses.
	bad = base
	bad.Brief = Brief{Goal: "g", OutputFormat: "summary"}
	if _, err := GuardDispatch(bad); err == nil {
		t.Fatal("missing done_criteria must be refused (AND completeness)")
	}
	bad = base
	bad.Brief = Brief{Goal: "g", DoneCriteria: "d"}
	if _, err := GuardDispatch(bad); err == nil {
		t.Fatal("missing output_format must be refused (AND completeness)")
	}
	bad = base
	bad.ParentDepth = 2
	if _, err := GuardDispatch(bad); err == nil {
		t.Fatal("depth >2 must be refused")
	}
	bad = base
	bad.Brief.ToolAllowlist = []string{"bash"}
	bad.ParentFullAccess = false
	if _, err := GuardDispatch(bad); err == nil {
		t.Fatal("full-access tool without parent full access must be refused")
	}
	bad = base
	bad.Brief.ReadOnly = true
	bad.Brief.ToolAllowlist = []string{"bash"}
	if _, err := GuardDispatch(bad); err == nil {
		t.Fatal("read-only task with write tool must be refused")
	}
	bad = base
	bad.Brief.ToolAllowlist = []string{"nope"}
	if _, err := GuardDispatch(bad); err == nil {
		t.Fatal("unknown tool must be refused")
	}
	bad = base
	bad.Brief.TokenBudget = 999999
	if _, err := GuardDispatch(bad); err == nil {
		t.Fatal("over-max budget must be refused")
	}
	bad = base
	bad.DailyRemaining = 1000
	if _, err := GuardDispatch(bad); err == nil {
		t.Fatal("budget beyond daily remaining must be refused")
	}
	// Default allowlist is read-only escape hatches only.
	out, err := GuardDispatch(base)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range out.Brief.ToolAllowlist {
		if tool == "bash" || tool == "browser" || tool == "wallet" {
			t.Fatalf("default allowlist leaked %s", tool)
		}
	}
}

func TestPreRoute(t *testing.T) {
	cases := []struct {
		text string
		mode RouteMode
	}{
		{"你好", RouteDirect},
		{"幫我查一下天氣", RouteDirect},
		{"背景做一份競品分析，做完告訴我", RouteDispatch},
		{"派工查三個方案", RouteDispatch},
		{"任務狀態", RouteStatus},
		{"sub_0123456789abcdef 現在狀態如何", RouteStatus},
		{"取消任務 sub_0123456789abcdef", RouteCancel},
		{"補充給 sub_0123456789abcdef：改查 B 方案", RouteSteer},
		{"謝謝", RouteDirect},
	}
	for _, c := range cases {
		if got := PreRoute(c.text).Mode; got != c.mode {
			t.Errorf("PreRoute(%q)=%s want %s", c.text, got, c.mode)
		}
	}
}

func TestContextPackTrimming(t *testing.T) {
	big := strings.Repeat("歷", 4000)
	pack := AssembleContextPack(PackInput{
		TaskID: "sub_test",
		Brief:  Brief{Goal: "目標不可裁", DoneCriteria: "完成標準", TokenBudget: 60000},
		Rules: []RuleInput{
			{ID: "hard1", Content: "硬規則不可裁", Level: "hard", Scope: "global"},
			{ID: "fmt1", Content: "格式規則", Level: "guide", Scope: "global", Format: true},
			{ID: "guide1", Content: strings.Repeat("引", 4000), Level: "guide", Scope: "global"},
		},
		Memories: []MemoryInput{
			{ID: "pin1", Content: "釘選記憶", Pinned: true, Source: "pinned"},
			{ID: "low1", Content: strings.Repeat("低", 4000), Score: 0.1, Source: "retrieval"},
		},
		History: []HistoryInput{
			{ID: 1, Sender: "user", Content: big},
			{ID: 2, Sender: "user", Content: "選中訊息", Selected: true},
			{ID: 3, Sender: "user", Content: big},
		},
		ToolAllowlist: []string{"memory_search", "history_search"},
		TokenBudget:   60000,
		InjectFormat:  false,
	})
	if pack.EstTokens > 6000 {
		t.Fatalf("pack over budget: %d tokens", pack.EstTokens)
	}
	for _, must := range []string{"目標不可裁", "硬規則不可裁", "選中訊息", "回報契約", "memory_search"} {
		if !strings.Contains(pack.Text, must) {
			t.Errorf("pack missing %q", must)
		}
	}
	if strings.Contains(pack.Text, "格式規則") {
		t.Error("format rules must be omitted when G5 says no format injection")
	}
	if len(pack.Trimmed) == 0 {
		t.Error("trimming must leave a trace")
	}
	// History trims before memories before guide rules.
	if !strings.Contains(pack.Trimmed[0], "歷史窗") {
		t.Errorf("first trim must be history, got %v", pack.Trimmed)
	}
	// Format injection on: format rule appears.
	pack2 := AssembleContextPack(PackInput{
		TaskID:       "sub_test2",
		Brief:        Brief{Goal: "寫報告", OutputFormat: "markdown"},
		Rules:        []RuleInput{{ID: "fmt1", Content: "格式規則", Level: "guide", Format: true}},
		InjectFormat: true,
	})
	if !strings.Contains(pack2.Text, "格式規則") {
		t.Error("format rule must be included when G5 injects format")
	}
}

// TestKill9Recovery runs a child process that claims a task, checkpoints
// step 1, then hangs; the parent SIGKILLs it, reopens the same DB, and
// verifies the task resumes from the checkpoint (step 1 not re-executed)
// and the result is delivered exactly once.
func TestKill9Recovery(t *testing.T) {
	if os.Getenv("DISPATCH_KILL9_CHILD") == "1" {
		runKill9Child()
		return
	}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "tasks.db")
	counterPath := filepath.Join(dir, "step1.count")
	readyPath := filepath.Join(dir, "step1.ready")

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	reg, err := NewRegistry(db)
	if err != nil {
		t.Fatal(err)
	}
	task, _, err := reg.CreateTask(mkTask("kill9"))
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	cmd := exec.Command(os.Args[0], "-test.run", "^TestKill9Recovery$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		"DISPATCH_KILL9_CHILD=1",
		"DISPATCH_KILL9_DB="+dbPath,
		"DISPATCH_KILL9_TASK="+task.ID,
		"DISPATCH_KILL9_COUNTER="+counterPath,
		"DISPATCH_KILL9_READY="+readyPath,
	)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Wait for the child to checkpoint step 1, then kill -9 it. The ready
	// file is written only after CheckpointStep returns; waiting on the
	// counter (written before the checkpoint) races the kill against the
	// checkpoint's DB writes.
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(readyPath); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cmd.Process.Kill()
			t.Fatal("child never checkpointed step 1")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err := cmd.Process.Kill(); err != nil { // SIGKILL
		t.Fatal(err)
	}
	_ = cmd.Wait()

	// Restart against the same DB.
	db2, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	db2.SetMaxOpenConns(1)
	reg2, err := NewRegistry(db2)
	if err != nil {
		t.Fatal(err)
	}
	cur, err := reg2.GetTask(task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Status != StatusRunning {
		t.Fatalf("after kill-9 task should still be running (lease pending), got %s", cur.Status)
	}
	if _, err := reg2.GetStep(task.ID, "step:1"); err != nil {
		t.Fatalf("checkpoint lost across kill-9: %v", err)
	}
	// Lease (2s in child) expires; recovery surfaces it and the manager
	// resumes. Step 1 must not re-execute: the counter file stays at 1.
	deliveries := 0
	mgr := &Manager{Registry: reg2, Cap: 2, LeaseDur: 5 * time.Second,
		PollInterval: 100 * time.Millisecond,
		Deliver: func(task *Task) bool {
			if task.Status == StatusDone && reg2.MarkDelivered(task.ID) {
				deliveries++
			}
			return true
		},
		Executor: func(ctx context.Context, tsk *Task, env *ExecEnv) (Outcome, error) {
			if _, ok := env.HasStep("step:1"); !ok {
				// Would re-execute step 1: bump the counter to prove it.
				raw, _ := os.ReadFile(counterPath)
				_ = os.WriteFile(counterPath, append(raw, 'x'), 0o644)
				return Outcome{}, fmt.Errorf("checkpoint missing on resume")
			}
			_, _ = env.Checkpoint(Step{StepName: "step:2", OutputSummary: "finished"})
			return Outcome{Result: "recovered and done"}, nil
		}}
	rec, err := mgr.Recover()
	if err != nil {
		t.Fatal(err)
	}
	_ = rec
	mgr.Start()
	deadline = time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		cur, _ = reg2.GetTask(task.ID)
		if cur.Status == StatusDone {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	mgr.Stop()
	if cur.Status != StatusDone {
		t.Fatalf("task did not recover to done: %s (%s)", cur.Status, cur.ErrorText)
	}
	raw, _ := os.ReadFile(counterPath)
	if string(raw) != "1" {
		t.Fatalf("step 1 re-executed after kill-9: counter=%q", string(raw))
	}
	if deliveries != 1 {
		t.Fatalf("result must be delivered exactly once, got %d", deliveries)
	}
	// A second recovery pass must not redeliver.
	mgr2 := &Manager{Registry: reg2, Cap: 2, Deliver: mgr.Deliver, Executor: mgr.Executor}
	if _, err := mgr2.Recover(); err != nil {
		t.Fatal(err)
	}
	if deliveries != 1 {
		t.Fatalf("second recovery redelivered: %d", deliveries)
	}
}

func runKill9Child() {
	dbPath := os.Getenv("DISPATCH_KILL9_DB")
	taskID := os.Getenv("DISPATCH_KILL9_TASK")
	counterPath := os.Getenv("DISPATCH_KILL9_COUNTER")
	readyPath := os.Getenv("DISPATCH_KILL9_READY")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		os.Exit(2)
	}
	db.SetMaxOpenConns(1)
	reg, err := NewRegistry(db)
	if err != nil {
		os.Exit(2)
	}
	task, claimed, err := reg.ClaimTask(taskID, 2, 2*time.Second)
	if err != nil || !claimed {
		os.Exit(2)
	}
	// Execute step 1 (side effect = counter file), checkpoint it, hang.
	_ = os.WriteFile(counterPath, []byte("1"), 0o644)
	if _, _, err := reg.CheckpointStep(task.ID, task.LeaseOwner, Step{
		StepName: "step:1", OutputSummary: "step one done",
	}); err != nil {
		os.Exit(2)
	}
	// Signal only after the checkpoint is durable.
	_ = os.WriteFile(readyPath, []byte("1"), 0o644)
	time.Sleep(5 * time.Minute)
}
