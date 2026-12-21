// Package scheduler runs routines (act), proactive checks (notify only)
// and heartbeats. Supports interval timers (15-minute floor), 5-field cron
// expressions in IANA timezones (default Asia/Taipei), one-shot run_at
// reminders, event-triggered routines, webhook triggers, and fatigue auto-off.
// Missed slots are skipped, never replayed.
package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

// MaxEnabledPerAccount caps enabled routines per account (governance:
// unattended work must stay bounded and reviewable).
const MaxEnabledPerAccount = 20

type Routine struct {
	ID              string `json:"id"`
	AccountID       string `json:"account_id"`
	Name            string `json:"name"`
	Kind            string `json:"kind"` // routine | proactive | heartbeat | goal
	Prompt          string `json:"prompt"`
	ChatID          int64  `json:"chat_id"`
	IntervalMinutes int    `json:"interval_minutes"`
	// CronExpr is an optional 5-field cron expression (e.g. "0 9 * * *")
	// evaluated in Timezone (default Asia/Taipei).
	CronExpr string `json:"cron_expr,omitempty"`
	// RunAt is an optional one-shot timestamp (RFC3339, "YYYY-MM-DD HH:MM",
	// or "+30m"). After running once, the routine auto-disables.
	RunAt string `json:"run_at,omitempty"`
	// Timezone is the IANA timezone used for CronExpr and RunAt parsing
	// (defaults to Asia/Taipei).
	Timezone string `json:"timezone,omitempty"`
	Enabled  bool   `json:"enabled"`
	// TriggerType: "" / "schedule" = timer (interval/cron/run_at);
	// "event" = fired by incoming-message condition match;
	// "webhook" = fired via POST /hooks/{accountID}/{routineID}.
	TriggerType string `json:"trigger_type,omitempty"`
	// TriggerCondition is the natural-language condition for event
	// routines, judged by the utility model per incoming message.
	TriggerCondition string `json:"trigger_condition,omitempty"`
	// Outcome is the goal definition for kind='goal': the routine is
	// disabled only when the utility judge confirms the outcome is met.
	// Plain routines never self-declare completion.
	Outcome    string `json:"outcome,omitempty"`
	NextRunAt  string `json:"next_run_at"`
	LastRunAt  string `json:"last_run_at"`
	LastStatus string `json:"last_status"`
	FailCount  int    `json:"fail_count"`
	CreatedAt  string `json:"created_at"`
}

// UpdateInput holds optional fields for updating an existing routine.
type UpdateInput struct {
	Name            *string `json:"name,omitempty"`
	Prompt          *string `json:"prompt,omitempty"`
	ChatID          *int64  `json:"chat_id,omitempty"`
	IntervalMinutes *int    `json:"interval_minutes,omitempty"`
	CronExpr        *string `json:"cron_expr,omitempty"`
	RunAt           *string `json:"run_at,omitempty"`
	Timezone        *string `json:"timezone,omitempty"`
}

type Service struct {
	st     *store.Store
	Run    func(ctx context.Context, r Routine) error
	cancel context.CancelFunc
	nowFn  func() time.Time // overridable in tests
}

func New(st *store.Store) *Service {
	s := &Service{st: st}
	s.migrate()
	return s
}

func (s *Service) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

// migrate adds trigger/goal/cron/run_at/timezone columns on pre-existing
// databases (owned here because they are scheduler-module concerns).
func (s *Service) migrate() {
	for _, c := range []struct{ column, ddl string }{
		{"trigger_type", `ALTER TABLE routines ADD COLUMN trigger_type TEXT NOT NULL DEFAULT ''`},
		{"trigger_condition", `ALTER TABLE routines ADD COLUMN trigger_condition TEXT NOT NULL DEFAULT ''`},
		{"outcome", `ALTER TABLE routines ADD COLUMN outcome TEXT NOT NULL DEFAULT ''`},
		{"cron_expr", `ALTER TABLE routines ADD COLUMN cron_expr TEXT NOT NULL DEFAULT ''`},
		{"run_at", `ALTER TABLE routines ADD COLUMN run_at TEXT NOT NULL DEFAULT ''`},
		{"timezone", `ALTER TABLE routines ADD COLUMN timezone TEXT NOT NULL DEFAULT 'Asia/Taipei'`},
	} {
		if s.hasColumn(c.column) {
			continue
		}
		_, _ = s.st.DB().Exec(c.ddl)
	}
}

