package adminapi

// Dispatch overview API (調度總覽): read-only view over the durable
// task registry (agent_tasks / task_steps / inbox / outbox), the
// daily token ledger and the unified proactive accounting bucket,
// plus task cancel through the registry's existing RequestCancel
// path. Steer/answer signals are NOT exposed here: they need the
// pipeline Manager to wake the runner, which the admin backend does
// not hold; those stay on the Telegram task_* tools.

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tgagent/internal/dispatch"
)

// dispatchTaskView is the admin-facing task shape. Brief/context-pack
// bodies are deliberately excluded from the list (they can carry
// private context); the detail view adds goal/criteria/result only.
type dispatchTaskView struct {
	ID               string `json:"id"`
	ParentTaskID     string `json:"parent_task_id,omitempty"`
	JobID            string `json:"job_id,omitempty"`
	AccountID        string `json:"account_id"`
	ChatID           int64  `json:"chat_id"`
	ChatType         string `json:"chat_type,omitempty"`
	SenderName       string `json:"sender_name,omitempty"`
	Initiator        string `json:"initiator,omitempty"`
	Kind             string `json:"kind"`
	Status           string `json:"status"`
	Title            string `json:"title"`
	Depth            int    `json:"depth"`
	ReadOnly         bool   `json:"read_only"`
	FullAccess       bool   `json:"full_access"`
	TokenBudget      int64  `json:"token_budget"`
	TokenUsed        int64  `json:"token_used"`
	TokenUsedCursor  int64  `json:"token_used_cursor"`
	TokenUsedUtility int64  `json:"token_used_utility"`
	IterBudget       int    `json:"iter_budget"`
	IterUsed         int    `json:"iter_used"`
	ProgressNote     string `json:"progress_note,omitempty"`
	ProgressAt       string `json:"progress_at,omitempty"`
	LeaseUntil       string `json:"lease_until,omitempty"`
	LeaseActive      bool   `json:"lease_active"`
	Attempts         int    `json:"attempts"`
	MaxAttempts      int    `json:"max_attempts"`
	CancelRequested  bool   `json:"cancel_requested"`
	WakeAt           string `json:"wake_at,omitempty"`
	DeadlineAt       string `json:"deadline_at,omitempty"`
	WaitingReason    string `json:"waiting_reason,omitempty"`
	DeliveredAt      string `json:"delivered_at,omitempty"`
	DeliveryMode     string `json:"delivery_mode,omitempty"`
	OutboxPending    int    `json:"outbox_pending"`
	// Stage is the waiting-on bucket and Attention the needs-human
	// verdict, both derived deterministically by dispatch.AssessAttention.
	Stage      string              `json:"stage"`
	Attention  *dispatch.Attention `json:"attention,omitempty"`
	ErrorClass string              `json:"error_class,omitempty"`
	CreatedAt  string              `json:"created_at"`
	StartedAt  string              `json:"started_at,omitempty"`
	FinishedAt string              `json:"finished_at,omitempty"`
	UpdatedAt  string              `json:"updated_at,omitempty"`
}

const dispatchTaskCols = `id,parent_task_id,job_id,account_id,chat_id,chat_type,sender_name,
	initiator,kind,status,title,depth,read_only,full_access,token_budget,token_used,
	token_used_cursor,token_used_utility,iter_budget,iter_used,progress_note,progress_at,
	lease_until,attempts,max_attempts,cancel_requested,wake_at,deadline_at,delivered_at,
	delivery_mode,error_class,created_at,started_at,finished_at,updated_at`

func scanDispatchTask(rows interface{ Scan(...any) error }, now time.Time) (*dispatchTaskView, error) {
	var v dispatchTaskView
	var readOnly, fullAccess, cancelReq int
	err := rows.Scan(&v.ID, &v.ParentTaskID, &v.JobID, &v.AccountID, &v.ChatID, &v.ChatType,
		&v.SenderName, &v.Initiator, &v.Kind, &v.Status, &v.Title, &v.Depth, &readOnly,
		&fullAccess, &v.TokenBudget, &v.TokenUsed, &v.TokenUsedCursor, &v.TokenUsedUtility,
		&v.IterBudget, &v.IterUsed, &v.ProgressNote, &v.ProgressAt, &v.LeaseUntil,
		&v.Attempts, &v.MaxAttempts, &cancelReq, &v.WakeAt, &v.DeadlineAt, &v.DeliveredAt,
		&v.DeliveryMode, &v.ErrorClass, &v.CreatedAt, &v.StartedAt, &v.FinishedAt, &v.UpdatedAt)
	if err != nil {
		return nil, err
	}
	v.ReadOnly = readOnly != 0
	v.FullAccess = fullAccess != 0
	v.CancelRequested = cancelReq != 0
	if v.LeaseUntil != "" {
		if t, perr := time.Parse(time.RFC3339, v.LeaseUntil); perr == nil && t.After(now) {
			v.LeaseActive = true
		}
	}
	v.annotate(now)
	return &v, nil
}

