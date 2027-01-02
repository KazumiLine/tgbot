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
 updated_at TEXT NOT NULL DEFAULT '',
 progress_at TEXT NOT NULL DEFAULT '',
 iter_used INTEGER NOT NULL DEFAULT 0,
 token_used_cursor INTEGER NOT NULL DEFAULT 0,
 token_used_utility INTEGER NOT NULL DEFAULT 0);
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
-- Daily token ledger (audit M13): every AddTokenUsed lands here with
-- its Asia/Taipei day + category so account daily budgets and the
-- foreground reserve are real accounting, not per-task sums.
CREATE TABLE IF NOT EXISTS dispatch_token_ledger(
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 account_id TEXT NOT NULL DEFAULT '',
 task_id TEXT NOT NULL DEFAULT '',
 category TEXT NOT NULL DEFAULT 'main',
 tokens INTEGER NOT NULL DEFAULT 0,
 day TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_token_ledger_day ON dispatch_token_ledger(account_id, day);
-- Digest claim with lease (audit L6): claim -> send -> mark sent;
-- a crashed claim expires and may be reclaimed instead of losing
-- the day's digest.
CREATE TABLE IF NOT EXISTS dispatch_digest_claims(
 account_id TEXT NOT NULL,
 date TEXT NOT NULL,
 claim_token TEXT NOT NULL DEFAULT '',
 claimed_at TEXT NOT NULL DEFAULT '',
 sent_at TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(account_id, date));
`

// Registry is the durable task store over the shared SQLite database.
type Registry struct {
	db *sql.DB
	// nowFn overrides the clock (tests inject a fake clock so stale/
	// lease sequences run through production paths without backdating
	// rows by hand).
	nowFn func() time.Time
}

// SetClock injects the registry clock (tests only; nil restores real time).
func (r *Registry) SetClock(fn func() time.Time) { r.nowFn = fn }

func (r *Registry) now() time.Time {
	if r.nowFn != nil {
		return r.nowFn()
	}
	return time.Now()
}

func (r *Registry) nowStr() string { return r.now().UTC().Format(time.RFC3339) }

func (r *Registry) nowPlusStr(d time.Duration) string {
	return r.now().UTC().Add(d).Format(time.RFC3339)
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

// EnsureSchema creates the dispatch tables if missing and migrates
// pre-existing databases: columns added after the first release
// (progress_at, iter_used, categorized token counters) are ALTERed
// in when absent, so an old DB upgrades in place.
func (r *Registry) EnsureSchema() error {
	if _, err := r.db.Exec(schema); err != nil {
		return fmt.Errorf("dispatch migrate: %w", err)
	}
	// Authorization-semantics tables (policy/mandate/decision/
	// subscription, authz.go). IF NOT EXISTS throughout, so old
	// databases upgrade in place.
	if err := r.ensureAuthzSchema(); err != nil {
		return fmt.Errorf("dispatch migrate authz: %w", err)
	}
	cols, err := r.tableColumns("agent_tasks")
	if err != nil {
		return fmt.Errorf("dispatch migrate: %w", err)
	}
	for col, ddl := range map[string]string{
		"progress_at":        `ALTER TABLE agent_tasks ADD COLUMN progress_at TEXT NOT NULL DEFAULT ''`,
		"iter_used":          `ALTER TABLE agent_tasks ADD COLUMN iter_used INTEGER NOT NULL DEFAULT 0`,
		"token_used_cursor":  `ALTER TABLE agent_tasks ADD COLUMN token_used_cursor INTEGER NOT NULL DEFAULT 0`,
		"token_used_utility": `ALTER TABLE agent_tasks ADD COLUMN token_used_utility INTEGER NOT NULL DEFAULT 0`,
	} {
		if !cols[col] {
			if _, err := r.db.Exec(ddl); err != nil {
				return fmt.Errorf("dispatch migrate %s: %w", col, err)
			}
		}
	}
	return nil
}

func (r *Registry) tableColumns(table string) (map[string]bool, error) {
	rows, err := r.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, typ string
		var notNull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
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

const taskCols = `id,parent_task_id,parent_job_id,job_id,account_id,chat_id,chat_type,sender_id,sender_name,initiator,kind,status,version,title,brief_json,context_pack_json,tool_allowlist_json,read_only,full_access,depth,priority,model_profile_id,token_budget,token_used,iter_budget,result_summary,result_ref,error_class,error_text,progress_note,lease_owner,lease_until,attempts,max_attempts,cancel_requested,wake_at,deadline_at,delivered_at,delivery_mode,idempotency_key,created_at,started_at,finished_at,updated_at,progress_at,iter_used,token_used_cursor,token_used_utility`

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
		&t.CreatedAt, &t.StartedAt, &t.FinishedAt, &t.UpdatedAt,
		&t.ProgressAt, &t.IterUsed, &t.TokenUsedCursor, &t.TokenUsedUtility)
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
	// Parent-plan producer (audit M3): derive the recitation digest
	// from the parent row when the foreground did not supply one.
	if t.Brief.ParentPlan == "" && t.ParentTaskID != "" {
		if parent, perr := r.GetTask(t.ParentTaskID); perr == nil {
			plan := "parent 任務「" + parent.Title + "」目標：" + TruncateRunes(parent.Brief.Goal, 300)
			if parent.ProgressNote != "" {
				plan += "；parent 進度：" + TruncateRunes(parent.ProgressNote, 200)
			}
			t.Brief.ParentPlan = plan
		}
	}
	// Deadline: only a parseable brief deadline becomes deadline_at
	// (heartbeat compares it lexicographically); free text stays in
	// the brief for the model but never drives scheduling (L2).
	if t.DeadlineAt == "" && t.Brief.Deadline != "" {
		if dl, ok := ParseDeadline(t.Brief.Deadline); ok {
			t.DeadlineAt = dl.UTC().Format(time.RFC3339)
		}
	}
	if t.IterBudget == 0 && t.Brief.IterBudget != 0 {
		t.IterBudget = t.Brief.IterBudget
	}
	now := r.nowStr()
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
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO NOTHING`,
		t.ID, t.ParentTaskID, t.ParentJobID, t.JobID, t.AccountID, t.ChatID, t.ChatType,
		t.SenderID, t.SenderName, t.Initiator, string(t.Kind), string(t.Status), t.Version,
		t.Title, string(briefJSON), packJSON, string(allowJSON), boolInt(t.ReadOnly),
		boolInt(t.FullAccess), t.Depth, t.Priority, t.ModelProfileID, t.TokenBudget,
		t.TokenUsed, t.IterBudget, t.ResultSummary, t.ResultRef, t.ErrorClass, t.ErrorText,
		t.ProgressNote, t.LeaseOwner, t.LeaseUntil, t.Attempts, t.MaxAttempts,
		boolInt(t.CancelRequested), t.WakeAt, t.DeadlineAt, t.DeliveredAt, t.DeliveryMode,
		t.IdempotencyKey, t.CreatedAt, t.StartedAt, t.FinishedAt, t.UpdatedAt,
		t.ProgressAt, t.IterUsed, t.TokenUsedCursor, t.TokenUsedUtility)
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
	// Emit enriches it with the §5.2 design fields (brief summary,
	// pack ref, allowlist, deadline, budgets).
	_, _ = r.Emit(t, EventDispatch, "dispatch:"+t.ID, nil)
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
		// Never store a bare "{}" (audit L7): fall back to a minimal
		// but valid envelope so consumers can always ParseEnvelope.
		return fmt.Sprintf(`{"v":%d,"kind":%q,"task_id":%q,"at":%q}`,
			PayloadVersion, string(kind), taskID, Now())
	}
	return raw
}

