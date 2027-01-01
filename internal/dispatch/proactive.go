package dispatch

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Proactive layer (design §8/§10 Phase 3): heartbeat stops being
// purely reactive. Three deterministic mechanisms, all bounded so
// they cannot burn the free quota or spam the operator:
//
//  1. Stale-steer-first: a stale running task is steered ("report
//     progress") before the operator is notified; the operator
//     notice only fires if it is still stale another window later.
//  2. Watchlist patrols: operator-maintained watch items dispatch
//     read-only patrol tasks on an interval (initiator=heartbeat,
//     so the §7 patrol policy silences no-anomaly results), under
//     a per-account daily cap and a small per-patrol token budget.
//  3. Feed digest: one deterministic morning summary per account
//     per day, sent only when there is something to report.
//
// Everything here is pure functions + registry queries; pipeline
// owns sending/dispatching. No model calls anywhere in this file.

// WatchItem is one operator-maintained watchlist entry （關注事項）.
type WatchItem struct {
	ID            string `json:"id"`
	AccountID     string `json:"account_id"`
	ChatID        int64  `json:"chat_id"`
	Title         string `json:"title"`
	Prompt        string `json:"prompt"`
	IntervalHours int    `json:"interval_hours"`
	Enabled       bool   `json:"enabled"`
	LastRunAt     string `json:"last_run_at,omitempty"`
	LastTaskID    string `json:"last_task_id,omitempty"`
	CreatedAt     string `json:"created_at"`
}

// MinWatchIntervalHours floors patrol frequency: a watch item can
// never patrol more often than hourly, whatever the operator set.
const MinWatchIntervalHours = 1

// DefaultWatchIntervalHours applies when the operator set none.
const DefaultWatchIntervalHours = 24

// NormalizeWatchItem clamps an item to safe bounds.
func NormalizeWatchItem(w *WatchItem) {
	if w.IntervalHours < MinWatchIntervalHours {
		if w.IntervalHours <= 0 {
			w.IntervalHours = DefaultWatchIntervalHours
		} else {
			w.IntervalHours = MinWatchIntervalHours
		}
	}
	w.Title = TruncateRunes(w.Title, 120)
	if w.Title == "" {
		w.Title = TruncateRunes(w.Prompt, 80)
	}
}

// WatchDue reports whether the item should patrol at now: enabled
// and last run at least IntervalHours ago (never-run is due).
func WatchDue(w *WatchItem, now time.Time) bool {
	if w == nil || !w.Enabled {
		return false
	}
	if w.LastRunAt == "" {
		return true
	}
	last, err := time.Parse(time.RFC3339, w.LastRunAt)
	if err != nil {
		return true
	}
	interval := time.Duration(w.IntervalHours) * time.Hour
	if interval < MinWatchIntervalHours*time.Hour {
		interval = MinWatchIntervalHours * time.Hour
	}
	return !now.Before(last.Add(interval))
}

// WatchSlotKey is the idempotency slot for one patrol dispatch:
// the same item in the same interval slot dispatches once, even
// across crashes/restarts.
func WatchSlotKey(w *WatchItem, now time.Time) string {
	slot := now.Unix() / int64(time.Duration(w.IntervalHours)*time.Hour/time.Second)
	if w.IntervalHours <= 0 {
		slot = now.Unix() / int64(24*time.Hour/time.Second)
	}
	return fmt.Sprintf("watch:%s:%d", w.ID, slot)
}

const watchSchema = `
CREATE TABLE IF NOT EXISTS dispatch_watchlist(
 id TEXT PRIMARY KEY,
 account_id TEXT NOT NULL,
 chat_id INTEGER NOT NULL DEFAULT 0,
 title TEXT NOT NULL DEFAULT '',
 prompt TEXT NOT NULL DEFAULT '',
 interval_hours INTEGER NOT NULL DEFAULT 24,
 enabled INTEGER NOT NULL DEFAULT 1,
 last_run_at TEXT NOT NULL DEFAULT '',
 last_task_id TEXT NOT NULL DEFAULT '',
 created_at TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS idx_dispatch_watchlist_account ON dispatch_watchlist(account_id, enabled);
`

func (r *Registry) ensureWatchSchema() error {
	_, err := r.db.Exec(watchSchema)
	return err
}

const watchCols = `id,account_id,chat_id,title,prompt,interval_hours,enabled,last_run_at,last_task_id,created_at`

