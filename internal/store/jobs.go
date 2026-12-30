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
	CursorAgentID  string `json:"cursor_agent_id,omitempty"`
	CursorRunID    string `json:"cursor_run_id,omitempty"`
	CursorAgentURL string `json:"cursor_agent_url,omitempty"`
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
		cursor_agent_id,cursor_run_id,cursor_agent_url,
		started_at,updated_at,finished_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		j.ID, j.AccountID, j.ChatID, j.ChatTitle, j.TriggerSource, j.UserPrompt,
		j.Status, j.IterationCount, j.ToolCallCount, j.MemoryEdits, j.ContextTokens, j.FinalReply, j.ErrorText,
		j.CursorAgentID, j.CursorRunID, j.CursorAgentURL,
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
			status,iteration_count,tool_call_count,memory_edits,context_tokens,final_reply,error_text,cursor_agent_id,cursor_run_id,cursor_agent_url,started_at,updated_at,finished_at
			FROM agent_jobs WHERE status=? ORDER BY started_at DESC LIMIT ?`, status, limit)
	} else {
		rows, err = s.db.Query(`SELECT id,account_id,chat_id,chat_title,trigger_source,user_prompt,
			status,iteration_count,tool_call_count,memory_edits,context_tokens,final_reply,error_text,cursor_agent_id,cursor_run_id,cursor_agent_url,started_at,updated_at,finished_at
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
			&j.CursorAgentID, &j.CursorRunID, &j.CursorAgentURL,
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
		status,iteration_count,tool_call_count,memory_edits,context_tokens,final_reply,error_text,cursor_agent_id,cursor_run_id,cursor_agent_url,started_at,updated_at,finished_at
		FROM agent_jobs WHERE id=?`, id).Scan(
		&j.ID, &j.AccountID, &j.ChatID, &j.ChatTitle, &j.TriggerSource, &j.UserPrompt,
		&j.Status, &j.IterationCount, &j.ToolCallCount, &j.MemoryEdits, &j.ContextTokens, &j.FinalReply, &j.ErrorText,
		&j.CursorAgentID, &j.CursorRunID, &j.CursorAgentURL,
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

// CursorAgent tracks a Cursor Cloud Agent launched by tgagent so follow-ups,
// reply-chain routing, and cancellation can find the exact remote agent.
type CursorAgent struct {
	AgentID       string `json:"agent_id"`
	JobID         string `json:"job_id"`
	AccountID     string `json:"account_id"`
	ChatID        int64  `json:"chat_id"`
	RunID         string `json:"run_id"`
	AgentURL      string `json:"agent_url"`
	Workspace     string `json:"workspace"`
	RepoURL       string `json:"repo_url"`
	Status        string `json:"status"` // running | idle | finished | failed | canceled
	TriggerMsgID  int    `json:"trigger_msg_id"`
	ProgressMsgID int    `json:"progress_msg_id"`
	FinalMsgID    int    `json:"final_msg_id"`
	PromptPreview string `json:"prompt_preview"`
	CreatedAt     string `json:"created_at"`
	UpdatedAt     string `json:"updated_at"`
}

// UpdateAgentJobCursor records the remote Cursor agent id, run id, and URL on an agent_job.
func (s *Store) UpdateAgentJobCursor(jobID, agentID, runID, agentURL string) error {
	if s == nil || jobID == "" {
		return nil
	}
	_, err := s.db.Exec(`UPDATE agent_jobs
		SET cursor_agent_id=?, cursor_run_id=?, cursor_agent_url=?, updated_at=?
		WHERE id=?`, agentID, runID, agentURL, Now(), jobID)
	return err
}

func (s *Store) UpsertCursorAgent(ca CursorAgent) error {
	if s == nil || strings.TrimSpace(ca.AgentID) == "" {
		return nil
	}
	now := Now()
	if ca.CreatedAt == "" {
		ca.CreatedAt = now
	}
	if ca.UpdatedAt == "" {
		ca.UpdatedAt = now
	}
	if ca.Status == "" {
		ca.Status = "running"
	}
	_, err := s.db.Exec(`INSERT INTO cursor_agents(
		agent_id,job_id,account_id,chat_id,run_id,agent_url,workspace,repo_url,
		status,trigger_msg_id,progress_msg_id,final_msg_id,prompt_preview,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(agent_id) DO UPDATE SET
			job_id=CASE WHEN excluded.job_id!='' THEN excluded.job_id ELSE cursor_agents.job_id END,
			run_id=CASE WHEN excluded.run_id!='' THEN excluded.run_id ELSE cursor_agents.run_id END,
			agent_url=CASE WHEN excluded.agent_url!='' THEN excluded.agent_url ELSE cursor_agents.agent_url END,
			status=excluded.status,
			progress_msg_id=CASE WHEN excluded.progress_msg_id>0 THEN excluded.progress_msg_id ELSE cursor_agents.progress_msg_id END,
			final_msg_id=CASE WHEN excluded.final_msg_id>0 THEN excluded.final_msg_id ELSE cursor_agents.final_msg_id END,
			updated_at=excluded.updated_at`,
		ca.AgentID, ca.JobID, ca.AccountID, ca.ChatID, ca.RunID, ca.AgentURL, ca.Workspace, ca.RepoURL,
		ca.Status, ca.TriggerMsgID, ca.ProgressMsgID, ca.FinalMsgID, ca.PromptPreview, ca.CreatedAt, ca.UpdatedAt)
	return err
}

func (s *Store) UpdateCursorAgentStatus(agentID, runID, status string) error {
	if s == nil || strings.TrimSpace(agentID) == "" {
		return nil
	}
	_, err := s.db.Exec(`UPDATE cursor_agents
		SET run_id=CASE WHEN ?!='' THEN ? ELSE run_id END, status=?, updated_at=?
		WHERE agent_id=?`, runID, runID, status, Now(), agentID)
	return err
}

func (s *Store) UpdateCursorAgentProgressMsg(agentID string, msgID int) error {
	if s == nil || strings.TrimSpace(agentID) == "" || msgID <= 0 {
		return nil
	}
	_, err := s.db.Exec(`UPDATE cursor_agents SET progress_msg_id=?, updated_at=? WHERE agent_id=?`, msgID, Now(), agentID)
	return err
}

func (s *Store) UpdateCursorAgentFinalMsgByJob(jobID string, msgID int) error {
	if s == nil || strings.TrimSpace(jobID) == "" || msgID <= 0 {
		return nil
	}
	_, err := s.db.Exec(`UPDATE cursor_agents SET final_msg_id=?, updated_at=? WHERE job_id=?`, msgID, Now(), jobID)
	return err
}

func (s *Store) GetCursorAgent(agentID string) (*CursorAgent, error) {
	if s == nil || strings.TrimSpace(agentID) == "" {
		return nil, sql.ErrNoRows
	}
	var ca CursorAgent
	err := s.db.QueryRow(`SELECT agent_id,job_id,account_id,chat_id,run_id,agent_url,workspace,repo_url,
		status,trigger_msg_id,progress_msg_id,final_msg_id,prompt_preview,created_at,updated_at
		FROM cursor_agents WHERE agent_id=?`, strings.TrimSpace(agentID)).Scan(
		&ca.AgentID, &ca.JobID, &ca.AccountID, &ca.ChatID, &ca.RunID, &ca.AgentURL, &ca.Workspace, &ca.RepoURL,
		&ca.Status, &ca.TriggerMsgID, &ca.ProgressMsgID, &ca.FinalMsgID, &ca.PromptPreview, &ca.CreatedAt, &ca.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &ca, nil
}

func (s *Store) FindCursorAgentByMsgID(accountID string, chatID int64, msgID int) (*CursorAgent, error) {
	if s == nil || msgID <= 0 {
		return nil, sql.ErrNoRows
	}
	var ca CursorAgent
	err := s.db.QueryRow(`SELECT agent_id,job_id,account_id,chat_id,run_id,agent_url,workspace,repo_url,
		status,trigger_msg_id,progress_msg_id,final_msg_id,prompt_preview,created_at,updated_at
		FROM cursor_agents
		WHERE account_id=? AND chat_id=? AND (trigger_msg_id=? OR progress_msg_id=? OR final_msg_id=?)
		ORDER BY updated_at DESC LIMIT 1`,
		accountID, chatID, msgID, msgID, msgID).Scan(
		&ca.AgentID, &ca.JobID, &ca.AccountID, &ca.ChatID, &ca.RunID, &ca.AgentURL, &ca.Workspace, &ca.RepoURL,
		&ca.Status, &ca.TriggerMsgID, &ca.ProgressMsgID, &ca.FinalMsgID, &ca.PromptPreview, &ca.CreatedAt, &ca.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &ca, nil
}

func (s *Store) ListChatCursorAgents(accountID string, chatID int64, limit int) ([]CursorAgent, error) {
	if s == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	rows, err := s.db.Query(`SELECT agent_id,job_id,account_id,chat_id,run_id,agent_url,workspace,repo_url,
		status,trigger_msg_id,progress_msg_id,final_msg_id,prompt_preview,created_at,updated_at
		FROM cursor_agents
		WHERE account_id=? AND chat_id=?
		ORDER BY updated_at DESC LIMIT ?`, accountID, chatID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CursorAgent
	for rows.Next() {
		var ca CursorAgent
		if err := rows.Scan(&ca.AgentID, &ca.JobID, &ca.AccountID, &ca.ChatID, &ca.RunID, &ca.AgentURL, &ca.Workspace, &ca.RepoURL,
			&ca.Status, &ca.TriggerMsgID, &ca.ProgressMsgID, &ca.FinalMsgID, &ca.PromptPreview, &ca.CreatedAt, &ca.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, ca)
	}
	return out, rows.Err()
}