// DeliverNoticeEnvelope builds the legal envelope payload for a
// delivery-notice inbox row (audit L7: pipeline previously stored
// "{}"). Pipeline should use this instead of a literal.
func DeliverNoticeEnvelope(t *Task) string {
	return mustEnvelope(EventProgress, t.ID, map[string]any{
		"deliver_notice": true, "status": string(t.Status), "version": t.Version,
		"note": TruncateRunes(t.ProgressNote, ProgressNoteMaxRunes),
	})
}

func (r *Registry) logEvent(taskID string, from, to Status, kind, detail string) {
	_, _ = r.db.Exec(`INSERT INTO task_events(task_id,from_status,to_status,kind,detail,created_at)
		VALUES(?,?,?,?,?,?)`, taskID, string(from), string(to), kind, TruncateRunes(detail, 500), r.nowStr())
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
		WHERE status='running' AND lease_until>?`, r.nowStr()).Scan(&n)
	return n
}

// claimTx claims one task inside a transaction so the concurrency
// cap check and the lease write are atomic against other claimants.
// With taskID empty it claims the oldest claimable task that the
// slot rule admits. Returns the claimed task (fresh lease owner)
// or nil.
//
// Slot rule (authz.go CanClaimSlot): non-human work (heartbeat /
// routine patrols, subagent-nested, unknown initiator) may occupy
// at most capN-1 slots — one slot is reserved so a human message
// can always start/resume work. ClaimNext therefore skips a queued
// background task that would take the reserved slot and claims a
// later human task instead; FIFO order is otherwise preserved.
func (r *Registry) claimTx(taskID string, capN int, leaseDur time.Duration) (*Task, error) {
	tx, err := r.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`SELECT 1 FROM agent_tasks LIMIT 1`); err != nil {
		return nil, err
	}
	now := r.nowStr()
	capN = ClampConcurrency(capN)
	claimable := func(t *Task) bool {
		return ((t.Status == StatusQueued && (t.WakeAt == "" || t.WakeAt <= now)) ||
			(t.Status == StatusRunning && t.LeaseUntil != "" && t.LeaseUntil <= now)) &&
			t.Attempts < t.MaxAttempts
	}
	var candidates []*Task
	if taskID != "" {
		cur, err := scanTask(tx.QueryRow(`SELECT `+taskCols+` FROM agent_tasks WHERE id=?`, taskID))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, err
		}
		candidates = []*Task{cur}
	} else {
		// Claimable: queued whose wake_at arrived, or running with
		// an expired lease (crashed executor), attempts permitting.
		rows, err := tx.Query(`SELECT `+taskCols+` FROM agent_tasks WHERE
			(status='queued' AND (wake_at='' OR wake_at<=?) AND attempts<max_attempts)
			OR (status='running' AND lease_until<>'' AND lease_until<=? AND attempts<max_attempts)
			ORDER BY priority DESC, created_at ASC, id ASC LIMIT 50`, now, now)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			t, serr := scanTask(rows)
			if serr != nil {
				rows.Close()
				return nil, serr
			}
			candidates = append(candidates, t)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		// The reserved slot must find a human task even when >50
		// background tasks queue ahead of it.
		human, herr := scanTask(tx.QueryRow(`SELECT `+taskCols+` FROM agent_tasks WHERE
			initiator IN ('operator','person') AND attempts<max_attempts
			AND ((status='queued' AND (wake_at='' OR wake_at<=?))
				OR (status='running' AND lease_until<>'' AND lease_until<=?))
			ORDER BY priority DESC, created_at ASC, id ASC LIMIT 1`, now, now))
		if herr == nil {
			seen := false
			for _, c := range candidates {
				if c.ID == human.ID {
					seen = true
					break
				}
			}
			if !seen {
				candidates = append(candidates, human)
			}
		} else if !errors.Is(herr, sql.ErrNoRows) {
			return nil, herr
		}
	}
	// Concurrency cap applies to expired-lease reclaim too (audit
	// M12: reclaim previously bypassed the cap and could reach
	// cap+1 running). Queued/expired candidates hold no valid lease,
	// so they are never in the active count; capN is hard-clamped
	// (audit M14).
	var active, activeNonHuman int
	if err := tx.QueryRow(`SELECT COUNT(*),
		COALESCE(SUM(CASE WHEN initiator IN ('operator','person') THEN 0 ELSE 1 END),0)
		FROM agent_tasks WHERE status='running' AND lease_until>?`, now).
		Scan(&active, &activeNonHuman); err != nil {
		return nil, err
	}
	// Is a human task waiting to claim? Only consulted by the cap=1
	// starvation guard in CanClaimSlot.
	humanWaiting := false
	for _, c := range candidates {
		if claimable(c) && IsHumanInitiator(c.Initiator) {
			humanWaiting = true
			break
		}
	}
	if !humanWaiting && taskID != "" {
		var n int
		_ = tx.QueryRow(`SELECT COUNT(*) FROM agent_tasks WHERE id<>?
			AND initiator IN ('operator','person') AND attempts<max_attempts
			AND ((status='queued' AND (wake_at='' OR wake_at<=?))
				OR (status='running' AND lease_until<>'' AND lease_until<=?))`,
			taskID, now, now).Scan(&n)
		humanWaiting = n > 0
	}
	var cur *Task
	for _, c := range candidates {
		if !claimable(c) {
			continue
		}
		waiting := humanWaiting && !IsHumanInitiator(c.Initiator)
		if ok, _ := CanClaimSlot(c.Initiator, active, activeNonHuman, capN, waiting); ok {
			cur = c
			break
		}
	}
	if cur == nil {
		return nil, nil
	}
	owner := NewLeaseOwner()
	until := r.nowPlusStr(leaseDur)
	res, err := tx.Exec(`UPDATE agent_tasks SET status='running', lease_owner=?, lease_until=?,
		attempts=attempts+1, version=version+1, cancel_requested=0, delivered_at='',
		started_at=CASE WHEN started_at='' THEN ? ELSE started_at END, updated_at=?,
		progress_at=?
		WHERE id=? AND version=?`, owner, until, now, now, now, cur.ID, cur.Version)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, nil // lost the optimistic-lock race
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return r.GetTask(cur.ID)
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

// RenewLease extends the lease (heartbeat) and optionally records
// progress. A bare renewal touches ONLY lease_until: it must not
// refresh updated_at/progress_at, or stale detection (progress_at
// based) would never fire for a wedged-but-renewing executor
// (audit M1). A non-empty progress note is real progress and stamps
// progress_at. A fenced owner gets ErrFenced and must stop.
func (r *Registry) RenewLease(taskID, owner string, leaseDur time.Duration, progress string) error {
	progress = TruncateRunes(progress, ProgressNoteMaxRunes)
	now := r.nowStr()
	res, err := r.db.Exec(`UPDATE agent_tasks SET lease_until=?,
		progress_note=CASE WHEN ?<>'' THEN ? ELSE progress_note END,
		progress_at=CASE WHEN ?<>'' THEN ? ELSE progress_at END,
		updated_at=CASE WHEN ?<>'' THEN ? ELSE updated_at END
		WHERE id=? AND lease_owner=? AND status='running'`,
		r.nowPlusStr(leaseDur), progress, progress, progress, now, progress, now, taskID, owner)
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
		WHERE id=? AND lease_owner=?`, r.nowStr(), taskID, owner)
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
	now := r.nowStr()
	finished := cur.FinishedAt
	if to.Terminal() {
		finished = now
	}
	// Waiting tasks always get a real wake_at (audit L2): a missing
	// or free-text/unparseable deadline falls back to now+24h so
	// heartbeat can park it instead of waiting forever. The brief
	// deadline is consulted when opts carries none.
	wakeAt := opts.WakeAt
	if to.Waiting() {
		deadline := wakeAt
		if deadline == "" {
			deadline = cur.Brief.Deadline
		}
		wakeAt = WaitingWakeAt(deadline, r.now())
	}
	clearLease := to.Terminal() || to.Waiting() || to == StatusPaused || to == StatusQueued
	q := `UPDATE agent_tasks SET status=?, version=version+1, updated_at=?, finished_at=?,
		result_summary=CASE WHEN ?<>'' THEN ? ELSE result_summary END,
		result_ref=CASE WHEN ?<>'' THEN ? ELSE result_ref END,
		error_class=CASE WHEN ?<>'' THEN ? ELSE error_class END,
		error_text=CASE WHEN ?<>'' THEN ? ELSE error_text END,
		progress_note=CASE WHEN ?<>'' THEN ? ELSE progress_note END,
		progress_at=CASE WHEN ?<>'' THEN ? ELSE progress_at END,
		wake_at=?`
	args := []any{string(to), now, finished,
		opts.ResultSummary, opts.ResultSummary, opts.ResultRef, opts.ResultRef,
		opts.ErrorClass, opts.ErrorClass, opts.ErrorText, opts.ErrorText,
		opts.ProgressNote, opts.ProgressNote, opts.ProgressNote, now, wakeAt}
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

