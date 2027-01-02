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

// Unified proactive accounting (audit M6): stale/queued notices,
// patrol dispatches, deadline actions and the digest all draw from
// ONE daily bucket (§8: non-must-report proactive ≤ cap/day).
// Must-report classes (waiting question, approval, failure-needs-
// human, explicit notify) never record under these prefixes and are
// exempt by construction. Dates are Asia/Taipei (ProactiveDate).
var proactivePrefixes = []string{
	"heartbeat-notice",   // stale + queued-stuck operator notices
	"proactive-patrol",   // watchlist patrol dispatches
	"heartbeat-deadline", // deadline steer/notice
	"proactive-digest",   // morning digest
}

// ProactiveCountToday is the unified daily proactive count.
func (r *Registry) ProactiveCountToday(accountID, date string) int {
	total := 0
	for _, p := range proactivePrefixes {
		total += r.ProactiveActionsToday(accountID, date, p)
	}
	return total
}

// TryRecordProactive records one proactive action only if the
// unified daily cap still has room. Returns (recorded, capped):
// capped=true means the cap held it (nothing recorded, so a later
// day/slot can still fire); recorded=false,capped=false means the
// dedupe key already existed. cap is hard-clamped (negative = 0).
func (r *Registry) TryRecordProactive(accountID string, chatID int64, taskID, dedupeKey, reason string, capN int, date string) (recorded, capped bool) {
	if r.ProactiveCountToday(accountID, date) >= ClampProactiveCap(capN) {
		return false, true
	}
	return r.RecordProactiveAction(accountID, chatID, taskID, dedupeKey, reason), false
}

// PatrolSlotKey is the accounting record key for one patrol slot:
// interval-bucketed, so an interval <24h patrols multiple times a
// day (audit M7; the old date-only key compressed it to daily).
// The unified cap still bounds the total.
func PatrolSlotKey(w *WatchItem, now time.Time) string {
	interval := time.Duration(w.IntervalHours) * time.Hour
	if interval < MinWatchIntervalHours*time.Hour {
		interval = DefaultWatchIntervalHours * time.Hour
	}
	slotStart := now.Unix() / int64(interval/time.Second) * int64(interval/time.Second)
	return fmt.Sprintf("proactive-patrol:%s:%s:%s:%d",
		w.AccountID, ProactiveDate(now), w.ID, slotStart)
}

// PatrolReservation is the two-phase patrol slot (audit M7):
// Reserve checks due/cap/slot WITHOUT recording anything, so a
// guard failure afterwards consumes neither slot nor cap; Commit
// records the slot + marks the run once dispatch is decided.
type PatrolReservation struct {
	Item    *WatchItem
	SlotKey string
	Date    string
	Cap     int
	At      time.Time
}

// ReservePatrol checks whether a patrol may dispatch now. It
// records nothing. ok=false with capped=true means the unified
// daily cap is exhausted; ok=false,capped=false means not due or
// this slot already dispatched.
func (r *Registry) ReservePatrol(w *WatchItem, now time.Time, capN int) (res *PatrolReservation, capped bool, ok bool) {
	if !WatchDue(w, now) {
		return nil, false, false
	}
	date := ProactiveDate(now)
	if r.ProactiveCountToday(w.AccountID, date) >= ClampProactiveCap(capN) {
		return nil, true, false
	}
	slotKey := PatrolSlotKey(w, now)
	if !r.LastProactiveActionAt(slotKey).IsZero() {
		return nil, false, false // slot already dispatched
	}
	// Acceptance gate (authz.go): policy accept_mode=observe records
	// a would-accept decision and dispatches nothing; off likewise.
	// The slot/cap are not consumed (nothing recorded under slotKey),
	// so flipping to auto within the same slot can still patrol.
	// Default policy is auto, preserving pre-authz behavior. A gate
	// error fails closed (no patrol) rather than dispatching
	// unrecorded.
	gate, gerr := r.GateAcceptance(
		AdmissionInput{Source: SourcePatrol, InAllowlist: true},
		w.AccountID, w.ChatID, "decision:"+slotKey,
		"patrol watch "+w.ID+" "+w.Title)
	if gerr != nil || !gate.Proceed {
		return nil, false, false
	}
	return &PatrolReservation{Item: w, SlotKey: slotKey, Date: date, Cap: capN, At: now}, false, true
}

// CommitPatrol records the reserved slot (cap re-checked) and marks
// the watch item run. False means another dispatcher won the slot
// or the cap filled meanwhile — the caller must not dispatch (or
// relies on the task idempotency key WatchSlotKey to dedupe).
func (r *Registry) CommitPatrol(res *PatrolReservation, taskID string) bool {
	if res == nil {
		return false
	}
	recorded, _ := r.TryRecordProactive(res.Item.AccountID, res.Item.ChatID, taskID,
		res.SlotKey, "patrol", res.Cap, res.Date)
	if !recorded {
		return false
	}
	r.MarkWatchRun(res.Item.ID, taskID, res.At)
	return true
}

// ReleasePatrol abandons a reservation (e.g. guard refused). By
// construction nothing was recorded, so slot and cap are intact
// for the next attempt.
func (r *Registry) ReleasePatrol(res *PatrolReservation) {}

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

// DigestClaimLease bounds how long a digest claim may sit unsent
// before another pass may reclaim and resend it (audit L6).
const DigestClaimLease = 10 * time.Minute

