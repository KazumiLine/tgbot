package dispatch

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrFenced is returned when a stale lease owner tries to write: the task
// was reclaimed by another executor and the old one must stop.
var ErrFenced = errors.New("dispatch: lease fenced (task reclaimed by another executor)")

// ErrNotFound is returned for unknown task ids.
var ErrNotFound = errors.New("dispatch: task not found")

const schema = `
CREATE TABLE IF NOT EXISTS agent_tasks(
 id TEXT PRIMARY KEY,
 parent_task_id TEXT NOT NULL DEFAULT '',
 parent_job_id TEXT NOT NULL DEFAULT '',
 job_id TEXT NOT NULL DEFAULT '',
 account_id TEXT NOT NULL,
 chat_id INTEGER NOT NULL DEFAULT 0,
 chat_type TEXT NOT NULL DEFAULT '',
 sender_id INTEGER NOT NULL DEFAULT 0,
 sender_name TEXT NOT NULL DEFAULT '',
 initiator TEXT NOT NULL DEFAULT '',
 kind TEXT NOT NULL DEFAULT 'subagent',
 status TEXT NOT NULL DEFAULT 'queued',
 version INTEGER NOT NULL DEFAULT 0,
 title TEXT NOT NULL DEFAULT '',
 brief_json TEXT NOT NULL DEFAULT '{}',
 context_pack_json TEXT NOT NULL DEFAULT '',
 tool_allowlist_json TEXT NOT NULL DEFAULT '[]',
 read_only INTEGER NOT NULL DEFAULT 0,
 full_access INTEGER NOT NULL DEFAULT 0,
 depth INTEGER NOT NULL DEFAULT 1,
 priority INTEGER NOT NULL DEFAULT 0,
 model_profile_id TEXT NOT NULL DEFAULT '',
 token_budget INTEGER NOT NULL DEFAULT 0,
 token_used INTEGER NOT NULL DEFAULT 0,
 iter_budget INTEGER NOT NULL DEFAULT 0,
 result_summary TEXT NOT NULL DEFAULT '',
 result_ref TEXT NOT NULL DEFAULT '',
 error_class TEXT NOT NULL DEFAULT '',
 error_text TEXT NOT NULL DEFAULT '',
 progress_note TEXT NOT NULL DEFAULT '',
 lease_owner TEXT NOT NULL DEFAULT '',
 lease_until TEXT NOT NULL DEFAULT '',
 attempts INTEGER NOT NULL DEFAULT 0,
 max_attempts INTEGER NOT NULL DEFAULT 3,
 cancel_requested INTEGER NOT NULL DEFAULT 0,
 wake_at TEXT NOT NULL DEFAULT '',
 deadline_at TEXT NOT NULL DEFAULT '',
 delivered_at TEXT NOT NULL DEFAULT '',
 delivery_mode TEXT NOT NULL DEFAULT 'wake',
 idempotency_key TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL,
 started_at TEXT NOT NULL DEFAULT '',
 finished_at TEXT NOT NULL DEFAULT '',
 updated_at TEXT NOT NULL DEFAULT '');
CREATE UNIQUE INDEX IF NOT EXISTS idx_agent_tasks_idem ON agent_tasks(idempotency_key) WHERE idempotency_key<>'';
CREATE INDEX IF NOT EXISTS idx_agent_tasks_status ON agent_tasks(status, wake_at, created_at);
CREATE INDEX IF NOT EXISTS idx_agent_tasks_chat ON agent_tasks(account_id, chat_id, created_at DESC);
CREATE TABLE IF NOT EXISTS task_steps(
 task_id TEXT NOT NULL,
 step_name TEXT NOT NULL,
 seq INTEGER NOT NULL DEFAULT 0,
 input_digest TEXT NOT NULL DEFAULT '',
 output_summary TEXT NOT NULL DEFAULT '',
 output_ref TEXT NOT NULL DEFAULT '',
 error_text TEXT NOT NULL DEFAULT '',
 token_used INTEGER NOT NULL DEFAULT 0,
 created_at TEXT NOT NULL,
 UNIQUE(task_id, step_name));
CREATE TABLE IF NOT EXISTS inbox(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 account_id TEXT NOT NULL DEFAULT '',
 chat_id INTEGER NOT NULL DEFAULT 0,
 task_id TEXT NOT NULL DEFAULT '',
 kind TEXT NOT NULL,
 payload_json TEXT NOT NULL DEFAULT '{}',
 dedupe_key TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL DEFAULT 'pending',
 created_at TEXT NOT NULL,
 processed_at TEXT NOT NULL DEFAULT '');
CREATE UNIQUE INDEX IF NOT EXISTS idx_inbox_dedupe ON inbox(dedupe_key) WHERE dedupe_key<>'';
CREATE INDEX IF NOT EXISTS idx_inbox_pending ON inbox(status, id);
CREATE INDEX IF NOT EXISTS idx_inbox_task ON inbox(task_id, id);
CREATE TABLE IF NOT EXISTS outbox(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 account_id TEXT NOT NULL DEFAULT '',
 chat_id INTEGER NOT NULL DEFAULT 0,
 task_id TEXT NOT NULL DEFAULT '',
 payload_json TEXT NOT NULL DEFAULT '{}',
 dedupe_key TEXT NOT NULL DEFAULT '',
 status TEXT NOT NULL DEFAULT 'pending',
 created_at TEXT NOT NULL,
 sent_at TEXT NOT NULL DEFAULT '');
CREATE UNIQUE INDEX IF NOT EXISTS idx_outbox_dedupe ON outbox(dedupe_key) WHERE dedupe_key<>'';
CREATE INDEX IF NOT EXISTS idx_outbox_pending ON outbox(status, id);
-- Append-only state-transition log (§5.1). The four tables above are the
-- registry; this records every transition for audit/recovery diagnosis.
CREATE TABLE IF NOT EXISTS task_events(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 task_id TEXT NOT NULL,
 from_status TEXT NOT NULL DEFAULT '',
 to_status TEXT NOT NULL DEFAULT '',
 kind TEXT NOT NULL DEFAULT '',
 detail TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_task_events_task ON task_events(task_id, id);
`