// ParkTask parks a running task in waiting_input/waiting_approval
// fenced to its lease owner (audit M12). This is the entry point
// question/approval tools must use; an unfenced Transition from a
// stale executor could otherwise park a reclaimed task. opts.WakeAt
// may be empty/free-text: Transition substitutes the 24h default.
func (r *Registry) ParkTask(taskID, owner string, to Status, opts TransitionOpts) (*Task, error) {
	if !to.Waiting() {
		return nil, fmt.Errorf("dispatch: ParkTask target must be waiting_*, got %s", to)
	}
	if owner == "" {
		return nil, ErrFenced
	}
	opts.LeaseOwner = owner
	return r.Transition(taskID, to, opts)
}

// fenceClause builds the owner condition for executor writes. With
// an owner, the write is fenced to that lease holder. Without one
// (legacy wrapper callers), the write is allowed only when the task
// is NOT running under a lease — the wrapper must not remain a
// fencing hole (audit M12).
func fenceClause(owner string) (string, []any) {
	if owner != "" {
		return ` AND lease_owner=? AND status='running'`, []any{owner}
	}
	return ` AND NOT (status='running' AND lease_owner<>'')`, nil
}

// UpdateProgress stamps a progress note (and progress_at) without a
// state change. This is the clean progress interface pipeline
// executors call per step/iter (via ExecEnv.Progress).
func (r *Registry) UpdateProgress(taskID, owner, note string) error {
	note = TruncateRunes(note, ProgressNoteMaxRunes)
	now := r.nowStr()
	fence, fargs := fenceClause(owner)
	q := `UPDATE agent_tasks SET progress_note=?, progress_at=?, updated_at=? WHERE id=?` + fence
	args := append([]any{note, now, now, taskID}, fargs...)
	res, err := r.db.Exec(q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrFenced
	}
	return nil
}

