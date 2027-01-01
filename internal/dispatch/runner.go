package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Outcome is what an executor returns for one claimed task attempt.
type Outcome struct {
	Result    string // handoff summary (truncated to 2000 runes on store)
	ResultRef string // full-result reference (file path / result id)
	// Waiting parks the task (waiting_input unless WaitingApproval);
	// the goroutine exits and a signal requeues it. The executor may
	// already have transitioned the task via a question/approval tool.
	Waiting         bool
	WaitingApproval bool
	Question        string
	Options         []string        // question options (§5.2)
	ApprovalAction  *ApprovalAction // structured approval action (§5.2)
	// MemoryProposalIDs are the pending memory proposals this task
	// created; they ride the handoff event structured (§5.2).
	MemoryProposalIDs []string
	// Paused parks the task for operator resume (budget/retry exhausted).
	Paused bool
}

// ExecError classifies an executor failure for retry/pause decisions.
type ExecError struct {
	Class string // transient|permanent|budget|permission
	Err   error
}

func (e *ExecError) Error() string {
	if e.Err == nil {
		return e.Class
	}
	return e.Err.Error()
}
func (e *ExecError) Unwrap() error { return e.Err }

// ExecEnv is the executor's handle back into the registry for one attempt.
type ExecEnv struct {
	Registry *Registry
	Task     *Task
	Owner    string

	mu             sync.Mutex
	lastProgressAt time.Time
	lastProgress   string
	// NowFunc overrides the clock (tests).
	NowFunc func() time.Time
}

func (e *ExecEnv) now() time.Time {
	if e.NowFunc != nil {
		return e.NowFunc()
	}
	return time.Now()
}

// Checkpoint records a completed step under fencing. existed=true means
// the step was already checkpointed by a previous attempt.
func (e *ExecEnv) Checkpoint(step Step) (bool, error) {
	_, existed, err := e.Registry.CheckpointStep(e.Task.ID, e.Owner, step)
	return existed, err
}

// HasStep reports whether a step already completed (resume skip check)
// and returns its stored output.
func (e *ExecEnv) HasStep(stepName string) (*Step, bool) {
	s, err := e.Registry.GetStep(e.Task.ID, stepName)
	return s, err == nil
}

// Progress stamps a progress note and emits a throttled progress event
// (§5.2/§7: progress is registry-only and silent; the event itself is
// throttled to ≥60s or a stage change so inbox does not grow per step).
// The registry note always updates so task_status stays current.
func (e *ExecEnv) Progress(note string) {
	_ = e.Registry.UpdateProgress(e.Task.ID, e.Owner, note)
	e.mu.Lock()
	now := e.now()
	emit := e.lastProgressAt.IsZero() || now.Sub(e.lastProgressAt) >= ProgressThrottle ||
		progressStage(note) != progressStage(e.lastProgress)
	if emit {
		e.lastProgressAt = now
		e.lastProgress = note
	}
	e.mu.Unlock()
	if !emit {
		return
	}
	// Emit fills token_used/iter_used from the fresh row (M9).
	_, _ = e.Registry.Emit(e.Task, EventProgress, "", map[string]any{
		"note": TruncateRunes(note, ProgressNoteMaxRunes),
	})
}

// AddTokens records categorized token spend (main|cursor|utility)
// through the single registry entry point and refreshes the local
// snapshot so progress events carry current values.
func (e *ExecEnv) AddTokens(category string, n int64) (int64, error) {
	total, err := e.Registry.AddTokenUsedCategory(e.Task.ID, e.Owner, category, n)
	if err == nil {
		e.Task.TokenUsed = total
	}
	return total, err
}

