package store

import (
	"database/sql"
	"strings"
)

// AgentJob represents one top-level agent run tracked for live monitoring.
type AgentJob struct {
	ID             string `json:"id"`
	AccountID      string `json:"account_id"`
	ChatID         int64  `json:"chat_id"`
	ChatTitle      string `json:"chat_title"`
	TriggerSource  string `json:"trigger_source"`
	UserPrompt     string `json:"user_prompt"`
	Status         string `json:"status"` // running | waiting_input | canceling | done | failed | canceled
	IterationCount int    `json:"iteration_count"`
	ToolCallCount  int    `json:"tool_call_count"`
	MemoryEdits    int    `json:"memory_edits"`
	ContextTokens  int    `json:"context_tokens"`
	FinalReply     string `json:"final_reply"`
	ErrorText      string `json:"error_text"`
	StartedAt      string `json:"started_at"`
	UpdatedAt      string `json:"updated_at"`
	FinishedAt     string `json:"finished_at"`
}

// AgentJobStep represents one ReAct loop event within an AgentJob.
type AgentJobStep struct {
	ID         int64  `json:"id"`
	JobID      string `json:"job_id"`
	Seq        int    `json:"seq"`
	Iteration  int    `json:"iteration"`
	Kind       string `json:"kind"` // model_start | model_end | tool_start | tool_end | assistant_text | status | error
	ToolName   string `json:"tool_name"`
	Summary    string `json:"summary"`
	Reasoning  string `json:"reasoning,omitempty"`
	DurationMS int64  `json:"duration_ms"`
	IsError    bool   `json:"is_error"`
	CreatedAt  string `json:"created_at"`
}