// Token categories for AddTokenUsedCategory (audit M13: cursor and
// utility spend count against the same budgets as main-loop spend).
const (
	TokenCategoryMain    = "main"
	TokenCategoryCursor  = "cursor"
	TokenCategoryUtility = "utility"
)

// AddTokenUsed accumulates main-loop token spend; see
// AddTokenUsedCategory.
func (r *Registry) AddTokenUsed(taskID, owner string, n int64) (int64, error) {
	return r.AddTokenUsedCategory(taskID, owner, TokenCategoryMain, n)
}

// AddTokenUsedCategory is the single entry point for recording token
// spend: it bumps the task total (plus the cursor/utility subset
// counter) and appends a dated ledger row for account daily-budget
// accounting. Returns the new task total. Fenced to the lease owner
// (ownerless writes are refused while a lease is held).
func (r *Registry) AddTokenUsedCategory(taskID, owner, category string, n int64) (int64, error) {
	if n <= 0 {
		t, err := r.GetTask(taskID)
		if err != nil {
			return 0, err
		}
		return t.TokenUsed, nil
	}
	switch category {
	case TokenCategoryCursor, TokenCategoryUtility:
	default:
		category = TokenCategoryMain
	}
	extra := ""
	if category == TokenCategoryCursor {
		extra = `, token_used_cursor=token_used_cursor+?`
	} else if category == TokenCategoryUtility {
		extra = `, token_used_utility=token_used_utility+?`
	}
	fence, fargs := fenceClause(owner)
	q := `UPDATE agent_tasks SET token_used=token_used+?` + extra + `, updated_at=? WHERE id=?` + fence
	args := []any{n}
	if extra != "" {
		args = append(args, n)
	}
	args = append(args, r.nowStr(), taskID)
	args = append(args, fargs...)
	res, err := r.db.Exec(q, args...)
	if err != nil {
		return 0, err
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		return 0, ErrFenced
	}
	t, err := r.GetTask(taskID)
	if err != nil {
		return 0, err
	}
	_, _ = r.db.Exec(`INSERT INTO dispatch_token_ledger(account_id,task_id,category,tokens,day,created_at)
		VALUES(?,?,?,?,?,?)`, t.AccountID, taskID, category, n,
		ProactiveDate(r.now()), r.nowStr())
	return t.TokenUsed, nil
}