// PreIterCheck is the pre-iteration budget gate pipeline calls
// before each model iteration: it counts the iteration and checks
// token/iter budgets BEFORE spending. ok=false means pause the
// task (return a budget ExecError) instead of another model call.
func (e *ExecEnv) PreIterCheck() (ok bool, reason string) {
	cur, err := e.Registry.GetTask(e.Task.ID)
	if err != nil {
		return false, "fenced"
	}
	e.Task = cur
	// Check BEFORE counting/spending: iter_used == iter_budget
	// means the next iteration would exceed it.
	if chk := e.Registry.CheckBudgetPreIter(cur, "", 0); !chk.OK {
		return false, chk.Reason
	}
	if _, _, err := e.Registry.RecordIteration(e.Task.ID, e.Owner); err != nil {
		return false, "fenced"
	}
	return true, ""
}

// progressStage extracts the stage prefix before ':'/'：' so a stage
// change bypasses the throttle while same-stage chatter does not.
func progressStage(note string) string {
	for _, sep := range []string{":", "："} {
		if i := strings.Index(note, sep); i > 0 && i <= 24 {
			return note[:i]
		}
	}
	return ""
}

// DrainSteer returns pending steer payloads for this task and marks them
// processed — the step-boundary injection point for 改需求.
func (e *ExecEnv) DrainSteer() []string {
	events, err := e.Registry.InboxForTask(e.Task.ID, EventSteer)
	if err != nil {
		return nil
	}
	var out []string
	for _, ev := range events {
		if ev.Status != "pending" {
			continue
		}
		if env, perr := ParseEnvelope(ev.PayloadJSON); perr == nil {
			out = append(out, steerText(env))
		}
		e.Registry.MarkInboxProcessed(ev.ID)
	}
	return out
}

func steerText(env *Envelope) string {
	var data struct {
		Text   string `json:"text"`
		Answer string `json:"answer"`
	}
	_ = unmarshalData(env, &data)
	if data.Text != "" {
		return data.Text
	}
	return data.Answer
}

func unmarshalData(env *Envelope, v any) error {
	if len(env.Data) == 0 {
		return nil
	}
	return jsonUnmarshal(env.Data, v)
}

// Executor runs one claimed task attempt. It must honor ctx cancellation
// (cancel/timeout) and checkpoint completed steps via env.
type Executor func(ctx context.Context, task *Task, env *ExecEnv) (Outcome, error)

// DeliverFunc is called once per terminal/paused/waiting task to surface
// the handoff/failure/question to the foreground. Returning true marks
// the outbox intent sent. Delivery dedupe (MarkDelivered) is the
// callback's job when it actually posts to a chat.
type DeliverFunc func(task *Task) bool

// Manager claims queued tasks under the global concurrency cap and runs
// them in background goroutines. Waiting tasks hold no goroutine.
type Manager struct {
	Registry *Registry
	Executor Executor
	Deliver  DeliverFunc
	// OnStale surfaces a stale-running heartbeat notice (proactive,
	// capped/deduped by HeartbeatOnce). Nil = record only.
	OnStale func(task *Task)
	// OnStaleSteer steers a stale running task to report progress
	// (Phase 3 steer-first; only used when HeartbeatConfig
	// .StaleSteerFirst is set). Nil = record only.
	OnStaleSteer func(task *Task)
	// OnQueuedStuck surfaces a queued-too-long notice (Phase 3,
	// capped/deduped like stale). Nil = record only.
	OnQueuedStuck func(task *Task)
	// OnDeadlineSoon steers/notifies a task near or past its
	// deadline (Phase 3). Nil = record only.
	OnDeadlineSoon func(task *Task, overdue bool)
	// Cap is the global concurrency cap (default GlobalConcurrency=2).
	Cap int
	// LeaseDur is the claim lease (default 90s), renewed while running.
	LeaseDur time.Duration
	// PollInterval bounds claim latency when no Wake arrives.
	PollInterval time.Duration
	// RetryBackoff is the wake_at delay before a transient retry.
	RetryBackoff time.Duration

	mu         sync.Mutex
	cancels    map[string]context.CancelFunc
	running    map[string]bool
	wake       chan struct{}
	stop       chan struct{}
	stopped    bool
	started    bool
	wg         sync.WaitGroup // claim loop
	execWg     sync.WaitGroup // executors
	baseCtx    context.Context
	baseCancel context.CancelFunc
}