func (s *Store) CreateAgentJob(j AgentJob) error {
	now := Now()
	if j.StartedAt == "" {
		j.StartedAt = now
	}
	if j.UpdatedAt == "" {
		j.UpdatedAt = now
	}
	if j.Status == "" {
		j.Status = "running"
	}
	_, err := s.db.Exec(`INSERT INTO agent_jobs(
		id,account_id,chat_id,chat_title,trigger_source,user_prompt,
		status,iteration_count,tool_call_count,memory_edits,context_tokens,final_reply,error_text,
		started_at,updated_at,finished_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		j.ID, j.AccountID, j.ChatID, j.ChatTitle, j.TriggerSource, j.UserPrompt,
		j.Status, j.IterationCount, j.ToolCallCount, j.MemoryEdits, j.ContextTokens, j.FinalReply, j.ErrorText,
		j.StartedAt, j.UpdatedAt, j.FinishedAt)
	return err
}

func (s *Store) UpdateAgentJob(j AgentJob) error {
	if j.UpdatedAt == "" {
		j.UpdatedAt = Now()
	}
	_, err := s.db.Exec(`UPDATE agent_jobs
		SET status=?,iteration_count=?,tool_call_count=?,memory_edits=MAX(memory_edits,?),context_tokens=MAX(context_tokens,?),final_reply=?,error_text=?,updated_at=?,finished_at=?
		WHERE id=?`,
		j.Status, j.IterationCount, j.ToolCallCount, j.MemoryEdits, j.ContextTokens, j.FinalReply, j.ErrorText, j.UpdatedAt, j.FinishedAt, j.ID)
	return err
}

func (s *Store) AppendAgentJobStep(step AgentJobStep) (AgentJobStep, error) {
	if step.CreatedAt == "" {
		step.CreatedAt = Now()
	}
	isErr := 0
	if step.IsError {
		isErr = 1
	}
	res, err := s.db.Exec(`INSERT INTO agent_job_steps(
		job_id,seq,iteration,kind,tool_name,summary,reasoning,duration_ms,is_error,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?)`,
		step.JobID, step.Seq, step.Iteration, step.Kind, step.ToolName,
		step.Summary, step.Reasoning, step.DurationMS, isErr, step.CreatedAt)
	if err != nil {
		return step, err
	}
	step.ID, _ = res.LastInsertId()
	return step, nil
}

func (s *Store) ListAgentJobs(limit int, status string) ([]AgentJob, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	status = strings.TrimSpace(status)
	var (
		rows *sql.Rows
		err  error
	)
	if status != "" {
		rows, err = s.db.Query(`SELECT id,account_id,chat_id,chat_title,trigger_source,user_prompt,
			status,iteration_count,tool_call_count,memory_edits,context_tokens,final_reply,error_text,started_at,updated_at,finished_at
			FROM agent_jobs WHERE status=? ORDER BY started_at DESC LIMIT ?`, status, limit)
	} else {
		rows, err = s.db.Query(`SELECT id,account_id,chat_id,chat_title,trigger_source,user_prompt,
			status,iteration_count,tool_call_count,memory_edits,context_tokens,final_reply,error_text,started_at,updated_at,finished_at
			FROM agent_jobs ORDER BY started_at DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AgentJob{}
	for rows.Next() {
		var j AgentJob
		if err := rows.Scan(&j.ID, &j.AccountID, &j.ChatID, &j.ChatTitle, &j.TriggerSource, &j.UserPrompt,
			&j.Status, &j.IterationCount, &j.ToolCallCount, &j.MemoryEdits, &j.ContextTokens, &j.FinalReply, &j.ErrorText,
			&j.StartedAt, &j.UpdatedAt, &j.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *Store) GetAgentJob(id string) (*AgentJob, []AgentJobStep, error) {
	var j AgentJob
	err := s.db.QueryRow(`SELECT id,account_id,chat_id,chat_title,trigger_source,user_prompt,
		status,iteration_count,tool_call_count,memory_edits,context_tokens,final_reply,error_text,started_at,updated_at,finished_at
		FROM agent_jobs WHERE id=?`, id).Scan(
		&j.ID, &j.AccountID, &j.ChatID, &j.ChatTitle, &j.TriggerSource, &j.UserPrompt,
		&j.Status, &j.IterationCount, &j.ToolCallCount, &j.MemoryEdits, &j.ContextTokens, &j.FinalReply, &j.ErrorText,
		&j.StartedAt, &j.UpdatedAt, &j.FinishedAt)
	if err != nil {
		return nil, nil, err
	}
	rows, err := s.db.Query(`SELECT id,job_id,seq,iteration,kind,tool_name,summary,reasoning,duration_ms,is_error,created_at
		FROM agent_job_steps WHERE job_id=? ORDER BY seq ASC, id ASC`, id)
	if err != nil {
		return &j, nil, err
	}
	defer rows.Close()
	steps := []AgentJobStep{}
	for rows.Next() {
		var st AgentJobStep
		var isErr int
		if err := rows.Scan(&st.ID, &st.JobID, &st.Seq, &st.Iteration, &st.Kind, &st.ToolName,
			&st.Summary, &st.Reasoning, &st.DurationMS, &isErr, &st.CreatedAt); err != nil {
			return &j, nil, err
		}
		st.IsError = isErr != 0
		steps = append(steps, st)
	}
	return &j, steps, rows.Err()
}

// IncrementAgentJobMemoryEdits atomically bumps memory_edits on an agent job.
func (s *Store) IncrementAgentJobMemoryEdits(jobID string, delta int) {
	if jobID == "" || delta <= 0 {
		return
	}
	_, _ = s.db.Exec(`UPDATE agent_jobs SET memory_edits=memory_edits+?, updated_at=? WHERE id=?`, delta, Now(), jobID)
}

// UpdateAgentJobContextTokens records the peak prompt/context token count for a job.
func (s *Store) UpdateAgentJobContextTokens(jobID string, tokens int) {
	if jobID == "" || tokens <= 0 {
		return
	}
	_, _ = s.db.Exec(`UPDATE agent_jobs SET context_tokens=MAX(context_tokens,?), updated_at=? WHERE id=?`, tokens, Now(), jobID)
}

// FailStaleRunningJobs marks any jobs left in running/waiting_input from a
// previous process crash or restart as failed.
func (s *Store) FailStaleRunningJobs(reason string) (int64, error) {
	if reason == "" {
		reason = "interrupted by service restart"
	}
	now := Now()
	res, err := s.db.Exec(`UPDATE agent_jobs
		SET status='failed', error_text=CASE WHEN error_text='' THEN ? ELSE error_text END,
			updated_at=?, finished_at=?
		WHERE status IN ('running','waiting_input','canceling')`, reason, now, now)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// PruneOldAgentJobs keeps only the most recent keep jobs and removes older
// jobs and their steps so SQLite stays compact and fast.
func (s *Store) PruneOldAgentJobs(keep int) error {
	if keep <= 0 {
		keep = 500
	}
	_, err := s.db.Exec(`DELETE FROM agent_job_steps WHERE job_id IN (
		SELECT id FROM agent_jobs ORDER BY started_at DESC LIMIT -1 OFFSET ?
	)`, keep)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`DELETE FROM agent_jobs WHERE id IN (
		SELECT id FROM agent_jobs ORDER BY started_at DESC LIMIT -1 OFFSET ?
	)`, keep)
	return err
}