// AccountDailyTokenUsed sums the ledger for one account on one
// Asia/Taipei date (empty date = today per the registry clock).
func (r *Registry) AccountDailyTokenUsed(accountID, date string) int64 {
	if date == "" {
		date = ProactiveDate(r.now())
	}
	var n int64
	_ = r.db.QueryRow(`SELECT COALESCE(SUM(tokens),0) FROM dispatch_token_ledger
		WHERE account_id=? AND day=?`, accountID, date).Scan(&n)
	return n
}

// TreeTokenUsed sums token_used over a task and all its descendants
// (parent_task_id tree) — the whole-tree shared budget gauge (§6.2).
func (r *Registry) TreeTokenUsed(rootTaskID string) int64 {
	var n int64
	_ = r.db.QueryRow(`WITH RECURSIVE tree(id) AS (
		SELECT id FROM agent_tasks WHERE id=?
		UNION ALL
		SELECT t.id FROM agent_tasks t JOIN tree ON t.parent_task_id=tree.id)
		SELECT COALESCE(SUM(token_used),0) FROM agent_tasks WHERE id IN (SELECT id FROM tree)`,
		rootTaskID).Scan(&n)
	return n
}

// StepTokenUsed sums checkpoint-recorded step tokens for a task
// (cross-check against token_used; steps carry their own counts).
func (r *Registry) StepTokenUsed(taskID string) int64 {
	var n int64
	_ = r.db.QueryRow(`SELECT COALESCE(SUM(token_used),0) FROM task_steps WHERE task_id=?`,
		taskID).Scan(&n)
	return n
}

// RecordIteration increments iter_used (fenced) and reports whether
// the iter budget is now exceeded. Pipeline calls this (via
// ExecEnv.PreIterCheck) BEFORE each model iteration so an over-iter
// task pauses instead of burning another call (audit M13).
func (r *Registry) RecordIteration(taskID, owner string) (iterUsed int, exceeded bool, err error) {
	fence, fargs := fenceClause(owner)
	res, err := r.db.Exec(`UPDATE agent_tasks SET iter_used=iter_used+1, updated_at=? WHERE id=?`+fence,
		append([]any{r.nowStr(), taskID}, fargs...)...)
	if err != nil {
		return 0, false, err
	}
	if rows, _ := res.RowsAffected(); rows == 0 {
		return 0, false, ErrFenced
	}
	t, err := r.GetTask(taskID)
	if err != nil {
		return 0, false, err
	}
	return t.IterUsed, t.IterBudget > 0 && t.IterUsed > t.IterBudget, nil
}

// BudgetCheck is the pre-iteration budget verdict.
type BudgetCheck struct {
	OK         bool
	Reason     string // token_budget|iter_budget|tree_budget
	TokenUsed  int64
	IterUsed   int
	TreeUsed   int64
	TreeBudget int64
}

// CheckBudgetPreIter decides whether another iteration may start:
// per-task token budget, iter budget, and (when treeBudget>0) the
// whole-tree shared budget rooted at rootTaskID (empty = the task
// itself). Pure read; call before spending, not after.
func (r *Registry) CheckBudgetPreIter(t *Task, rootTaskID string, treeBudget int64) BudgetCheck {
	chk := BudgetCheck{OK: true, TokenUsed: t.TokenUsed, IterUsed: t.IterUsed, TreeBudget: treeBudget}
	if t.TokenBudget > 0 && t.TokenUsed >= t.TokenBudget {
		chk.OK, chk.Reason = false, "token_budget"
		return chk
	}
	if t.IterBudget > 0 && t.IterUsed >= t.IterBudget {
		chk.OK, chk.Reason = false, "iter_budget"
		return chk
	}
	if treeBudget > 0 {
		root := rootTaskID
		if root == "" {
			root = t.ID
		}
		chk.TreeUsed = r.TreeTokenUsed(root)
		if chk.TreeUsed >= treeBudget {
			chk.OK, chk.Reason = false, "tree_budget"
		}
	}
	return chk
}