func scanWatch(row interface{ Scan(...any) error }) (*WatchItem, error) {
	var w WatchItem
	var enabled int
	err := row.Scan(&w.ID, &w.AccountID, &w.ChatID, &w.Title, &w.Prompt,
		&w.IntervalHours, &enabled, &w.LastRunAt, &w.LastTaskID, &w.CreatedAt)
	if err != nil {
		return nil, err
	}
	w.Enabled = enabled != 0
	return &w, nil
}

// AddWatchItem inserts one watch item (id generated when empty).
func (r *Registry) AddWatchItem(w *WatchItem) (*WatchItem, error) {
	if err := r.ensureWatchSchema(); err != nil {
		return nil, err
	}
	NormalizeWatchItem(w)
	if w.ID == "" {
		w.ID = newID("watch")
	}
	if w.CreatedAt == "" {
		w.CreatedAt = Now()
	}
	_, err := r.db.Exec(`INSERT INTO dispatch_watchlist(`+watchCols+`)
		VALUES(?,?,?,?,?,?,?,?,?,?)`,
		w.ID, w.AccountID, w.ChatID, w.Title, w.Prompt, w.IntervalHours,
		boolInt(w.Enabled), w.LastRunAt, w.LastTaskID, w.CreatedAt)
	if err != nil {
		return nil, err
	}
	return w, nil
}