// Registry is the durable task store over the shared SQLite database.
type Registry struct {
	db *sql.DB
}

// NewRegistry wraps db and ensures the dispatch schema exists. Safe on a
// pre-existing database: every statement is IF NOT EXISTS.
func NewRegistry(db *sql.DB) (*Registry, error) {
	r := &Registry{db: db}
	if err := r.EnsureSchema(); err != nil {
		return nil, err
	}
	return r, nil
}

// EnsureSchema creates the dispatch tables if missing.
func (r *Registry) EnsureSchema() error {
	_, err := r.db.Exec(schema)
	if err != nil {
		return fmt.Errorf("dispatch migrate: %w", err)
	}
	return nil
}

// DB exposes the underlying handle for the few callers that need raw SQL.
func (r *Registry) DB() *sql.DB { return r.db }

func newID(prefix string) string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// NewLeaseOwner returns a random fencing token for one claim.
func NewLeaseOwner() string { return newID("lease_") }

func idPrefix(k Kind) string {
	switch k {
	case KindCursor:
		return "cur_"
	case KindSubagent:
		return "sub_"
	default:
		return "task_"
	}
}

const taskCols = `id,parent_task_id,parent_job_id,job_id,account_id,chat_id,chat_type,sender_id,sender_name,initiator,kind,status,version,title,brief_json,context_pack_json,tool_allowlist_json,read_only,full_access,depth,priority,model_profile_id,token_budget,token_used,iter_budget,result_summary,result_ref,error_class,error_text,progress_note,lease_owner,lease_until,attempts,max_attempts,cancel_requested,wake_at,deadline_at,delivered_at,delivery_mode,idempotency_key,created_at,started_at,finished_at,updated_at`

type rowScanner interface{ Scan(dest ...any) error }

func scanTask(row rowScanner) (*Task, error) {
	var t Task
	var kind, status, briefJSON, packJSON, allowJSON string
	var readOnly, fullAccess, cancelReq int
	err := row.Scan(&t.ID, &t.ParentTaskID, &t.ParentJobID, &t.JobID, &t.AccountID, &t.ChatID,
		&t.ChatType, &t.SenderID, &t.SenderName, &t.Initiator, &kind, &status, &t.Version,
		&t.Title, &briefJSON, &packJSON, &allowJSON, &readOnly, &fullAccess, &t.Depth,
		&t.Priority, &t.ModelProfileID, &t.TokenBudget, &t.TokenUsed, &t.IterBudget,
		&t.ResultSummary, &t.ResultRef, &t.ErrorClass, &t.ErrorText, &t.ProgressNote,
		&t.LeaseOwner, &t.LeaseUntil, &t.Attempts, &t.MaxAttempts, &cancelReq,
		&t.WakeAt, &t.DeadlineAt, &t.DeliveredAt, &t.DeliveryMode, &t.IdempotencyKey,
		&t.CreatedAt, &t.StartedAt, &t.FinishedAt, &t.UpdatedAt)
	if err != nil {
		return nil, err
	}
	t.Kind = Kind(kind)
	t.Status = Status(status)
	t.ReadOnly = readOnly != 0
	t.FullAccess = fullAccess != 0
	t.CancelRequested = cancelReq != 0
	_ = json.Unmarshal([]byte(briefJSON), &t.Brief)
	if packJSON != "" {
		var p ContextPack
		if json.Unmarshal([]byte(packJSON), &p) == nil {
			t.ContextPack = &p
		}
	}
	_ = json.Unmarshal([]byte(allowJSON), &t.ToolAllowlist)
	return &t, nil
}