// SetJobID links the observability job row (agent_jobs) to the task.
func (r *Registry) SetJobID(taskID, jobID string) {
	_, _ = r.db.Exec(`UPDATE agent_tasks SET job_id=?, updated_at=? WHERE id=?`, jobID, r.nowStr(), taskID)
}

// SetContextPackOwned persists the assembled pack fenced to the
// lease owner (audit M12). Executor callers must use this with
// env.Owner.
func (r *Registry) SetContextPackOwned(taskID, owner string, pack *ContextPack) error {
	raw, err := json.Marshal(pack)
	if err != nil {
		return err
	}
	fence, fargs := fenceClause(owner)
	res, err := r.db.Exec(`UPDATE agent_tasks SET context_pack_json=?, updated_at=? WHERE id=?`+fence,
		append([]any{string(raw), r.nowStr(), taskID}, fargs...)...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrFenced
	}
	return nil
}

// SetContextPack is the legacy ownerless wrapper. It refuses to
// write while the task is running under a lease (that would be a
// fencing hole); running executors must call SetContextPackOwned.
func (r *Registry) SetContextPack(taskID string, pack *ContextPack) error {
	return r.SetContextPackOwned(taskID, "", pack)
}

// CheckpointStep records one completed step. Re-checkpointing the same
// semantic step name is a no-op returning the existing row (existed=true):
// a completed step is never re-executed or overwritten. When owner is set
// the write is fenced to the current lease holder.
func (r *Registry) CheckpointStep(taskID, owner string, step Step) (stored *Step, existed bool, err error) {
	step.TaskID = taskID
	step.CreatedAt = r.nowStr()
	step.OutputSummary = TruncateRunes(step.OutputSummary, StepSummaryMaxRunes)
	// Owner check and insert are one statement (audit M12): the
	// conditional INSERT only lands while the caller still holds
	// the lease, so a reclaim between check and insert cannot let a
	// stale executor write. seq is computed inside the same insert.
	// Ownerless calls are refused while a lease is held.
	cond := `EXISTS (SELECT 1 FROM agent_tasks WHERE id=? AND NOT (status='running' AND lease_owner<>''))`
	condArgs := []any{taskID}
	if owner != "" {
		cond = `EXISTS (SELECT 1 FROM agent_tasks WHERE id=? AND lease_owner=? AND status='running')`
		condArgs = []any{taskID, owner}
	}
	args := []any{taskID, step.StepName, taskID, step.InputDigest,
		step.OutputSummary, step.OutputRef, step.ErrorText, step.TokenUsed, step.CreatedAt}
	args = append(args, condArgs...)
	res, err := r.db.Exec(`INSERT INTO task_steps(task_id,step_name,seq,input_digest,output_summary,output_ref,error_text,token_used,created_at)
		SELECT ?,?,(SELECT COALESCE(MAX(seq),0)+1 FROM task_steps WHERE task_id=?),?,?,?,?,?,?
		WHERE `+cond+`
		ON CONFLICT(task_id,step_name) DO NOTHING`, args...)
	if err != nil {
		return nil, false, err
	}
	inserted, _ := res.RowsAffected()
	if inserted == 0 {
		// Either the step already exists (idempotent replay) or the
		// caller is fenced. An existing step returns as-is only to
		// a caller that could have written it: verify fencing first
		// when an owner was supplied.
		if owner != "" {
			cur, gerr := r.GetTask(taskID)
			if gerr != nil {
				return nil, false, gerr
			}
			if cur.Status != StatusRunning || cur.LeaseOwner != owner {
				return nil, false, ErrFenced
			}
		}
		existing, gerr := r.GetStep(taskID, step.StepName)
		if gerr != nil {
			return nil, false, ErrFenced
		}
		r.touchProgress(taskID, owner)
		return existing, true, nil
	}
	// A checkpoint is real progress (audit M1).
	r.touchProgress(taskID, owner)
	stored, err = r.GetStep(taskID, step.StepName)
	if err != nil {
		return nil, false, err
	}
	return stored, false, nil
}