// annotate derives stage + attention from the row as of now.
func (v *dispatchTaskView) annotate(now time.Time) {
	stage, att := dispatch.AssessAttention(&dispatch.Task{
		ID: v.ID, Status: dispatch.Status(v.Status), ErrorClass: v.ErrorClass,
		TokenBudget: v.TokenBudget, TokenUsed: v.TokenUsed,
		IterBudget: v.IterBudget, IterUsed: v.IterUsed,
		ProgressAt: v.ProgressAt, LeaseUntil: v.LeaseUntil,
		WakeAt: v.WakeAt, DeadlineAt: v.DeadlineAt, DeliveredAt: v.DeliveredAt,
		CreatedAt: v.CreatedAt, StartedAt: v.StartedAt,
		FinishedAt: v.FinishedAt, UpdatedAt: v.UpdatedAt,
	}, now)
	v.Stage = string(stage)
	v.Attention = att
}

// enrich fills waiting_reason + pending-outbox count for one view.
func (s *Server) enrichDispatchTask(v *dispatchTaskView) {
	if v.Status == "waiting_input" || v.Status == "waiting_approval" {
		v.WaitingReason = s.waitingReason(v.ID)
	}
	if s.dispatchTableExists("outbox") {
		_ = s.Store.DB().QueryRow(`SELECT COUNT(*) FROM outbox WHERE task_id=? AND status='pending'`,
			v.ID).Scan(&v.OutboxPending)
	}
}

func (s *Server) dispatchTableExists(name string) bool {
	var n int
	_ = s.Store.DB().QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&n)
	return n > 0
}

// waitingReason extracts the latest question/approval text recorded
// for a parked task from its inbox events.
func (s *Server) waitingReason(taskID string) string {
	var payload string
	err := s.Store.DB().QueryRow(
		`SELECT payload_json FROM inbox WHERE task_id=? AND kind IN ('question','approval_request')
		 ORDER BY id DESC LIMIT 1`, taskID).Scan(&payload)
	if err != nil {
		return ""
	}
	env, err := dispatch.ParseEnvelope(payload)
	if err != nil || len(env.Data) == 0 {
		return ""
	}
	var data struct {
		Question string `json:"question"`
		Action   struct {
			Summary string `json:"summary"`
		} `json:"action"`
	}
	if json.Unmarshal(env.Data, &data) != nil {
		return ""
	}
	if data.Question != "" {
		return data.Question
	}
	return data.Action.Summary
}

var dispatchStatuses = []string{
	"queued", "running", "waiting_input", "waiting_approval",
	"paused", "done", "failed", "cancelled",
}