func (m *Manager) capN() int {
	// Hard-clamped: a configured override can never exceed
	// MaxConcurrencyCap or disable the cap (audit M14/M17).
	return ClampConcurrency(m.Cap)
}

func (m *Manager) leaseDur() time.Duration {
	if m.LeaseDur > 0 {
		return m.LeaseDur
	}
	return DefaultLeaseDuration
}

func (m *Manager) ensureInitLocked() {
	if m.cancels == nil {
		m.cancels = map[string]context.CancelFunc{}
		m.running = map[string]bool{}
		m.wake = make(chan struct{}, 1)
		m.stop = make(chan struct{})
		m.baseCtx, m.baseCancel = context.WithCancel(context.Background())
	}
}

// Wake nudges the claim loop (new task / signal / slot freed).
func (m *Manager) Wake() {
	m.mu.Lock()
	m.ensureInitLocked()
	wake := m.wake
	m.mu.Unlock()
	select {
	case wake <- struct{}{}:
	default:
	}
}

// Start launches the claim loop. Call Recover first on process startup.
func (m *Manager) Start() {
	m.mu.Lock()
	m.ensureInitLocked()
	if m.stopped || m.started {
		m.mu.Unlock()
		return
	}
	m.started = true
	stop := m.stop
	m.mu.Unlock()
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		poll := m.PollInterval
		if poll <= 0 {
			poll = 5 * time.Second
		}
		ticker := time.NewTicker(poll)
		defer ticker.Stop()
		m.claimAvailable()
		for {
			select {
			case <-stop:
				return
			case <-m.wake:
				m.claimAvailable()
			case <-ticker.C:
				m.claimAvailable()
			}
		}
	}()
}

// Stop cancels the claim loop and all running executors, then waits.
func (m *Manager) Stop() {
	m.mu.Lock()
	m.ensureInitLocked()
	if !m.stopped {
		m.stopped = true
		close(m.stop)
		m.baseCancel()
	}
	m.mu.Unlock()
	m.wg.Wait()
	m.execWg.Wait()
}

// Wait blocks until all currently running executors exit (tests/shutdown).
// It does not wait for the claim loop.
func (m *Manager) Wait() { m.execWg.Wait() }

// RunningCount reports executors live in this process.
func (m *Manager) RunningCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.running)
}

func (m *Manager) claimAvailable() {
	for {
		task, err := m.Registry.ClaimNext(m.capN(), m.leaseDur())
		if err != nil || task == nil {
			return
		}
		m.launch(task)
	}
}

// ClaimAndStart synchronously tries to claim one task (dispatch path, so
// the ack can say running vs queued truthfully) and launches it.
func (m *Manager) ClaimAndStart(taskID string) (status Status, err error) {
	task, claimed, err := m.ClaimOnly(taskID)
	if err != nil {
		return "", err
	}
	if !claimed {
		cur, gerr := m.Registry.GetTask(taskID)
		if gerr != nil {
			return "", gerr
		}
		m.Wake()
		return cur.Status, nil
	}
	m.LaunchClaimed(task)
	return StatusRunning, nil
}

// ClaimOnly reserves a concurrency slot without launching, so the caller
// can finish persisting the context pack before execution starts.
func (m *Manager) ClaimOnly(taskID string) (*Task, bool, error) {
	return m.Registry.ClaimTask(taskID, m.capN(), m.leaseDur())
}

// LaunchClaimed starts the executor for a task claimed via ClaimOnly.
func (m *Manager) LaunchClaimed(task *Task) { m.launch(task) }

func (m *Manager) launch(task *Task) {
	m.mu.Lock()
	m.ensureInitLocked()
	if m.running[task.ID] {
		m.mu.Unlock()
		return
	}
	m.running[task.ID] = true
	base := m.baseCtx
	m.execWg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.execWg.Done()
		defer func() {
			m.mu.Lock()
			delete(m.running, task.ID)
			delete(m.cancels, task.ID)
			m.mu.Unlock()
			m.claimAvailable() // slot transfers synchronously to the next queued task
		}()
		m.execute(base, task)
	}()
}