// touchProgress stamps progress_at for a fenced executor write.
func (r *Registry) touchProgress(taskID, owner string) {
	now := r.nowStr()
	if owner != "" {
		_, _ = r.db.Exec(`UPDATE agent_tasks SET progress_at=?, updated_at=?
			WHERE id=? AND lease_owner=? AND status='running'`, now, now, taskID, owner)
		return
	}
	_, _ = r.db.Exec(`UPDATE agent_tasks SET progress_at=?, updated_at=? WHERE id=?
		AND NOT (status='running' AND lease_owner<>'')`, now, now, taskID)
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
	// A bare "{}"/empty payload becomes a legal envelope (audit L7)
	// so every stored row parses with ParseEnvelope.
	if (ev.PayloadJSON == "" || ev.PayloadJSON == "{}") && ValidEventKind(ev.Kind) {
		ev.PayloadJSON = mustEnvelope(ev.Kind, ev.TaskID, nil)
	}
	ev.CreatedAt = r.nowStr()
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

// Emit records one protocol event for a task in the inbox. Missing
// §5.2 design fields are filled from the fresh task row (audit M9),
// so partial producer maps still land complete v2 payloads: dispatch
// gets brief summary/pack ref/allowlist/deadline, progress the
// current token/iter counts (never a stale snapshot), question and
// approval the waiting deadline, handoff structured proposal ids,
// failure the completed-step list.
func (r *Registry) Emit(t *Task, kind EventKind, dedupeKey string, data any) (bool, error) {
	return r.AddInbox(InboxEvent{
		AccountID: t.AccountID, ChatID: t.ChatID, TaskID: t.ID, Kind: kind,
		DedupeKey:   dedupeKey,
		PayloadJSON: mustEnvelope(kind, t.ID, r.enrichEventData(t, kind, data)),
	})
}

func (r *Registry) enrichEventData(t *Task, kind EventKind, data any) map[string]any {
	out := map[string]any{}
	if data != nil {
		if raw, err := json.Marshal(data); err == nil {
			_ = json.Unmarshal(raw, &out)
		}
	}
	// Fresh row: token/iter/wake values must be current, not the
	// caller's possibly stale snapshot.
	cur := t
	if fresh, err := r.GetTask(t.ID); err == nil {
		cur = fresh
	}
	set := func(k string, v any) {
		if _, ok := out[k]; !ok {
			out[k] = v
		}
	}
	switch kind {
	case EventDispatch:
		set("title", cur.Title)
		set("kind", string(cur.Kind))
		set("depth", cur.Depth)
		set("brief_summary", TruncateRunes(cur.Brief.Goal, 300))
		set("goal", cur.Brief.Goal)
		set("done_criteria", cur.Brief.DoneCriteria)
		set("output_format", cur.Brief.OutputFormat)
		if cur.ContextPack != nil {
			set("context_pack_ref", fmt.Sprintf("task:%s:pack:v%d:%dtok",
				cur.ID, cur.ContextPack.Version, cur.ContextPack.EstTokens))
		} else {
			set("context_pack_ref", "task:"+cur.ID+":pack:pending")
		}
		allow := cur.ToolAllowlist
		if len(allow) == 0 {
			allow = cur.Brief.ToolAllowlist
		}
		set("tool_allowlist", allow)
		deadline := cur.DeadlineAt
		if deadline == "" {
			deadline = cur.Brief.Deadline
		}
		set("deadline", deadline)
		set("token_budget", cur.TokenBudget)
		set("iter_budget", cur.IterBudget)
		set("delivery_mode", cur.DeliveryMode)
	case EventProgress:
		out["token_used"] = cur.TokenUsed // always fresh (M9)
		out["iter_used"] = cur.IterUsed
		set("note", TruncateRunes(cur.ProgressNote, ProgressNoteMaxRunes))
	case EventQuestion:
		set("question", cur.ProgressNote)
		set("deadline", cur.WakeAt)
	case EventHandoff:
		set("result_summary", cur.ResultSummary)
		set("result_ref", cur.ResultRef)
		if _, ok := out["memory_proposal_ids"]; !ok {
			out["memory_proposal_ids"] = []string{}
		}
		out["token_used"] = cur.TokenUsed
		out["iter_used"] = cur.IterUsed
	case EventFailure:
		set("error_class", cur.ErrorClass)
		set("error", cur.ErrorText)
		if _, ok := out["completed_steps"]; !ok {
			steps, _ := r.ListSteps(cur.ID)
			names := make([]string, 0, len(steps))
			for _, s := range steps {
				names = append(names, s.StepName)
			}
			out["completed_steps"] = names
		}
		out["token_used"] = cur.TokenUsed
	case EventApprovalRequest:
		set("question", cur.ProgressNote)
		set("deadline", cur.WakeAt)
		if _, ok := out["action"]; !ok {
			action := ApprovalAction{Kind: "other", Summary: cur.ProgressNote}
			if id, ok := out["approval_id"].(string); ok {
				action.ApprovalID = id
				action.Kind = "approval"
			}
			out["action"] = action
		}
	}
	return out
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
		WHERE id=? AND status='pending'`, r.nowStr(), id)
}

// AddOutbox records a delivery intent before sending. Duplicate dedupe
// keys are no-ops.
func (r *Registry) AddOutbox(ev OutboxEvent) (bool, error) {
	if ev.Status == "" {
		ev.Status = "pending"
	}
	if ev.PayloadJSON == "" || ev.PayloadJSON == "{}" {
		kind := ev.Kind
		if !ValidEventKind(kind) {
			kind = EventHandoff
		}
		ev.PayloadJSON = mustEnvelope(kind, ev.TaskID, nil)
	}
	ev.CreatedAt = r.nowStr()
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
	_, _ = r.db.Exec(`UPDATE outbox SET status='sent', sent_at=? WHERE id=? AND status='pending'`, r.nowStr(), id)
}

// MarkDelivered claims the single delivery slot for a task result:
// exactly one caller ever sees true.
func (r *Registry) MarkDelivered(taskID string) bool {
	res, err := r.db.Exec(`UPDATE agent_tasks SET delivered_at=?, updated_at=?
		WHERE id=? AND delivered_at=''`, r.nowStr(), r.nowStr(), taskID)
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
		_, err := r.db.Exec(`UPDATE agent_tasks SET cancel_requested=1, updated_at=? WHERE id=?`, r.nowStr(), taskID)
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
// choice via extraAttempts). Already-queued is an idempotent no-op.
//
// Mandate revalidation (authz.go): a mandated task is re-checked
// before it may run again. This legacy entry point has no current
// admission input, so it enforces the policy half (accept_mode=off
// blocks every resume) and records that revocation/downgrade were
// not checked; callers that know the source's current standing
// should use ResumeWithAdmission. A standard legacy task with no
// mandate gets a conservative inferred mandate backfilled; a
// privileged (full_access/cursor) legacy task is blocked here —
// only ResumeWithAdmission under an operator-explicit admission
// may resume it, and no mandate is ever recorded for it.
// A blocked resume changes nothing: no attempts are granted and
// the status is untouched.
func (r *Registry) Resume(taskID string, extraAttempts int) (*Task, error) {
	return r.resume(taskID, extraAttempts, nil)
}

// ResumeWithAdmission is Resume with full mandate revalidation
// against the source's current standing (see RevalidateMandate):
// revoked authorization, strength downgrade, scope loss, or
// policy accept_mode=off block the resume with ErrResumeBlocked.
func (r *Registry) ResumeWithAdmission(taskID string, extraAttempts int, current AdmissionInput) (*Task, error) {
	return r.resume(taskID, extraAttempts, &current)
}

func (r *Registry) resume(taskID string, extraAttempts int, current *AdmissionInput) (*Task, error) {
	cur, err := r.GetTask(taskID)
	if err != nil {
		return nil, err
	}
	if err := r.revalidateForResume(taskID, current); err != nil {
		return nil, err
	}
	if extraAttempts > 0 {
		_, _ = r.db.Exec(`UPDATE agent_tasks SET max_attempts=max_attempts+? WHERE id=?`, extraAttempts, taskID)
	}
	if cur.Status == StatusQueued {
		return r.GetTask(taskID)
	}
	return r.Transition(taskID, StatusQueued, TransitionOpts{Detail: "resume"})
}

// AddTokenBudget raises a task's token/iter budgets (operator resume
// of a budget-paused task, audit M10/M13). Non-positive extras are
// ignored; returns the updated task.
func (r *Registry) AddTokenBudget(taskID string, extraTokens int64, extraIters int) (*Task, error) {
	if extraTokens < 0 {
		extraTokens = 0
	}
	if extraIters < 0 {
		extraIters = 0
	}
	if _, err := r.db.Exec(`UPDATE agent_tasks SET token_budget=token_budget+?,
		iter_budget=iter_budget+?, updated_at=? WHERE id=?`,
		extraTokens, extraIters, r.nowStr(), taskID); err != nil {
		return nil, err
	}
	return r.GetTask(taskID)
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
// returned for replay. It never deletes anything. It also backfills
// conservative inferred mandates for resumable legacy tasks that have
// none (authz.go BackfillLegacyMandates; privileged legacy tasks are
// skipped, never backfilled) — best-effort, since resume-time
// revalidation is the enforcement point.
func (r *Registry) Recover() (*Recovery, error) {
	now := r.nowStr()
	rec := &Recovery{}
	_, _, _ = r.BackfillLegacyMandates()
	// Poison / overdue parking first so the lists below are post-scan.
	// Legacy waiting rows with no wake_at park after the default
	// waiting deadline too (audit L2: never wait forever).
	waitCutoff := r.now().UTC().Add(-DefaultWaitingDeadline).Format(time.RFC3339)
	rows, err := r.db.Query(`SELECT `+taskCols+` FROM agent_tasks WHERE
		(status='running' AND lease_until<>'' AND lease_until<=? AND attempts>=max_attempts)
		OR (status IN ('waiting_input','waiting_approval') AND wake_at<>'' AND wake_at<=?)
		OR (status IN ('waiting_input','waiting_approval') AND wake_at='' AND updated_at<=?)`,
		now, now, waitCutoff)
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