// ClaimDigest claims today's digest for an account under the
// unified proactive cap. Send-then-mark: the caller sends, then
// MarkDigestSent; if it crashes in between, the claim lease expires
// and a later pass reclaims (new token) and resends instead of the
// date being silently lost. Returns the claim token.
func (r *Registry) ClaimDigest(accountID, date string, capN int) (token string, ok bool) {
	if err := r.EnsureSchema(); err != nil {
		return "", false
	}
	now := r.now()
	nowS := r.nowStr()
	var claimedAt, sentAt string
	err := r.db.QueryRow(`SELECT claimed_at, sent_at FROM dispatch_digest_claims
		WHERE account_id=? AND date=?`, accountID, date).Scan(&claimedAt, &sentAt)
	if err == nil {
		if sentAt != "" {
			return "", false // already sent today
		}
		if t, perr := time.Parse(time.RFC3339, claimedAt); perr == nil &&
			now.Sub(t) < DigestClaimLease {
			return "", false // another pass holds the lease
		}
		// Expired claim: reclaim. The proactive-digest accounting
		// row already exists from the first claim, so the unified
		// count does not double-charge.
		token = newID("digest_")
		res, uerr := r.db.Exec(`UPDATE dispatch_digest_claims SET claim_token=?, claimed_at=?
			WHERE account_id=? AND date=? AND sent_at=''`, token, nowS, accountID, date)
		if uerr != nil {
			return "", false
		}
		n, _ := res.RowsAffected()
		return token, n > 0
	}
	// First claim today: draw from the unified cap and record the
	// accounting row exactly once.
	recorded, capped := r.TryRecordProactive(accountID, 0, "",
		"proactive-digest:"+accountID+":"+date+":digest", "digest", capN, date)
	if capped || !recorded {
		return "", false
	}
	token = newID("digest_")
	if _, ierr := r.db.Exec(`INSERT INTO dispatch_digest_claims(account_id,date,claim_token,claimed_at)
		VALUES(?,?,?,?)`, accountID, date, token, nowS); ierr != nil {
		return "", false
	}
	return token, true
}

// MarkDigestSent stamps a claimed digest sent (token must match).
func (r *Registry) MarkDigestSent(accountID, date, token string) bool {
	res, err := r.db.Exec(`UPDATE dispatch_digest_claims SET sent_at=?
		WHERE account_id=? AND date=? AND claim_token=? AND sent_at=''`,
		r.nowStr(), accountID, date, token)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// ReleaseDigestClaim drops an unsent claim (e.g. digest rendered
// empty: nothing to send, and the date must not stay claimed).
// The accounting row remains only if a digest actually went out;
// releasing also removes it so an empty digest costs no cap.
func (r *Registry) ReleaseDigestClaim(accountID, date, token string) {
	res, err := r.db.Exec(`DELETE FROM dispatch_digest_claims
		WHERE account_id=? AND date=? AND claim_token=? AND sent_at=''`,
		accountID, date, token)
	if err == nil {
		if n, _ := res.RowsAffected(); n > 0 {
			_, _ = r.db.Exec(`DELETE FROM inbox WHERE dedupe_key=?`,
				"proactive-digest:"+accountID+":"+date+":digest")
		}
	}
}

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
	// ConflictProposals are memory proposals in conflict with
	// approved values: they need an operator decision and are
	// counted in the digest (audit L6).
	ConflictProposals int
	// AlreadyReportedIDs are tasks already surfaced via the
	// deferred-report flush; BuildDigest excludes them so the
	// digest never repeats a deferred report (audit L6).
	AlreadyReportedIDs map[string]bool
}

// Empty reports whether the digest has nothing worth sending
// （沒事不吵）.
func (d *DigestInput) Empty() bool {
	return len(d.visibleTasks()) == 0 &&
		d.PendingProposals == 0 && d.ConflictProposals == 0
}

func (d *DigestInput) visibleTasks() []*Task {
	seen := map[string]bool{}
	var out []*Task
	for _, list := range [][]*Task{d.Waiting, d.PausedOrFailed, d.Completed, d.Running, d.WatchResults} {
		for _, t := range list {
			if t == nil || seen[t.ID] || d.AlreadyReportedIDs[t.ID] {
				continue
			}
			seen[t.ID] = true
			out = append(out, t)
		}
	}
	return out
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
	// Each task renders once (first section wins) and never repeats
	// an already-reported deferred task (audit L6).
	seen := map[string]bool{}
	section := func(title string, tasks []*Task) {
		var visible []*Task
		for _, t := range tasks {
			if t == nil || seen[t.ID] || d.AlreadyReportedIDs[t.ID] {
				continue
			}
			seen[t.ID] = true
			visible = append(visible, t)
		}
		if len(visible) == 0 {
			return
		}
		sortTasks(visible)
		fmt.Fprintf(&b, "\n%s（%d）：\n", title, len(visible))
		for _, t := range visible {
			b.WriteString(digestTaskLine(t) + "\n")
		}
	}
	section("需要你處理", d.Waiting)
	section("暫停／失敗", d.PausedOrFailed)
	section("已完成", d.Completed)
	section("進行中", d.Running)
	section("關注巡檢", d.WatchResults)
	if d.ConflictProposals > 0 {
		fmt.Fprintf(&b, "\n衝突待審記憶提案：%d 件（與現行核准值衝突，需你決定，不會自動核准）\n", d.ConflictProposals)
	}
	if d.PendingProposals > 0 {
		fmt.Fprintf(&b, "\n待審記憶提案：%d 件（後台或 approve/deny 處理）\n", d.PendingProposals)
	}
	return strings.TrimSpace(b.String())
}