// CancelTask records the cancel event and interrupts a running executor;
// the executor checkpoints and transitions to cancelled at its boundary.
func (m *Manager) CancelTask(taskID, reason string) (*Task, error) {
	t, err := m.Registry.RequestCancel(taskID, reason)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	cancel := m.cancels[taskID]
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return t, nil
}

// SignalTask records a steer/answer/approval signal and wakes the runner.
func (m *Manager) SignalTask(taskID string, kind EventKind, dedupeKey string, data any) (*Task, error) {
	t, err := m.Registry.Signal(taskID, kind, dedupeKey, data)
	if err != nil {
		return nil, err
	}
	m.Wake()
	return t, nil
}

// Recover runs the startup scan, surfaces parked tasks to the foreground
// (paused 通知), replays pending outbox deliveries, and wakes claiming
// for queued / expired-lease tasks. Inbox events for tasks are left
// pending for their executors to drain; foreground-bound events
// (handoff/failure/question) for terminal/waiting tasks are delivered.
func (m *Manager) Recover() (*Recovery, error) {
	rec, err := m.Registry.Recover()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	deliver := func(t *Task) {
		if t == nil || seen[t.ID] || m.Deliver == nil {
			return
		}
		seen[t.ID] = true
		if m.Deliver(t) {
			// Mark matching pending outbox intents sent.
			for _, ob := range rec.PendingOutbox {
				if ob.TaskID == t.ID {
					m.Registry.MarkOutboxSent(ob.ID)
				}
			}
		}
	}
	for _, t := range rec.Paused {
		deliver(t)
	}
	for _, ob := range rec.PendingOutbox {
		if ob.TaskID == "" {
			continue
		}
		if t, gerr := m.Registry.GetTask(ob.TaskID); gerr == nil && t.Status.Terminal() {
			deliver(t)
		}
	}
	m.Wake()
	return rec, nil
}