// CreateTask persists a queued task before any execution starts (spawn
// 落盤先行). A duplicate idempotency key returns the original task with
// created=false instead of dispatching twice.
func (r *Registry) CreateTask(t *Task) (stored *Task, created bool, err error) {
	if t.Kind == "" {
		t.Kind = KindSubagent
	}
	if t.ID == "" {
		t.ID = newID(idPrefix(t.Kind))
	}
	if t.Status == "" {
		t.Status = StatusQueued
	}
	if t.MaxAttempts <= 0 {
		t.MaxAttempts = 3
	}
	if t.DeliveryMode == "" {
		t.DeliveryMode = "wake"
	}
	if t.Title == "" {
		t.Title = TruncateRunes(t.Brief.Title, 120)
	}
	if t.Title == "" {
		t.Title = TruncateRunes(t.Brief.Goal, 120)
	}
	now := Now()
	t.CreatedAt = now
	t.UpdatedAt = now
	briefJSON, _ := json.Marshal(t.Brief)
	allowJSON, _ := json.Marshal(t.ToolAllowlist)
	packJSON := ""
	if t.ContextPack != nil {
		raw, _ := json.Marshal(t.ContextPack)
		packJSON = string(raw)
	}
	res, err := r.db.Exec(`INSERT INTO agent_tasks(`+taskCols+`)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO NOTHING`,
		t.ID, t.ParentTaskID, t.ParentJobID, t.JobID, t.AccountID, t.ChatID, t.ChatType,
		t.SenderID, t.SenderName, t.Initiator, string(t.Kind), string(t.Status), t.Version,
		t.Title, string(briefJSON), packJSON, string(allowJSON), boolInt(t.ReadOnly),
		boolInt(t.FullAccess), t.Depth, t.Priority, t.ModelProfileID, t.TokenBudget,
		t.TokenUsed, t.IterBudget, t.ResultSummary, t.ResultRef, t.ErrorClass, t.ErrorText,
		t.ProgressNote, t.LeaseOwner, t.LeaseUntil, t.Attempts, t.MaxAttempts,
		boolInt(t.CancelRequested), t.WakeAt, t.DeadlineAt, t.DeliveredAt, t.DeliveryMode,
		t.IdempotencyKey, t.CreatedAt, t.StartedAt, t.FinishedAt, t.UpdatedAt)
	if err != nil {
		// The partial unique index on idempotency_key is not a conflict
		// target SQLite can infer from ON CONFLICT(id); a duplicate key
		// surfaces as a constraint error and resolves to the original.
		if t.IdempotencyKey != "" && isUniqueErr(err) {
			existing, gerr := r.GetByIdempotencyKey(t.IdempotencyKey)
			if gerr == nil {
				return existing, false, nil
			}
		}
		return nil, false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		existing, gerr := r.GetTask(t.ID)
		if gerr != nil {
			return nil, false, gerr
		}
		return existing, false, nil
	}
	// The dispatch event itself lands in the inbox (dedupe by task) so the
	// protocol trail is complete even if the process dies right after.
	_, _ = r.AddInbox(InboxEvent{
		AccountID: t.AccountID, ChatID: t.ChatID, TaskID: t.ID, Kind: EventDispatch,
		DedupeKey: "dispatch:" + t.ID,
		PayloadJSON: mustEnvelope(EventDispatch, t.ID, map[string]any{
			"title": t.Title, "kind": string(t.Kind), "depth": t.Depth,
			"token_budget": t.TokenBudget, "delivery_mode": t.DeliveryMode,
		}),
	})
	return t, true, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func isUniqueErr(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "unique")
}

func mustEnvelope(kind EventKind, taskID string, data any) string {
	raw, err := MarshalEnvelope(kind, taskID, data)
	if err != nil {
		return "{}"
	}
	return raw
}

func (r *Registry) logEvent(taskID string, from, to Status, kind, detail string) {
	_, _ = r.db.Exec(`INSERT INTO task_events(task_id,from_status,to_status,kind,detail,created_at)
		VALUES(?,?,?,?,?,?)`, taskID, string(from), string(to), kind, TruncateRunes(detail, 500), Now())
}