func (s *Service) hasColumn(column string) bool {
	rows, err := s.st.DB().Query(`PRAGMA table_info(routines)`)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, pk int
		var name, typ string
		var dflt any
		if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err == nil && name == column {
			return true
		}
	}
	return false
}

// EnabledCount returns how many routines are enabled for an account.
func (s *Service) EnabledCount(accountID string) int {
	var n int
	_ = s.st.DB().QueryRow(`SELECT COUNT(*) FROM routines WHERE account_id=? AND enabled=1`, accountID).Scan(&n)
	return n
}

func (s *Service) Create(accountID, name, kind, prompt string, chatID int64, interval int) (*Routine, error) {
	return s.CreateFull(Routine{AccountID: accountID, Name: name, Kind: kind, Prompt: prompt,
		ChatID: chatID, IntervalMinutes: interval, Enabled: true})
}

func (s *Service) computeNextRun(r *Routine, ref time.Time) (string, error) {
	if r.TriggerType != "" && r.TriggerType != "schedule" {
		return "", nil
	}
	loc, err := LoadLocation(r.Timezone)
	if err != nil {
		return "", err
	}
	if r.CronExpr != "" && r.RunAt != "" {
		return "", fmt.Errorf("cannot specify both cron_expr and run_at")
	}
	if r.CronExpr != "" {
		spec, err := ParseCron(r.CronExpr)
		if err != nil {
			return "", err
		}
		next := spec.Next(ref, loc)
		if next.IsZero() {
			return "", fmt.Errorf("cron_expr %q has no future run time", r.CronExpr)
		}
		return next.UTC().Format(time.RFC3339), nil
	}
	if r.RunAt != "" {
		t, err := ParseRunAt(r.RunAt, ref, loc)
		if err != nil {
			return "", err
		}
		r.RunAt = t.Format(time.RFC3339)
		return t.UTC().Format(time.RFC3339), nil
	}
	interval := r.IntervalMinutes
	if interval < 15 {
		interval = 15
	}
	r.IntervalMinutes = interval
	return ref.Add(time.Duration(interval) * time.Minute).UTC().Format(time.RFC3339), nil
}