func (m *Manager) execute(base context.Context, task *Task) {
	owner := task.LeaseOwner
	timeout := DefaultTaskTimeout
	if task.Brief.TimeoutMinutes > 0 {
		timeout = time.Duration(task.Brief.TimeoutMinutes) * time.Minute
	} else if task.Kind == KindCursor {
		timeout = CursorTaskTimeout
	} else if task.Kind == KindSubagent {
		timeout = SubagentTaskTimeout
	}
	ctx, cancel := context.WithTimeout(base, timeout)
	m.mu.Lock()
	m.ensureInitLocked()
	m.cancels[task.ID] = cancel
	m.mu.Unlock()
	defer cancel()

	// Lease heartbeat: renew well inside the lease; fencing loss cancels
	// the executor so a reclaimed task never runs twice.
	renewCtx, renewCancel := context.WithCancel(context.Background())
	defer renewCancel()
	go func() {
		interval := m.leaseDur() / 3
		if interval < 50*time.Millisecond {
			interval = 50 * time.Millisecond
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-renewCtx.Done():
				return
			case <-ticker.C:
				if err := m.Registry.RenewLease(task.ID, owner, m.leaseDur(), ""); err != nil {
					cancel()
					return
				}
			}
		}
	}()

	env := &ExecEnv{Registry: m.Registry, Task: task, Owner: owner}
	// Budget gate before spending (audit M13): a task already over
	// its token/iter budget pauses instead of running another
	// attempt. Per-iteration checks are env.PreIterCheck.
	if chk := m.Registry.CheckBudgetPreIter(task, "", 0); !chk.OK {
		if t, terr := m.Registry.Transition(task.ID, StatusPaused, TransitionOpts{
			LeaseOwner: owner, ErrorClass: "budget",
			ErrorText: "budget exceeded before execution: " + chk.Reason,
			Detail:    "budget-paused-precheck",
		}); terr == nil {
			_, _ = m.Registry.Emit(t, EventFailure, "", map[string]any{
				"error_class": "budget", "error": "budget exceeded: " + chk.Reason,
				"suggestion": "resume",
			})
			m.deliver(t)
		}
		return
	}
	outcome, err := m.Executor(ctx, task, env)
	renewCancel()

	cur, gerr := m.Registry.GetTask(task.ID)
	if gerr != nil {
		return
	}
	// A question/approval tool may already have parked the task; the
	// goroutine simply exits (waiting 不佔 goroutine).
	if cur.Status.Waiting() || cur.Status == StatusPaused {
		m.Registry.ReleaseLease(task.ID, owner)
		m.deliver(cur)
		return
	}
	if cur.Status.Terminal() {
		m.deliver(cur)
		return
	}
	// Fenced: another executor owns it now; write nothing.
	if cur.LeaseOwner != owner {
		return
	}

	if cur.CancelRequested || (err != nil && errors.Is(err, context.Canceled) && base.Err() == nil && ctx.Err() == context.Canceled) {
		_, _, _ = m.Registry.CheckpointStep(task.ID, owner, Step{
			StepName: "cancel:final", OutputSummary: "cancelled at step boundary; completed steps are checkpointed above",
		})
		if t, terr := m.Registry.Transition(task.ID, StatusCancelled, TransitionOpts{
			LeaseOwner: owner, ErrorClass: "permanent", ErrorText: "cancelled",
			ResultSummary: TruncateRunes(outcome.Result, HandoffSummaryMaxRunes), Detail: "cancel",
		}); terr == nil {
			_, _ = m.Registry.Emit(t, EventFailure, "cancelled:"+task.ID, map[string]any{
				"error_class": "permanent", "error": "cancelled", "suggestion": "abandon",
			})
			m.deliver(t)
		}
		return
	}

	if err != nil {
		class := "permanent"
		var ee *ExecError
		if errors.As(err, &ee) && ee.Class != "" {
			class = ee.Class
		} else if errors.Is(err, context.DeadlineExceeded) {
			class = "transient"
		}
		switch {
		case class == "budget":
			if t, terr := m.Registry.Transition(task.ID, StatusPaused, TransitionOpts{
				LeaseOwner: owner, ErrorClass: class, ErrorText: err.Error(),
				ResultSummary: TruncateRunes(outcome.Result, HandoffSummaryMaxRunes), Detail: "budget-paused",
			}); terr == nil {
				_, _ = m.Registry.Emit(t, EventFailure, "", map[string]any{
					"error_class": class, "error": err.Error(), "suggestion": "resume",
				})
				m.deliver(t)
			}
		case class == "transient" && cur.Attempts < cur.MaxAttempts && base.Err() == nil:
			backoff := m.RetryBackoff
			if backoff <= 0 {
				backoff = DefaultRetryBackoff
			}
			_, _ = m.Registry.Transition(task.ID, StatusQueued, TransitionOpts{
				LeaseOwner: owner, ErrorClass: class, ErrorText: err.Error(),
				WakeAt: nowPlus(backoff), Detail: "transient-retry",
			})
			// Wake after backoff via the poll loop; also nudge then.
			time.AfterFunc(backoff, m.Wake)
		default:
			if t, terr := m.Registry.Transition(task.ID, StatusFailed, TransitionOpts{
				LeaseOwner: owner, ErrorClass: class, ErrorText: err.Error(),
				ResultSummary: TruncateRunes(outcome.Result, HandoffSummaryMaxRunes), Detail: "failed",
			}); terr == nil {
				_, _ = m.Registry.Emit(t, EventFailure, "failure:"+task.ID, map[string]any{
					"error_class": class, "error": err.Error(),
					"suggestion": failureSuggestion(class, cur),
				})
				m.enqueueDelivery(t, EventFailure)
				m.deliver(t)
			}
		}
		return
	}

	if outcome.Waiting || outcome.WaitingApproval {
		to := StatusWaitingInput
		kind := EventQuestion
		if outcome.WaitingApproval {
			to = StatusWaitingApproval
			kind = EventApprovalRequest
		}
		// Free-text/missing deadline -> default 24h wake (L2);
		// Transition enforces the same rule for other callers.
		wakeAt := WaitingWakeAt(task.Brief.Deadline, time.Now())
		if t, terr := m.Registry.Transition(task.ID, to, TransitionOpts{
			LeaseOwner: owner, ProgressNote: TruncateRunes(outcome.Question, ProgressNoteMaxRunes),
			WakeAt: wakeAt, Detail: "waiting",
		}); terr == nil {
			data := map[string]any{"question": outcome.Question, "deadline": wakeAt}
			if len(outcome.Options) > 0 {
				data["options"] = outcome.Options
			}
			if outcome.ApprovalAction != nil {
				data["action"] = *outcome.ApprovalAction
			}
			_, _ = m.Registry.Emit(t, kind, "", data)
			m.deliver(t)
		}
		return
	}
	if outcome.Paused {
		if t, terr := m.Registry.Transition(task.ID, StatusPaused, TransitionOpts{
			LeaseOwner: owner, ResultSummary: TruncateRunes(outcome.Result, HandoffSummaryMaxRunes),
			Detail: "paused",
		}); terr == nil {
			m.deliver(t)
		}
		return
	}

	summary := TruncateRunes(outcome.Result, HandoffSummaryMaxRunes)
	if summary == "" {
		summary = "(empty result)"
	}
	t, terr := m.Registry.Transition(task.ID, StatusDone, TransitionOpts{
		LeaseOwner: owner, ResultSummary: summary, ResultRef: outcome.ResultRef,
		Detail: "done",
	})
	if terr != nil {
		return
	}
	proposalIDs := outcome.MemoryProposalIDs
	if proposalIDs == nil {
		proposalIDs = []string{}
	}
	_, _ = m.Registry.Emit(t, EventHandoff, "handoff:"+task.ID, map[string]any{
		"result_summary": summary, "result_ref": outcome.ResultRef,
		"memory_proposal_ids": proposalIDs,
	})
	m.enqueueDelivery(t, EventHandoff)
	m.deliver(t)
}