// GetTask loads one task.
func (r *Registry) GetTask(id string) (*Task, error) {
	t, err := scanTask(r.db.QueryRow(`SELECT `+taskCols+` FROM agent_tasks WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return t, err
}

// GetByIdempotencyKey loads the task created under a dispatch key.
func (r *Registry) GetByIdempotencyKey(key string) (*Task, error) {
	t, err := scanTask(r.db.QueryRow(`SELECT `+taskCols+` FROM agent_tasks WHERE idempotency_key=?`, key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return t, err
}

// ListTasks returns recent tasks for an account (chatID 0 = all chats),
// newest first. statuses filters when non-empty.
func (r *Registry) ListTasks(accountID string, chatID int64, limit int, statuses ...Status) ([]*Task, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	q := `SELECT ` + taskCols + ` FROM agent_tasks WHERE account_id=?`
	args := []any{accountID}
	if chatID != 0 {
		q += ` AND chat_id=?`
		args = append(args, chatID)
	}
	if len(statuses) > 0 {
		ph := make([]string, len(statuses))
		for i, s := range statuses {
			ph[i] = "?"
			args = append(args, string(s))
		}
		q += ` AND status IN (` + strings.Join(ph, ",") + `)`
	}
	q += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := r.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ActiveCount counts tasks currently holding a valid lease (running and
// not expired) — the global concurrency gauge.
func (r *Registry) ActiveCount() int {
	var n int
	_ = r.db.QueryRow(`SELECT COUNT(*) FROM agent_tasks
		WHERE status='running' AND lease_until>?`, Now()).Scan(&n)
	return n
}

// claimTx claims one specific task inside an immediate transaction so the
// concurrency cap check and the lease write are atomic against other
// claimants. Returns the claimed task (fresh lease owner) or nil.
func (r *Registry) claimTx(taskID string, capN int, leaseDur time.Duration) (*Task, error) {
	tx, err := r.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`SELECT 1 FROM agent_tasks LIMIT 1`); err != nil {
		return nil, err
	}
	now := Now()
	var candID string
	if taskID != "" {
		candID = taskID
	} else {
		// Oldest claimable: queued whose wake_at arrived, or running with
		// an expired lease (crashed executor), attempts permitting.
		err = tx.QueryRow(`SELECT id FROM agent_tasks WHERE
			(status='queued' AND (wake_at='' OR wake_at<=?) AND attempts<max_attempts)
			OR (status='running' AND lease_until<>'' AND lease_until<=? AND attempts<max_attempts)
			ORDER BY priority DESC, created_at ASC, id ASC LIMIT 1`, now, now).Scan(&candID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
	cur, err := scanTask(tx.QueryRow(`SELECT `+taskCols+` FROM agent_tasks WHERE id=?`, candID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	claimable := (cur.Status == StatusQueued && (cur.WakeAt == "" || cur.WakeAt <= now)) ||
		(cur.Status == StatusRunning && cur.LeaseUntil != "" && cur.LeaseUntil <= now)
	if !claimable || cur.Attempts >= cur.MaxAttempts {
		return nil, nil
	}
	if capN > 0 && cur.Status == StatusQueued {
		var active int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM agent_tasks
			WHERE status='running' AND lease_until>?`, now).Scan(&active); err != nil {
			return nil, err
		}
		if active >= capN {
			return nil, nil
		}
	}
	owner := NewLeaseOwner()
	until := nowPlus(leaseDur)
	res, err := tx.Exec(`UPDATE agent_tasks SET status='running', lease_owner=?, lease_until=?,
		attempts=attempts+1, version=version+1, cancel_requested=0, delivered_at='',
		started_at=CASE WHEN started_at='' THEN ? ELSE started_at END, updated_at=?
		WHERE id=? AND version=?`, owner, until, now, now, candID, cur.Version)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, nil // lost the optimistic-lock race
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return r.GetTask(candID)
}

// ClaimTask tries to claim one specific queued/expired task under the
// global concurrency cap. claimed=false means it stays queued.
func (r *Registry) ClaimTask(taskID string, capN int, leaseDur time.Duration) (*Task, bool, error) {
	t, err := r.claimTx(taskID, capN, leaseDur)
	if err != nil || t == nil {
		return nil, false, err
	}
	return t, true, nil
}

// ClaimNext claims the oldest claimable task under the cap, or nil.
func (r *Registry) ClaimNext(capN int, leaseDur time.Duration) (*Task, error) {
	return r.claimTx("", capN, leaseDur)
}

// RenewLease extends the lease (heartbeat) and optionally records progress.
// A fenced owner gets ErrFenced and must stop executing.
func (r *Registry) RenewLease(taskID, owner string, leaseDur time.Duration, progress string) error {
	res, err := r.db.Exec(`UPDATE agent_tasks SET lease_until=?, updated_at=?,
		progress_note=CASE WHEN ?<>'' THEN ? ELSE progress_note END
		WHERE id=? AND lease_owner=? AND status='running'`,
		nowPlus(leaseDur), Now(), progress, progress, taskID, owner)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrFenced
	}
	return nil
}