// CreateFull creates a routine with interval/cron/one-shot/trigger/goal fields.
// Enforces the per-account enabled cap.
func (s *Service) CreateFull(r Routine) (*Routine, error) {
	r.Name = strings.TrimSpace(r.Name)
	r.Prompt = strings.TrimSpace(r.Prompt)
	r.CronExpr = strings.TrimSpace(r.CronExpr)
	r.RunAt = strings.TrimSpace(r.RunAt)
	r.Timezone = strings.TrimSpace(r.Timezone)
	if r.Timezone == "" {
		r.Timezone = DefaultTimezone
	}
	if r.Kind == "" {
		r.Kind = "routine"
	}
	switch r.Kind {
	case "routine", "proactive", "heartbeat", "goal":
	default:
		return nil, fmt.Errorf("unknown routine kind %q", r.Kind)
	}
	switch r.TriggerType {
	case "", "schedule", "event", "webhook":
	default:
		return nil, fmt.Errorf("unknown trigger_type %q", r.TriggerType)
	}
	if r.TriggerType == "event" && r.TriggerCondition == "" {
		return nil, fmt.Errorf("event routine requires trigger_condition")
	}
	if r.Kind == "goal" && r.Outcome == "" {
		return nil, fmt.Errorf("goal routine requires outcome")
	}
	if r.Enabled && s.EnabledCount(r.AccountID) >= MaxEnabledPerAccount {
		return nil, fmt.Errorf("enabled routine limit reached (%d per account)", MaxEnabledPerAccount)
	}
	nextRun, err := s.computeNextRun(&r, s.now())
	if err != nil {
		return nil, err
	}
	if r.Enabled {
		r.NextRunAt = nextRun
	} else {
		r.NextRunAt = ""
	}
	r.ID = secrets.NewID()
	r.CreatedAt = store.Now()
	en := 0
	if r.Enabled {
		en = 1
	}
	_, err = s.st.DB().Exec(`INSERT INTO routines(id,account_id,name,kind,prompt,chat_id,interval_minutes,enabled,next_run_at,trigger_type,trigger_condition,outcome,cron_expr,run_at,timezone,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, r.ID, r.AccountID, r.Name, r.Kind, r.Prompt, r.ChatID,
		r.IntervalMinutes, en, r.NextRunAt, r.TriggerType, r.TriggerCondition, r.Outcome,
		r.CronExpr, r.RunAt, r.Timezone, r.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

const routineCols = `id,account_id,name,kind,prompt,chat_id,interval_minutes,enabled,
	next_run_at,last_run_at,last_status,fail_count,trigger_type,trigger_condition,outcome,
	cron_expr,run_at,timezone,created_at`

func scanRoutine(scan func(...any) error) (Routine, error) {
	var r Routine
	var en int
	err := scan(&r.ID, &r.AccountID, &r.Name, &r.Kind, &r.Prompt, &r.ChatID, &r.IntervalMinutes,
		&en, &r.NextRunAt, &r.LastRunAt, &r.LastStatus, &r.FailCount,
		&r.TriggerType, &r.TriggerCondition, &r.Outcome,
		&r.CronExpr, &r.RunAt, &r.Timezone, &r.CreatedAt)
	r.Enabled = en == 1
	if r.Timezone == "" {
		r.Timezone = DefaultTimezone
	}
	return r, err
}

// Get returns one routine scoped to its account.
func (s *Service) Get(accountID, id string) (*Routine, error) {
	r, err := scanRoutine(s.st.DB().QueryRow(
		`SELECT `+routineCols+` FROM routines WHERE account_id=? AND id=?`, accountID, id).Scan)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// Update modifies an existing routine and recomputes next_run_at if enabled.
func (s *Service) Update(accountID, id string, in UpdateInput) (*Routine, error) {
	r, err := s.Get(accountID, id)
	if err != nil {
		return nil, err
	}
	if in.Name != nil && strings.TrimSpace(*in.Name) != "" {
		r.Name = strings.TrimSpace(*in.Name)
	}
	if in.Prompt != nil && strings.TrimSpace(*in.Prompt) != "" {
		r.Prompt = strings.TrimSpace(*in.Prompt)
	}
	if in.ChatID != nil {
		r.ChatID = *in.ChatID
	}
	if in.Timezone != nil && strings.TrimSpace(*in.Timezone) != "" {
		r.Timezone = strings.TrimSpace(*in.Timezone)
	}
	if in.IntervalMinutes != nil {
		r.IntervalMinutes = *in.IntervalMinutes
	}
	if in.CronExpr != nil {
		r.CronExpr = strings.TrimSpace(*in.CronExpr)
		if r.CronExpr != "" {
			r.RunAt = ""
		}
	}
	if in.RunAt != nil {
		r.RunAt = strings.TrimSpace(*in.RunAt)
		if r.RunAt != "" {
			r.CronExpr = ""
		}
	}
	nextRun, err := s.computeNextRun(r, s.now())
	if err != nil {
		return nil, err
	}
	if r.Enabled {
		r.NextRunAt = nextRun
	} else {
		r.NextRunAt = ""
	}
	_, err = s.st.DB().Exec(`UPDATE routines SET name=?,prompt=?,chat_id=?,interval_minutes=?,
		cron_expr=?,run_at=?,timezone=?,next_run_at=? WHERE account_id=? AND id=?`,
		r.Name, r.Prompt, r.ChatID, r.IntervalMinutes, r.CronExpr, r.RunAt, r.Timezone, r.NextRunAt, accountID, id)
	if err != nil {
		return nil, err
	}
	return r, nil
}

// SetEnabled enables/disables a routine (goal achieved, fatigue, admin, operator).
// Enabling respects the per-account cap.
func (s *Service) SetEnabled(accountID, id string, enabled bool) error {
	if enabled {
		r, err := s.Get(accountID, id)
		if err != nil {
			return err
		}
		if !r.Enabled && s.EnabledCount(accountID) >= MaxEnabledPerAccount {
			return fmt.Errorf("enabled routine limit reached (%d per account)", MaxEnabledPerAccount)
		}
		next, err := s.computeNextRun(r, s.now())
		if err != nil {
			return err
		}
		_, err = s.st.DB().Exec(`UPDATE routines SET enabled=1,next_run_at=?,fail_count=0 WHERE account_id=? AND id=?`, next, accountID, id)
		return err
	}
	_, err := s.st.DB().Exec(`UPDATE routines SET enabled=0,next_run_at='' WHERE account_id=? AND id=?`, accountID, id)
	return err
}

// ListEventRoutines returns enabled event-triggered routines of an account.
func (s *Service) ListEventRoutines(accountID string) ([]Routine, error) {
	rows, err := s.st.DB().Query(`SELECT `+routineCols+` FROM routines
		WHERE account_id=? AND enabled=1 AND trigger_type='event' ORDER BY created_at`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Routine
	for rows.Next() {
		r, err := scanRoutine(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Trigger fires a routine immediately (webhook / event match / manual trigger).
// The routine must exist, belong to the account, and be enabled.
// extraPrompt, if set, is appended to the routine prompt for this run
// (e.g. the triggering message or webhook body) without persisting it.
func (s *Service) Trigger(ctx context.Context, accountID, id, extraPrompt string) error {
	r, err := s.Get(accountID, id)
	if err != nil {
		return err
	}
	if !r.Enabled {
		return fmt.Errorf("routine %s is disabled", id)
	}
	if extraPrompt != "" {
		r.Prompt = r.Prompt + "\n" + extraPrompt
	}
	_, _ = s.st.DB().Exec(`UPDATE routines SET last_run_at=? WHERE id=?`, store.Now(), r.ID)
	s.execute(ctx, *r)
	return nil
}

func (s *Service) List(accountID string) ([]Routine, error) {
	rows, err := s.st.DB().Query(`SELECT `+routineCols+` FROM routines WHERE account_id=? ORDER BY created_at`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Routine
	for rows.Next() {
		r, err := scanRoutine(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Service) Delete(accountID, id string) error {
	_, err := s.st.DB().Exec(`DELETE FROM routines WHERE account_id=? AND id=?`, accountID, id)
	return err
}

// --- tools.ScheduleIface implementation ---

func (s *Service) CreateRoutineJSON(accountID, name, kind, prompt string, chatID int64, interval int) (string, error) {
	r, err := s.Create(accountID, name, kind, prompt, chatID, interval)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(r)
	return string(b), nil
}

func (s *Service) CreateRoutineFullJSON(accountID, inputJSON string) (string, error) {
	var r Routine
	if err := json.Unmarshal([]byte(inputJSON), &r); err != nil {
		return "", fmt.Errorf("invalid routine params: %w", err)
	}
	r.AccountID = accountID
	r.Enabled = true
	created, err := s.CreateFull(r)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(created)
	return string(b), nil
}

func (s *Service) UpdateRoutineJSON(accountID, id, inputJSON string) (string, error) {
	var patch UpdateInput
	if err := json.Unmarshal([]byte(inputJSON), &patch); err != nil {
		return "", fmt.Errorf("invalid update params: %w", err)
	}
	updated, err := s.Update(accountID, id, patch)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(updated)
	return string(b), nil
}

func (s *Service) SetEnabledJSON(accountID, id string, enabled bool) (string, error) {
	if err := s.SetEnabled(accountID, id, enabled); err != nil {
		return "", err
	}
	r, err := s.Get(accountID, id)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(r)
	return string(b), nil
}

func (s *Service) TriggerRoutineJSON(ctx context.Context, accountID, id string) (string, error) {
	if err := s.Trigger(ctx, accountID, id, ""); err != nil {
		return "", err
	}
	return "triggered", nil
}

func (s *Service) ListRoutinesJSON(accountID string) (string, error) {
	rs, err := s.List(accountID)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(rs)
	return string(b), nil
}

func (s *Service) DeleteRoutineJSON(accountID, id string) (string, error) {
	return "deleted", s.Delete(accountID, id)
}

func (s *Service) Start() {
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.tick(ctx)
			}
		}
	}()
}

func (s *Service) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
}

func (s *Service) tick(ctx context.Context) {
	now := s.now().UTC()
	nowStr := now.Format(time.RFC3339)
	rows, err := s.st.DB().Query(`SELECT `+routineCols+`
		FROM routines WHERE enabled=1 AND (trigger_type='' OR trigger_type='schedule')
		AND next_run_at!='' AND next_run_at<=?`, nowStr)
	if err != nil {
		return
	}
	var due []Routine
	for rows.Next() {
		if r, err := scanRoutine(rows.Scan); err == nil {
			due = append(due, r)
		}
	}
	rows.Close()
	for _, r := range due {
		if r.RunAt != "" && r.CronExpr == "" {
			// One-shot routine: claim and disable immediately so it never repeats.
			res, err := s.st.DB().Exec(`UPDATE routines SET enabled=0, next_run_at='', last_run_at=? WHERE id=? AND enabled=1 AND next_run_at<=?`,
				nowStr, r.ID, nowStr)
			if err != nil {
				continue
			}
			if n, _ := res.RowsAffected(); n == 0 {
				continue
			}
			go s.execute(ctx, r)
			continue
		}
		var next string
		if r.CronExpr != "" {
			loc, lerr := LoadLocation(r.Timezone)
			spec, perr := ParseCron(r.CronExpr)
			if lerr == nil && perr == nil {
				if nt := spec.Next(now, loc); !nt.IsZero() {
					next = nt.UTC().Format(time.RFC3339)
				}
			}
		}
		if next == "" {
			interval := r.IntervalMinutes
			if interval < 15 {
				interval = 15
			}
			next = now.Add(time.Duration(interval) * time.Minute).Format(time.RFC3339)
		}
		// Claim + schedule next from now (missed slots skipped).
		res, err := s.st.DB().Exec(`UPDATE routines SET next_run_at=?, last_run_at=? WHERE id=? AND next_run_at<=?`,
			next, nowStr, r.ID, nowStr)
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		go s.execute(ctx, r)
	}
}

// execute runs one routine and records status/fatigue. It never
// disables a routine because its output claims completion: only
// kind='goal' may be disabled, and only by the pipeline's utility
// outcome judge (see pipeline.RunRoutine), never by self-declaration.
func (s *Service) execute(ctx context.Context, r Routine) {
	if s.Run == nil {
		return
	}
	err := s.Run(ctx, r)
	if err == nil {
		_, _ = s.st.DB().Exec(`UPDATE routines SET last_status='ok', fail_count=0 WHERE id=?`, r.ID)
		return
	}
	fail := r.FailCount + 1
	status := fmt.Sprintf("error: %v", err)
	if fail >= 10 { // fatigue rule
		_, _ = s.st.DB().Exec(`UPDATE routines SET last_status=?, fail_count=?, enabled=0 WHERE id=?`,
			status+" (auto-disabled after 10 failures)", fail, r.ID)
		s.st.Log("warn", fmt.Sprintf("routine %s auto-disabled: %v", r.Name, err))
		return
	}
	_, _ = s.st.DB().Exec(`UPDATE routines SET last_status=?, fail_count=? WHERE id=?`, status, fail, r.ID)
}