// GET /api/dispatch/overview?limit=&account_id=&status=
// One payload for the 調度總覽 page: summary counts, today's token
// ledger + per-account budget/reserve, proactive bucket, read-only
// switch states, the task list (active first, then newest), and the
// attention list (needs-human first; see dispatch.AssessAttention).
// Every task carries its derived stage; attention ignores the
// status filter and task limit so urgent work is never truncated
// away (account filter still applies).
func (s *Server) dispatchOverview(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	today := dispatch.ProactiveDate(now)
	accountID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	statusFilter := strings.TrimSpace(r.URL.Query().Get("status"))

	stageCounts := map[string]int{}
	for _, st := range dispatch.Stages {
		stageCounts[string(st)] = 0
	}
	out := map[string]any{
		"generated_at": now.UTC().Format(time.RFC3339),
		"settings":     s.dispatchSettingsView(),
		"tasks":        []any{},
		"attention":    []any{},
	}
	summary := map[string]any{
		"status_counts":   map[string]int{},
		"total":           0,
		"today":           today,
		"ledger_tokens":   int64(0),
		"ledger_by_cat":   map[string]int64{},
		"accounts":        []any{},
		"proactive":       map[string]any{"today_count": 0, "daily_cap": 0},
		"outbox_pending":  0,
		"inbox_pending":   0,
		"stage_counts":    stageCounts,
		"attention_count": 0,
	}
	out["summary"] = summary
	if !s.dispatchTableExists("agent_tasks") {
		// Untouched install: registry tables are created lazily.
		writeJSON(w, 200, out)
		return
	}
	db := s.Store.DB()

	// Status counts (respecting the account filter).
	counts := map[string]int{}
	for _, st := range dispatchStatuses {
		counts[st] = 0
	}
	q := `SELECT status,COUNT(*) FROM agent_tasks`
	var args []any
	if accountID != "" {
		q += ` WHERE account_id=?`
		args = append(args, accountID)
	}
	q += ` GROUP BY status`
	if rows, err := db.Query(q, args...); err == nil {
		total := 0
		for rows.Next() {
			var st string
			var n int
			if rows.Scan(&st, &n) == nil {
				counts[st] = n
				total += n
			}
		}
		rows.Close()
		summary["status_counts"] = counts
		summary["total"] = total
	}

	// Stage counts over every task (account filter only): same
	// derivation as dispatch.StageOf, in SQL so the page header
	// never depends on the truncated task list.
	sq := `SELECT CASE
		WHEN status='waiting_approval' THEN 'waiting_approval'
		WHEN status='waiting_input' THEN 'waiting_input'
		WHEN status='paused' AND (error_class='budget'
			OR (token_budget>0 AND token_used>=token_budget)
			OR (iter_budget>0 AND iter_used>=iter_budget)) THEN 'waiting_budget'
		WHEN status='paused' THEN 'waiting_input'
		WHEN status='running' THEN 'running'
		WHEN status='queued' THEN 'queued'
		WHEN status IN ('done','failed','cancelled') THEN 'finished'
		ELSE 'unknown' END AS stage, COUNT(*) FROM agent_tasks`
	var sargs []any
	if accountID != "" {
		sq += ` WHERE account_id=?`
		sargs = append(sargs, accountID)
	}
	sq += ` GROUP BY stage`
	if rows, err := db.Query(sq, sargs...); err == nil {
		for rows.Next() {
			var st string
			var n int
			if rows.Scan(&st, &n) == nil {
				stageCounts[st] = n
			}
		}
		rows.Close()
		summary["stage_counts"] = stageCounts
	}

	// Today's token ledger.
	if s.dispatchTableExists("dispatch_token_ledger") {
		byCat := map[string]int64{}
		var total int64
		lq := `SELECT category,COALESCE(SUM(tokens),0) FROM dispatch_token_ledger WHERE day=?`
		largs := []any{today}
		if accountID != "" {
			lq += ` AND account_id=?`
			largs = append(largs, accountID)
		}
		lq += ` GROUP BY category`
		if rows, err := db.Query(lq, largs...); err == nil {
			for rows.Next() {
				var cat string
				var n int64
				if rows.Scan(&cat, &n) == nil {
					byCat[cat] = n
					total += n
				}
			}
			rows.Close()
		}
		summary["ledger_tokens"] = total
		summary["ledger_by_cat"] = byCat
	}

	// Per-account daily budget / foreground reserve / background room.
	summary["accounts"] = s.dispatchAccountBudgets(today, accountID)

	// Unified proactive bucket (audit M6 prefixes, via registry).
	if reg, err := dispatch.NewRegistry(db); err == nil {
		capN := dispatch.DefaultProactiveCap
		if n, perr := strconv.Atoi(strings.TrimSpace(s.Store.GetSetting("dispatch_proactive_daily_cap"))); perr == nil {
			capN = dispatch.ClampProactiveCap(n)
		}
		proactive := map[string]any{"daily_cap": capN, "today_count": 0}
		if accountID != "" {
			proactive["today_count"] = reg.ProactiveCountToday(accountID, today)
		} else if accts, ok := summary["accounts"].([]map[string]any); ok {
			total := 0
			for _, a := range accts {
				if id, _ := a["account_id"].(string); id != "" {
					total += reg.ProactiveCountToday(id, today)
				}
			}
			proactive["today_count"] = total
		}
		summary["proactive"] = proactive
	}

	for _, p := range []struct{ key, table string }{
		{"outbox_pending", "outbox"}, {"inbox_pending", "inbox"},
	} {
		if s.dispatchTableExists(p.table) {
			var n int
			_ = db.QueryRow(`SELECT COUNT(*) FROM ` + p.table + ` WHERE status='pending'`).Scan(&n)
			summary[p.key] = n
		}
	}

	// Task list: active/waiting first, then newest.
	tq := `SELECT ` + dispatchTaskCols + ` FROM agent_tasks`
	var targs []any
	var where []string
	if accountID != "" {
		where = append(where, `account_id=?`)
		targs = append(targs, accountID)
	}
	if statusFilter != "" {
		where = append(where, `status=?`)
		targs = append(targs, statusFilter)
	}
	if len(where) > 0 {
		tq += ` WHERE ` + strings.Join(where, " AND ")
	}
	tq += ` ORDER BY CASE status
		WHEN 'running' THEN 0 WHEN 'waiting_approval' THEN 1 WHEN 'waiting_input' THEN 2
		WHEN 'queued' THEN 3 WHEN 'paused' THEN 4 ELSE 5 END,
		created_at DESC LIMIT ?`
	targs = append(targs, limitParam(r, 200))
	rows, err := db.Query(tq, targs...)
	if err != nil {
		writeErr(w, err)
		return
	}
	defer rows.Close()
	tasks := []*dispatchTaskView{}
	for rows.Next() {
		v, err := scanDispatchTask(rows, now)
		if err != nil {
			writeErr(w, err)
			return
		}
		tasks = append(tasks, v)
	}
	if err := rows.Err(); err != nil {
		writeErr(w, err)
		return
	}
	for _, v := range tasks {
		s.enrichDispatchTask(v)
	}
	out["tasks"] = tasks

	// Attention list: candidates are every possibly-needs-human row
	// (delivered terminal work can never re-enter), oldest first
	// within the urgent statuses so the cap keeps the longest
	// waiting; AssessAttention + SortAttention decide the rest.
	aq := `SELECT ` + dispatchTaskCols + ` FROM agent_tasks WHERE
		(status IN ('waiting_approval','waiting_input','paused','running','queued')
		 OR (status IN ('failed','done') AND delivered_at=''))`
	var aargs []any
	if accountID != "" {
		aq += ` AND account_id=?`
		aargs = append(aargs, accountID)
	}
	aq += ` ORDER BY CASE status
		WHEN 'waiting_approval' THEN 0 WHEN 'waiting_input' THEN 1
		WHEN 'failed' THEN 2 WHEN 'paused' THEN 3
		WHEN 'running' THEN 4 WHEN 'queued' THEN 5 ELSE 6 END,
		created_at ASC LIMIT 500`
	attention := []*dispatchTaskView{}
	if arows, aerr := db.Query(aq, aargs...); aerr == nil {
		items := []dispatch.AttentionItem{}
		byID := map[string]*dispatchTaskView{}
		for arows.Next() {
			v, serr := scanDispatchTask(arows, now)
			if serr != nil || v.Attention == nil {
				continue
			}
			byID[v.ID] = v
			items = append(items, dispatch.AttentionItem{
				Task:  &dispatch.Task{ID: v.ID, CreatedAt: v.CreatedAt},
				Stage: dispatch.Stage(v.Stage), Attention: v.Attention,
			})
		}
		arows.Close()
		dispatch.SortAttention(items)
		for _, it := range items {
			v := byID[it.Task.ID]
			s.enrichDispatchTask(v)
			attention = append(attention, v)
		}
	}
	out["attention"] = attention
	summary["attention_count"] = len(attention)
	writeJSON(w, 200, out)
}