// ReleaseLease clears the lease without changing status (waiting/paused
// tasks hold no goroutine and no lease).
func (r *Registry) ReleaseLease(taskID, owner string) {
	_, _ = r.db.Exec(`UPDATE agent_tasks SET lease_owner='', lease_until='', updated_at=?
		WHERE id=? AND lease_owner=?`, Now(), taskID, owner)
}

// TransitionOpts carries the fields a state transition may stamp.
type TransitionOpts struct {
	LeaseOwner    string // when set, the write is fenced to this owner
	ResultSummary string
	ResultRef     string
	ErrorClass    string
	ErrorText     string
	ProgressNote  string
	WakeAt        string
	Detail        string
}

// Transition moves a task through the state machine with an optimistic
// version check. Terminal/waiting/paused transitions clear the lease.
func (r *Registry) Transition(taskID string, to Status, opts TransitionOpts) (*Task, error) {
	cur, err := r.GetTask(taskID)
	if err != nil {
		return nil, err
	}
	if !CanTransition(cur.Status, to) {
		return nil, fmt.Errorf("dispatch: illegal transition %s -> %s for task %s", cur.Status, to, taskID)
	}
	if opts.LeaseOwner != "" && cur.LeaseOwner != opts.LeaseOwner {
		return nil, ErrFenced
	}
	now := Now()
	finished := cur.FinishedAt
	if to.Terminal() {
		finished = now
	}
	clearLease := to.Terminal() || to.Waiting() || to == StatusPaused || to == StatusQueued
	q := `UPDATE agent_tasks SET status=?, version=version+1, updated_at=?, finished_at=?,
		result_summary=CASE WHEN ?<>'' THEN ? ELSE result_summary END,
		result_ref=CASE WHEN ?<>'' THEN ? ELSE result_ref END,
		error_class=CASE WHEN ?<>'' THEN ? ELSE error_class END,
		error_text=CASE WHEN ?<>'' THEN ? ELSE error_text END,
		progress_note=CASE WHEN ?<>'' THEN ? ELSE progress_note END,
		wake_at=?`
	args := []any{string(to), now, finished,
		opts.ResultSummary, opts.ResultSummary, opts.ResultRef, opts.ResultRef,
		opts.ErrorClass, opts.ErrorClass, opts.ErrorText, opts.ErrorText,
		opts.ProgressNote, opts.ProgressNote, opts.WakeAt}
	if clearLease {
		q += `, lease_owner='', lease_until=''`
	}
	q += ` WHERE id=? AND version=?`
	args = append(args, taskID, cur.Version)
	if opts.LeaseOwner != "" {
		q += ` AND lease_owner=?`
		args = append(args, opts.LeaseOwner)
	}
	res, err := r.db.Exec(q, args...)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if opts.LeaseOwner != "" {
			return nil, ErrFenced
		}
		return nil, fmt.Errorf("dispatch: transition conflict for task %s", taskID)
	}
	r.logEvent(taskID, cur.Status, to, "transition", opts.Detail)
	return r.GetTask(taskID)
}