// ListWatchItems returns the account's watch items (all accounts
// when accountID is empty), oldest first.
func (r *Registry) ListWatchItems(accountID string) ([]*WatchItem, error) {
	if err := r.ensureWatchSchema(); err != nil {
		return nil, err
	}
	q := `SELECT ` + watchCols + ` FROM dispatch_watchlist`
	var args []any
	if accountID != "" {
		q += ` WHERE account_id=?`
		args = append(args, accountID)
	}
	q += ` ORDER BY created_at ASC LIMIT 200`
	rows, err := r.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*WatchItem
	for rows.Next() {
		w, err := scanWatch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// DeleteWatchItem removes one item; false when it did not exist.
func (r *Registry) DeleteWatchItem(id string) bool {
	if err := r.ensureWatchSchema(); err != nil {
		return false
	}
	res, err := r.db.Exec(`DELETE FROM dispatch_watchlist WHERE id=?`, id)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// SetWatchEnabled toggles one item.
func (r *Registry) SetWatchEnabled(id string, enabled bool) bool {
	if err := r.ensureWatchSchema(); err != nil {
		return false
	}
	res, err := r.db.Exec(`UPDATE dispatch_watchlist SET enabled=? WHERE id=?`,
		boolInt(enabled), id)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// MarkWatchRun records a patrol dispatch for the item.
func (r *Registry) MarkWatchRun(id, taskID string, at time.Time) {
	if err := r.ensureWatchSchema(); err != nil {
		return
	}
	_, _ = r.db.Exec(`UPDATE dispatch_watchlist SET last_run_at=?, last_task_id=? WHERE id=?`,
		at.UTC().Format(time.RFC3339), taskID, id)
}

// DueWatchItems lists enabled items due at now across accounts.
func (r *Registry) DueWatchItems(now time.Time) ([]*WatchItem, error) {
	items, err := r.ListWatchItems("")
	if err != nil {
		return nil, err
	}
	var due []*WatchItem
	for _, w := range items {
		if WatchDue(w, now) {
			due = append(due, w)
		}
	}
	return due, nil
}

// --- Proactive action accounting -------------------------------------
//
// Every proactive act that could cost quota or attention (patrol
// dispatch, stale steer, stuck notice, digest) is recorded once in
// inbox under a dedupe key, so caps and crash-dedupe share one
// mechanism with the Phase 2 proactive notices.

// RecordProactiveAction claims one proactive action slot. Returns
// false when the same dedupe key was already recorded (already
// done — crash-safe, never repeat).
func (r *Registry) RecordProactiveAction(accountID string, chatID int64, taskID, dedupeKey, reason string) bool {
	inserted, _ := r.AddInbox(InboxEvent{
		AccountID: accountID, ChatID: chatID, TaskID: taskID,
		Kind:        EventProgress,
		DedupeKey:   dedupeKey,
		PayloadJSON: mustEnvelope(EventProgress, taskID, map[string]any{"proactive": reason}),
	})
	return inserted
}

// ProactiveActionsToday counts recorded proactive actions of one
// kind prefix for the account on the given local date.
func (r *Registry) ProactiveActionsToday(accountID, date, prefix string) int {
	var n int
	_ = r.db.QueryRow(`SELECT COUNT(*) FROM inbox WHERE dedupe_key LIKE ?`,
		prefix+":"+accountID+":"+date+":%").Scan(&n)
	return n
}

// LastProactiveActionAt returns when the dedupe key was recorded
// (zero when never).
func (r *Registry) LastProactiveActionAt(dedupeKey string) time.Time {
	var created string
	_ = r.db.QueryRow(`SELECT COALESCE(MAX(created_at),'') FROM inbox WHERE dedupe_key=?`,
		dedupeKey).Scan(&created)
	t, _ := time.Parse(time.RFC3339, created)
	return t
}

// StaleAction is the stale-task proactive verdict.
type StaleAction string

const (
	StaleNone   StaleAction = "none"
	StaleSteer  StaleAction = "steer"  // ask the subagent first
	StaleNotify StaleAction = "notify" // steered already, still stale
)

// DecideStaleAction implements steer-first: first stale sighting
// steers the subagent; only if a steer was sent at least one stale
// window ago and the task still has not progressed does the
// operator get notified. lastSteerAt zero = never steered.
func DecideStaleAction(now, lastSteerAt time.Time, staleAfter time.Duration) StaleAction {
	if lastSteerAt.IsZero() {
		return StaleSteer
	}
	if staleAfter <= 0 {
		staleAfter = 15 * time.Minute
	}
	if now.Sub(lastSteerAt) >= staleAfter {
		return StaleNotify
	}
	return StaleNone // steered recently; give it the window
}

// --- Feed digest ------------------------------------------------------

// DigestInput is everything one morning digest renders. All fields
// are registry/settings truth; rendering is deterministic.
type DigestInput struct {
	Date             string // local YYYY-MM-DD
	Completed        []*Task
	Running          []*Task
	Waiting          []*Task // waiting_input / waiting_approval
	PausedOrFailed   []*Task
	WatchResults     []*Task // recent patrol completions (anomaly or not)
	PendingProposals int
}

// Empty reports whether the digest has nothing worth sending
// （沒事不吵）.
func (d *DigestInput) Empty() bool {
	return len(d.Completed)+len(d.Running)+len(d.Waiting)+
		len(d.PausedOrFailed)+len(d.WatchResults) == 0 && d.PendingProposals == 0
}

// DigestDue reports whether the daily digest should be composed at
// now: local hour at/after digestHour and not yet done for the
// local date.
func DigestDue(now time.Time, loc *time.Location, digestHour int, lastDigestDate string) bool {
	if loc == nil {
		loc = time.Local
	}
	local := now.In(loc)
	if digestHour < 0 || digestHour > 23 {
		digestHour = 8
	}
	if local.Hour() < digestHour {
		return false
	}
	return lastDigestDate != local.Format("2006-01-02")
}

func digestTaskLine(t *Task) string {
	summary := TruncateRunes(firstLineOf(t.ResultSummary), 120)
	if summary == "" {
		summary = TruncateRunes(t.ErrorText, 120)
	}
	if summary == "" {
		summary = TruncateRunes(t.ProgressNote, 120)
	}
	if summary != "" {
		return fmt.Sprintf("• %s（%s）：%s", t.Title, t.ID, summary)
	}
	return fmt.Sprintf("• %s（%s）", t.Title, t.ID)
}

func firstLineOf(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// BuildDigest renders the Feed-style morning digest. Empty input
// renders "" — the caller must not send.
func BuildDigest(d *DigestInput) string {
	if d == nil || d.Empty() {
		return ""
	}
	sortTasks := func(ts []*Task) {
		sort.Slice(ts, func(i, j int) bool { return ts[i].CreatedAt < ts[j].CreatedAt })
	}
	var b strings.Builder
	fmt.Fprintf(&b, "晨間彙報（%s）\n", d.Date)
	section := func(title string, tasks []*Task) {
		if len(tasks) == 0 {
			return
		}
		sortTasks(tasks)
		fmt.Fprintf(&b, "\n%s（%d）：\n", title, len(tasks))
		for _, t := range tasks {
			b.WriteString(digestTaskLine(t) + "\n")
		}
	}
	section("需要你處理", d.Waiting)
	section("暫停／失敗", d.PausedOrFailed)
	section("已完成", d.Completed)
	section("進行中", d.Running)
	section("關注巡檢", d.WatchResults)
	if d.PendingProposals > 0 {
		fmt.Fprintf(&b, "\n待審記憶提案：%d 件（後台或 approve/deny 處理）\n", d.PendingProposals)
	}
	return strings.TrimSpace(b.String())
}