// dispatchAccountBudgets renders, per account, the configured daily
// budget (or the guard's safe default), today's ledger use, active
// reservations, the 20% foreground reserve and remaining background
// room — same arithmetic as dispatch.GuardDispatch.
func (s *Server) dispatchAccountBudgets(today, accountID string) []map[string]any {
	db := s.Store.DB()
	q := `SELECT id,COALESCE(name,''),COALESCE(daily_token_budget,0) FROM accounts`
	var args []any
	if accountID != "" {
		q += ` WHERE id=?`
		args = append(args, accountID)
	}
	q += ` ORDER BY id`
	rows, err := db.Query(q, args...)
	if err != nil {
		return []map[string]any{}
	}
	type acct struct {
		id, name string
		budget   int64
	}
	var accts []acct
	for rows.Next() {
		var a acct
		if rows.Scan(&a.id, &a.name, &a.budget) == nil {
			accts = append(accts, a)
		}
	}
	rows.Close()
	out := []map[string]any{}
	for _, a := range accts {
		var used, reserved int64
		if s.dispatchTableExists("dispatch_token_ledger") {
			_ = db.QueryRow(`SELECT COALESCE(SUM(tokens),0) FROM dispatch_token_ledger
				WHERE account_id=? AND day=?`, a.id, today).Scan(&used)
		}
		_ = db.QueryRow(`SELECT COALESCE(SUM(MAX(token_budget-token_used,0)),0) FROM agent_tasks
			WHERE account_id=? AND status IN ('queued','running','waiting_input','waiting_approval','paused')`,
			a.id).Scan(&reserved)
		effective := a.budget
		source := "configured"
		if effective <= 0 {
			effective = dispatch.DefaultDailyTokenBudget
			source = "default"
		}
		out = append(out, map[string]any{
			"account_id":           a.id,
			"name":                 a.name,
			"daily_budget":         a.budget,
			"effective_budget":     effective,
			"budget_source":        source,
			"used_today":           used,
			"reserved_active":      reserved,
			"foreground_reserve":   dispatch.ForegroundReserveTokens(a.budget),
			"background_remaining": dispatch.DailyBackgroundRemaining(a.budget, used),
		})
	}
	return out
}

