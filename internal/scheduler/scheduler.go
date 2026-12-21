// Package scheduler runs routines (act), proactive checks (notify only)
// and heartbeats. Rules from OpenBot: 15-minute floor, fatigue auto-off,
// missed slots are skipped, never replayed.
package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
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
	Enabled         bool   `json:"enabled"`
	// TriggerType: "" / "schedule" = interval timer; "event" = fired by
	// incoming-message condition match; "webhook" = fired via
	// POST /hooks/{accountID}/{routineID}.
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

type Service struct {
	st     *store.Store
	Run    func(ctx context.Context, r Routine) error
	cancel context.CancelFunc
}

func New(st *store.Store) *Service {
	s := &Service{st: st}
	s.migrate()
	return s
}

// migrate adds trigger/goal columns on pre-existing databases (owned
// here because they are scheduler-module concerns).
func (s *Service) migrate() {
	for _, c := range []struct{ column, ddl string }{
		{"trigger_type", `ALTER TABLE routines ADD COLUMN trigger_type TEXT NOT NULL DEFAULT ''`},
		{"trigger_condition", `ALTER TABLE routines ADD COLUMN trigger_condition TEXT NOT NULL DEFAULT ''`},
		{"outcome", `ALTER TABLE routines ADD COLUMN outcome TEXT NOT NULL DEFAULT ''`},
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

// CreateFull creates a routine with trigger/goal fields. Enforces the
// per-account enabled cap (this is also the tool-surface check:
// schedule_create goes through CreateRoutineJSON -> Create -> here).
func (s *Service) CreateFull(r Routine) (*Routine, error) {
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
	interval := r.IntervalMinutes
	if interval < 15 {
		interval = 15
	}
	r.IntervalMinutes = interval
	if r.Enabled && s.EnabledCount(r.AccountID) >= MaxEnabledPerAccount {
		return nil, fmt.Errorf("enabled routine limit reached (%d per account)", MaxEnabledPerAccount)
	}
	r.ID = secrets.NewID()
	r.CreatedAt = store.Now()
	r.NextRunAt = ""
	if r.Enabled && (r.TriggerType == "" || r.TriggerType == "schedule") {
		r.NextRunAt = time.Now().Add(time.Duration(interval) * time.Minute).UTC().Format(time.RFC3339)
	}
	en := 0
	if r.Enabled {
		en = 1
	}
	_, err := s.st.DB().Exec(`INSERT INTO routines(id,account_id,name,kind,prompt,chat_id,interval_minutes,enabled,next_run_at,trigger_type,trigger_condition,outcome,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, r.ID, r.AccountID, r.Name, r.Kind, r.Prompt, r.ChatID,
		r.IntervalMinutes, en, r.NextRunAt, r.TriggerType, r.TriggerCondition, r.Outcome, r.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

const routineCols = `id,account_id,name,kind,prompt,chat_id,interval_minutes,enabled,
	next_run_at,last_run_at,last_status,fail_count,trigger_type,trigger_condition,outcome,created_at`

func scanRoutine(scan func(...any) error) (Routine, error) {
	var r Routine
	var en int
	err := scan(&r.ID, &r.AccountID, &r.Name, &r.Kind, &r.Prompt, &r.ChatID, &r.IntervalMinutes,
		&en, &r.NextRunAt, &r.LastRunAt, &r.LastStatus, &r.FailCount,
		&r.TriggerType, &r.TriggerCondition, &r.Outcome, &r.CreatedAt)
	r.Enabled = en == 1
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

// SetEnabled enables/disables a routine (goal achieved, fatigue, admin).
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
		next := ""
		if r.TriggerType == "" || r.TriggerType == "schedule" {
			next = time.Now().Add(time.Duration(r.IntervalMinutes) * time.Minute).UTC().Format(time.RFC3339)
		}
		_, err = s.st.DB().Exec(`UPDATE routines SET enabled=1,next_run_at=? WHERE account_id=? AND id=?`, next, accountID, id)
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

// Trigger fires a routine immediately (webhook / event match). The
// routine must exist, belong to the account, and be enabled.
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

// tools.ScheduleIface implementation
func (s *Service) CreateRoutineJSON(accountID, name, kind, prompt string, chatID int64, interval int) (string, error) {
	r, err := s.Create(accountID, name, kind, prompt, chatID, interval)
	if err != nil {
		return "", err
	}
	b, _ := json.Marshal(r)
	return string(b), nil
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
	now := time.Now().UTC()
	rows, err := s.st.DB().Query(`SELECT `+routineCols+`
		FROM routines WHERE enabled=1 AND (trigger_type='' OR trigger_type='schedule')
		AND next_run_at!='' AND next_run_at<=?`, now.Format(time.RFC3339))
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
		// Claim + schedule next from now (missed slots skipped).
		next := now.Add(time.Duration(r.IntervalMinutes) * time.Minute).Format(time.RFC3339)
		res, err := s.st.DB().Exec(`UPDATE routines SET next_run_at=?, last_run_at=? WHERE id=? AND next_run_at<=?`,
			next, now.Format(time.RFC3339), r.ID, now.Format(time.RFC3339))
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