// UpdateProgress stamps a progress note without a state change.
func (r *Registry) UpdateProgress(taskID, owner, note string) error {
	note = TruncateRunes(note, 200)
	q := `UPDATE agent_tasks SET progress_note=?, updated_at=? WHERE id=?`
	args := []any{note, Now(), taskID}
	if owner != "" {
		q += ` AND lease_owner=? AND status='running'`
		args = append(args, owner)
	}
	res, err := r.db.Exec(q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 && owner != "" {
		return ErrFenced
	}
	return nil
}

// AddTokenUsed accumulates model token spend against the task budget and
// returns the new total. Fenced when owner is set.
func (r *Registry) AddTokenUsed(taskID, owner string, n int64) (int64, error) {
	if n <= 0 {
		t, err := r.GetTask(taskID)
		if err != nil {
			return 0, err
		}
		return t.TokenUsed, nil
	}
	q := `UPDATE agent_tasks SET token_used=token_used+?, updated_at=? WHERE id=?`
	args := []any{n, Now(), taskID}
	if owner != "" {
		q += ` AND lease_owner=?`
		args = append(args, owner)
	}
	res, err := r.db.Exec(q, args...)
	if err != nil {
		return 0, err
	}
	if rows, _ := res.RowsAffected(); rows == 0 && owner != "" {
		return 0, ErrFenced
	}
	t, err := r.GetTask(taskID)
	if err != nil {
		return 0, err
	}
	return t.TokenUsed, nil
}

// SetJobID links the observability job row (agent_jobs) to the task.
func (r *Registry) SetJobID(taskID, jobID string) {
	_, _ = r.db.Exec(`UPDATE agent_tasks SET job_id=?, updated_at=? WHERE id=?`, jobID, Now(), taskID)
}

// SetContextPack persists the assembled pack (recovery reuses it verbatim).
func (r *Registry) SetContextPack(taskID string, pack *ContextPack) error {
	raw, err := json.Marshal(pack)
	if err != nil {
		return err
	}
	_, err = r.db.Exec(`UPDATE agent_tasks SET context_pack_json=?, updated_at=? WHERE id=?`,
		string(raw), Now(), taskID)
	return err
}

// CheckpointStep records one completed step. Re-checkpointing the same
// semantic step name is a no-op returning the existing row (existed=true):
// a completed step is never re-executed or overwritten. When owner is set
// the write is fenced to the current lease holder.
func (r *Registry) CheckpointStep(taskID, owner string, step Step) (stored *Step, existed bool, err error) {
	if owner != "" {
		cur, gerr := r.GetTask(taskID)
		if gerr != nil {
			return nil, false, gerr
		}
		if cur.Status != StatusRunning || cur.LeaseOwner != owner {
			return nil, false, ErrFenced
		}
	}
	if existing, gerr := r.GetStep(taskID, step.StepName); gerr == nil {
		return existing, true, nil
	}
	var seq int64
	_ = r.db.QueryRow(`SELECT COALESCE(MAX(seq),0)+1 FROM task_steps WHERE task_id=?`, taskID).Scan(&seq)
	step.TaskID = taskID
	step.Seq = seq
	step.CreatedAt = Now()
	step.OutputSummary = TruncateRunes(step.OutputSummary, 8000)
	_, err = r.db.Exec(`INSERT INTO task_steps(task_id,step_name,seq,input_digest,output_summary,output_ref,error_text,token_used,created_at)
		VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(task_id,step_name) DO NOTHING`,
		taskID, step.StepName, step.Seq, step.InputDigest, step.OutputSummary,
		step.OutputRef, step.ErrorText, step.TokenUsed, step.CreatedAt)
	if err != nil {
		return nil, false, err
	}
	stored, err = r.GetStep(taskID, step.StepName)
	if err != nil {
		return nil, false, err
	}
	return stored, stored.Seq != seq, nil
}

// GetStep loads one checkpoint.
func (r *Registry) GetStep(taskID, stepName string) (*Step, error) {
	var s Step
	err := r.db.QueryRow(`SELECT task_id,step_name,seq,input_digest,output_summary,output_ref,error_text,token_used,created_at
		FROM task_steps WHERE task_id=? AND step_name=?`, taskID, stepName).
		Scan(&s.TaskID, &s.StepName, &s.Seq, &s.InputDigest, &s.OutputSummary,
			&s.OutputRef, &s.ErrorText, &s.TokenUsed, &s.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &s, err
}

// ListSteps returns checkpoints in execution order.
func (r *Registry) ListSteps(taskID string) ([]Step, error) {
	rows, err := r.db.Query(`SELECT task_id,step_name,seq,input_digest,output_summary,output_ref,error_text,token_used,created_at
		FROM task_steps WHERE task_id=? ORDER BY seq ASC, step_name ASC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Step
	for rows.Next() {
		var s Step
		if err := rows.Scan(&s.TaskID, &s.StepName, &s.Seq, &s.InputDigest, &s.OutputSummary,
			&s.OutputRef, &s.ErrorText, &s.TokenUsed, &s.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// AddInbox appends one protocol event. A duplicate dedupe key is a no-op
// (inserted=false) — at-least-once producers stay exactly-once in effect.
func (r *Registry) AddInbox(ev InboxEvent) (inserted bool, err error) {
	if ev.Status == "" {
		ev.Status = "pending"
	}
	ev.CreatedAt = Now()
	res, err := r.db.Exec(`INSERT INTO inbox(account_id,chat_id,task_id,kind,payload_json,dedupe_key,status,created_at)
		VALUES(?,?,?,?,?,?,?,?)`,
		ev.AccountID, ev.ChatID, ev.TaskID, string(ev.Kind), ev.PayloadJSON,
		ev.DedupeKey, ev.Status, ev.CreatedAt)
	if err != nil {
		if ev.DedupeKey != "" && isUniqueErr(err) {
			return false, nil
		}
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// Emit records one protocol event for a task in the inbox.
func (r *Registry) Emit(t *Task, kind EventKind, dedupeKey string, data any) (bool, error) {
	return r.AddInbox(InboxEvent{
		AccountID: t.AccountID, ChatID: t.ChatID, TaskID: t.ID, Kind: kind,
		DedupeKey: dedupeKey, PayloadJSON: mustEnvelope(kind, t.ID, data),
	})
}

// PendingInbox returns unprocessed events oldest first (recovery replay).
func (r *Registry) PendingInbox(limit int) ([]InboxEvent, error) {
	if limit <= 0 {
		limit = 100
	}
	return r.queryInbox(`WHERE status='pending' ORDER BY id ASC LIMIT ?`, limit)
}

// InboxForTask returns every event recorded for a task, oldest first.
func (r *Registry) InboxForTask(taskID string, kinds ...EventKind) ([]InboxEvent, error) {
	q := `WHERE task_id=?`
	args := []any{taskID}
	if len(kinds) > 0 {
		ph := make([]string, len(kinds))
		for i, k := range kinds {
			ph[i] = "?"
			args = append(args, string(k))
		}
		q += ` AND kind IN (` + strings.Join(ph, ",") + `)`
	}
	q += ` ORDER BY id ASC`
	return r.queryInbox(q, args...)
}

func (r *Registry) queryInbox(where string, args ...any) ([]InboxEvent, error) {
	rows, err := r.db.Query(`SELECT id,account_id,chat_id,task_id,kind,payload_json,dedupe_key,status,created_at,processed_at
		FROM inbox `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []InboxEvent
	for rows.Next() {
		var ev InboxEvent
		var kind string
		if err := rows.Scan(&ev.ID, &ev.AccountID, &ev.ChatID, &ev.TaskID, &kind,
			&ev.PayloadJSON, &ev.DedupeKey, &ev.Status, &ev.CreatedAt, &ev.ProcessedAt); err != nil {
			return nil, err
		}
		ev.Kind = EventKind(kind)
		out = append(out, ev)
	}
	return out, rows.Err()
}

// MarkInboxProcessed stamps one event handled (idempotent).
func (r *Registry) MarkInboxProcessed(id int64) {
	_, _ = r.db.Exec(`UPDATE inbox SET status='processed', processed_at=?
		WHERE id=? AND status='pending'`, Now(), id)
}

// AddOutbox records a delivery intent before sending. Duplicate dedupe
// keys are no-ops.
func (r *Registry) AddOutbox(ev OutboxEvent) (bool, error) {
	if ev.Status == "" {
		ev.Status = "pending"
	}
	ev.CreatedAt = Now()
	res, err := r.db.Exec(`INSERT INTO outbox(account_id,chat_id,task_id,payload_json,dedupe_key,status,created_at)
		VALUES(?,?,?,?,?,?,?)`,
		ev.AccountID, ev.ChatID, ev.TaskID, ev.PayloadJSON, ev.DedupeKey, ev.Status, ev.CreatedAt)
	if err != nil {
		if ev.DedupeKey != "" && isUniqueErr(err) {
			return false, nil
		}
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// PendingOutbox returns unsent delivery intents oldest first.
func (r *Registry) PendingOutbox(limit int) ([]OutboxEvent, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := r.db.Query(`SELECT id,account_id,chat_id,task_id,payload_json,dedupe_key,status,created_at,sent_at
		FROM outbox WHERE status='pending' ORDER BY id ASC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxEvent
	for rows.Next() {
		var ev OutboxEvent
		if err := rows.Scan(&ev.ID, &ev.AccountID, &ev.ChatID, &ev.TaskID, &ev.PayloadJSON,
			&ev.DedupeKey, &ev.Status, &ev.CreatedAt, &ev.SentAt); err != nil {
			return nil, err
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// MarkOutboxSent stamps one delivery intent sent (idempotent).
func (r *Registry) MarkOutboxSent(id int64) {
	_, _ = r.db.Exec(`UPDATE outbox SET status='sent', sent_at=? WHERE id=? AND status='pending'`, Now(), id)
}

// MarkDelivered claims the single delivery slot for a task result:
// exactly one caller ever sees true.
func (r *Registry) MarkDelivered(taskID string) bool {
	res, err := r.db.Exec(`UPDATE agent_tasks SET delivered_at=?, updated_at=?
		WHERE id=? AND delivered_at=''`, Now(), Now(), taskID)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// Signal records an incoming event for a task and wakes it when parked:
// waiting_* -> queued (signal 喚醒, no goroutine was held meanwhile).
// Steer/answer payloads stay in the inbox for the resumed run to read.
func (r *Registry) Signal(taskID string, kind EventKind, dedupeKey string, data any) (*Task, error) {
	t, err := r.GetTask(taskID)
	if err != nil {
		return nil, err
	}
	if _, err := r.Emit(t, kind, dedupeKey, data); err != nil {
		return nil, err
	}
	if t.Status.Waiting() {
		return r.Transition(taskID, StatusQueued, TransitionOpts{Detail: "signal:" + string(kind)})
	}
	return t, nil
}

// RequestCancel records a cancel event. Queued/waiting/paused tasks cancel
// immediately; a running task gets cancel_requested set so its executor
// can checkpoint at the next step boundary before transitioning.
func (r *Registry) RequestCancel(taskID, reason string) (*Task, error) {
	t, err := r.GetTask(taskID)
	if err != nil {
		return nil, err
	}
	if t.Status.Terminal() {
		return t, nil
	}
	_, _ = r.Emit(t, EventCancel, "", map[string]any{"reason": reason})
	if t.Status == StatusRunning {
		_, err := r.db.Exec(`UPDATE agent_tasks SET cancel_requested=1, updated_at=? WHERE id=?`, Now(), taskID)
		if err != nil {
			return nil, err
		}
		return r.GetTask(taskID)
	}
	return r.Transition(taskID, StatusCancelled, TransitionOpts{
		ErrorClass: "permanent", ErrorText: reason, Detail: "cancel:" + reason,
	})
}

// Resume requeues a paused/failed task (attempts reset is the caller's
// choice via extraAttempts).
func (r *Registry) Resume(taskID string, extraAttempts int) (*Task, error) {
	if extraAttempts > 0 {
		_, _ = r.db.Exec(`UPDATE agent_tasks SET max_attempts=max_attempts+? WHERE id=?`, extraAttempts, taskID)
	}
	return r.Transition(taskID, StatusQueued, TransitionOpts{Detail: "resume"})
}

// Recovery is the startup scan result (§5.3 崩潰恢復).
type Recovery struct {
	ExpiredRunning []*Task // lease expired: claimable again (checkpoint resume)
	Queued         []*Task
	Paused         []*Task // includes tasks this scan parked
	WaitingOverdue []*Task // waiting past wake_at deadline, parked by this scan
	PendingInbox   []InboxEvent
	PendingOutbox  []OutboxEvent
}

// Recover scans for work left by a previous process: expired running
// leases become claimable, poison tasks (attempts exhausted) and overdue
// waiting tasks park in paused, and unprocessed inbox/outbox rows are
// returned for replay. It never deletes anything.
func (r *Registry) Recover() (*Recovery, error) {
	now := Now()
	rec := &Recovery{}
	// Poison / overdue parking first so the lists below are post-scan.
	rows, err := r.db.Query(`SELECT `+taskCols+` FROM agent_tasks WHERE
		(status='running' AND lease_until<>'' AND lease_until<=? AND attempts>=max_attempts)
		OR (status IN ('waiting_input','waiting_approval') AND wake_at<>'' AND wake_at<=?)`, now, now)
	if err != nil {
		return nil, err
	}
	var park []*Task
	for rows.Next() {
		t, serr := scanTask(rows)
		if serr != nil {
			rows.Close()
			return nil, serr
		}
		park = append(park, t)
	}
	rows.Close()
	for _, t := range park {
		reason := "waiting deadline exceeded"
		if t.Status == StatusRunning {
			reason = "attempts exhausted after crash/restart"
		}
		if _, terr := r.Transition(t.ID, StatusPaused, TransitionOpts{
			ErrorClass: "transient", ErrorText: reason, Detail: "recovery:" + reason,
		}); terr == nil {
			if t.Status.Waiting() {
				rec.WaitingOverdue = append(rec.WaitingOverdue, t)
			}
			_, _ = r.Emit(t, EventFailure, "recovery-paused:"+t.ID+":"+t.UpdatedAt,
				map[string]any{"error_class": "transient", "error": reason, "suggestion": "resume"})
		}
	}
	list := func(where string, args ...any) ([]*Task, error) {
		rows, err := r.db.Query(`SELECT `+taskCols+` FROM agent_tasks WHERE `+where+` ORDER BY created_at ASC`, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []*Task
		for rows.Next() {
			t, err := scanTask(rows)
			if err != nil {
				return nil, err
			}
			out = append(out, t)
		}
		return out, rows.Err()
	}
	if rec.ExpiredRunning, err = list(`status='running' AND lease_until<>'' AND lease_until<=?`, now); err != nil {
		return nil, err
	}
	if rec.Queued, err = list(`status='queued'`); err != nil {
		return nil, err
	}
	if rec.Paused, err = list(`status='paused'`); err != nil {
		return nil, err
	}
	if rec.PendingInbox, err = r.PendingInbox(200); err != nil {
		return nil, err
	}
	if rec.PendingOutbox, err = r.PendingOutbox(200); err != nil {
		return nil, err
	}
	return rec, nil
}