// GET /api/dispatch/tasks/{id}: detail with brief goal/criteria,
// result/error, checkpoints, transition events and pending delivery.
func (s *Server) dispatchTaskDetail(w http.ResponseWriter, r *http.Request) {
	if !s.dispatchTableExists("agent_tasks") {
		writeJSON(w, 404, map[string]any{"error": "task not found"})
		return
	}
	db := s.Store.DB()
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	id := r.PathValue("id")
	row := db.QueryRow(`SELECT `+dispatchTaskCols+` FROM agent_tasks WHERE id=?`, id)
	v, err := scanDispatchTask(row, now)
	if err == sql.ErrNoRows {
		writeJSON(w, 404, map[string]any{"error": "task not found"})
		return
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	if v.Status == "waiting_input" || v.Status == "waiting_approval" {
		v.WaitingReason = s.waitingReason(v.ID)
	}
	var briefJSON, allowJSON, resultSummary, resultRef, errorText string
	_ = db.QueryRow(`SELECT brief_json,tool_allowlist_json,result_summary,result_ref,error_text
		FROM agent_tasks WHERE id=?`, id).Scan(&briefJSON, &allowJSON, &resultSummary, &resultRef, &errorText)
	var brief struct {
		Goal         string   `json:"goal"`
		DoneCriteria string   `json:"done_criteria"`
		OutputFormat string   `json:"output_format"`
		TopicTags    []string `json:"topic_tags"`
	}
	_ = json.Unmarshal([]byte(briefJSON), &brief)
	var allowlist []string
	_ = json.Unmarshal([]byte(allowJSON), &allowlist)

	detail := map[string]any{
		"task":           v,
		"goal":           brief.Goal,
		"done_criteria":  brief.DoneCriteria,
		"output_format":  brief.OutputFormat,
		"topic_tags":     brief.TopicTags,
		"tool_allowlist": allowlist,
		"result_summary": resultSummary,
		"result_ref":     resultRef,
		"error_text":     errorText,
		"children":       []any{},
		"steps":          []any{},
		"events":         []any{},
	}
	if s.dispatchTableExists("outbox") {
		_ = db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE task_id=? AND status='pending'`,
			id).Scan(&v.OutboxPending)
	}
	if rows, err := queryMaps(db, `SELECT id,title,kind,status FROM agent_tasks
		WHERE parent_task_id=? ORDER BY created_at ASC`, id); err == nil {
		detail["children"] = rows
	}
	if s.dispatchTableExists("task_steps") {
		if rows, err := queryMaps(db, `SELECT step_name,seq,output_summary,error_text,token_used,created_at
			FROM task_steps WHERE task_id=? ORDER BY seq ASC, created_at ASC LIMIT 200`, id); err == nil {
			detail["steps"] = rows
		}
	}
	if s.dispatchTableExists("task_events") {
		if rows, err := queryMaps(db, `SELECT from_status,to_status,kind,detail,created_at
			FROM task_events WHERE task_id=? ORDER BY id ASC LIMIT 200`, id); err == nil {
			detail["events"] = rows
		}
	}
	writeJSON(w, 200, detail)
}

// POST /api/dispatch/tasks/{id}/cancel: registry RequestCancel —
// queued/waiting/paused cancel immediately; a running task gets
// cancel_requested set and its executor checkpoints then cancels at
// the next step boundary (no hard interrupt from the admin backend).
func (s *Server) dispatchTaskCancel(w http.ResponseWriter, r *http.Request) {
	if !s.dispatchTableExists("agent_tasks") {
		writeJSON(w, 404, map[string]any{"error": "task not found"})
		return
	}
	reg, err := dispatch.NewRegistry(s.Store.DB())
	if err != nil {
		writeErr(w, err)
		return
	}
	t, err := reg.RequestCancel(r.PathValue("id"), "cancelled from admin dispatch overview")
	if err == dispatch.ErrNotFound {
		writeJSON(w, 404, map[string]any{"error": "task not found"})
		return
	}
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{
		"ok": true, "task_id": t.ID, "status": string(t.Status),
		"cancel_requested": t.CancelRequested,
	})
}