func failureSuggestion(class string, t *Task) string {
	switch class {
	case "transient":
		return "resume"
	case "budget", "permission":
		return "resume"
	default:
		return "abandon"
	}
}

// enqueueDelivery writes the outbox intent before any chat send, deduped
// per task so a result is delivered exactly once.
func (m *Manager) enqueueDelivery(t *Task, kind EventKind) {
	_, _ = m.Registry.AddOutbox(OutboxEvent{
		AccountID: t.AccountID, ChatID: t.ChatID, TaskID: t.ID,
		DedupeKey: "deliver:" + t.ID,
		Kind:      kind,
		PayloadJSON: mustEnvelope(kind, t.ID, map[string]any{
			"status": string(t.Status), "result_summary": t.ResultSummary,
			"error": t.ErrorText,
		}),
	})
}

func (m *Manager) deliver(t *Task) {
	if m.Deliver == nil {
		return
	}
	if m.Deliver(t) {
		if pending, err := m.Registry.PendingOutbox(200); err == nil {
			for _, ob := range pending {
				if ob.TaskID == t.ID {
					m.Registry.MarkOutboxSent(ob.ID)
				}
			}
		}
	}
}

// ClassifyError is a small helper for executors.
func ClassifyError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "budget"):
		return "budget"
	case strings.Contains(msg, "permission") || strings.Contains(msg, "full-access") || strings.Contains(msg, "not allowed"):
		return "permission"
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(msg, "timeout") ||
		strings.Contains(msg, "temporar") || strings.Contains(msg, "connection"):
		return "transient"
	default:
		return fmt.Sprintf("permanent")
	}
}
