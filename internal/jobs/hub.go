// Package jobs tracks active and recent agent runs with per-loop step
// persistence, live cancellation, secret redaction, and SSE fan-out.
package jobs

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"sync"

	"tgagent/internal/store"
)

// Event is pushed to SSE subscribers whenever a job or step changes.
type Event struct {
	Type string              `json:"type"` // job_started | job_updated | job_finished | step
	Job  *store.AgentJob     `json:"job,omitempty"`
	Step *store.AgentJobStep `json:"step,omitempty"`
}

type activeJob struct {
	cancel context.CancelFunc
	job    store.AgentJob
	seq    int
	// cancelRequested is set by the first CancelJob call so repeated
	// clicks do not append duplicate "手動中止" steps.
	cancelRequested bool
}

// Hub coordinates job persistence, active cancellation, and SSE broadcast.
type Hub struct {
	store *store.Store

	mu     sync.Mutex
	active map[string]*activeJob
	subs   map[chan Event]struct{}
	starts int
}

func New(st *store.Store) *Hub {
	return &Hub{
		store:  st,
		active: make(map[string]*activeJob),
		subs:   make(map[chan Event]struct{}),
	}
}

// RecoverStale marks any running/waiting_input jobs left over from a previous
// crashed or restarted process as failed.
func (h *Hub) RecoverStale() (int64, error) {
	if h == nil || h.store == nil {
		return 0, nil
	}
	return h.store.FailStaleRunningJobs("interrupted by service restart")
}

// StartJob persists a new running job, attaches a cancellable child context,
// and broadcasts a job_started event.
func (h *Hub) StartJob(parent context.Context, j store.AgentJob) (context.Context, string) {
	if parent == nil {
		parent = context.Background()
	}
	if h == nil {
		return parent, j.ID
	}
	now := store.Now()
	j.Status = "running"
	j.StartedAt = now
	j.UpdatedAt = now
	j.FinishedAt = ""
	j.UserPrompt = TruncateRunes(RedactText(j.UserPrompt), 400)
	j.ChatTitle = TruncateRunes(strings.TrimSpace(j.ChatTitle), 120)

	ctx, cancel := context.WithCancel(parent)
	aj := &activeJob{cancel: cancel, job: j}

	h.mu.Lock()
	h.active[j.ID] = aj
	h.starts++
	shouldPrune := h.starts%50 == 0
	h.mu.Unlock()

	if h.store != nil {
		_ = h.store.CreateAgentJob(j)
		if shouldPrune {
			go func() { _ = h.store.PruneOldAgentJobs(500) }()
		}
	}
	jobCopy := j
	h.broadcast(Event{Type: "job_started", Job: &jobCopy})
	return ctx, j.ID
}

// RecordStep appends one ReAct loop step, updates job counters/updated_at,
// and broadcasts the step (plus job_updated when counters change).
// RecordStep appends one ReAct loop step without reasoning.
func (h *Hub) RecordStep(jobID string, iteration int, kind, toolName, summary string, durationMS int64, isError bool) {
	h.RecordStepWithReasoning(jobID, iteration, kind, toolName, summary, "", durationMS, isError)
}

// RecordStepWithReasoning appends one ReAct loop step with optional inner-thought reasoning (admin-only).
func (h *Hub) RecordStepWithReasoning(jobID string, iteration int, kind, toolName, summary, reasoning string, durationMS int64, isError bool) {
	if h == nil || jobID == "" {
		return
	}
	limit := 600
	if strings.HasPrefix(kind, "plan_") {
		// Plan events carry the plan list, step results and replan
		// details that the admin job page shows in full.
		limit = 4000
	}
	cleanSummary := TruncateRunes(RedactToolSummary(toolName, summary), limit)
	cleanReasoning := ""
	if strings.TrimSpace(reasoning) != "" {
		cleanReasoning = TruncateRunes(RedactText(strings.TrimSpace(reasoning)), 4000)
	}
	now := store.Now()

	var (
		seq          int
		updatedJob   *store.AgentJob
		countersBump bool
	)
	h.mu.Lock()
	if aj, ok := h.active[jobID]; ok {
		aj.seq++
		seq = aj.seq
		aj.job.UpdatedAt = now
		if iteration > aj.job.IterationCount {
			aj.job.IterationCount = iteration
			countersBump = true
		}
		if kind == "tool_start" {
			aj.job.ToolCallCount++
			countersBump = true
		}
		cp := aj.job
		updatedJob = &cp
	}
	h.mu.Unlock()

	step := store.AgentJobStep{
		JobID:      jobID,
		Seq:        seq,
		Iteration:  iteration,
		Kind:       kind,
		ToolName:   toolName,
		Summary:    cleanSummary,
		Reasoning:  cleanReasoning,
		DurationMS: durationMS,
		IsError:    isError,
		CreatedAt:  now,
	}
	if h.store != nil {
		if saved, err := h.store.AppendAgentJobStep(step); err == nil {
			step = saved
		}
		if updatedJob != nil {
			_ = h.store.UpdateAgentJob(*updatedJob)
		}
	}
	stepCopy := step
	h.broadcast(Event{Type: "step", Step: &stepCopy, Job: updatedJob})
	if countersBump && updatedJob != nil {
		h.broadcast(Event{Type: "job_updated", Job: updatedJob})
	}
}

// RecordMemoryEdit increments memory_edits on an active job (Q7/Letta metrics).
func (h *Hub) RecordMemoryEdit(jobID string, delta int) {
	if h == nil || jobID == "" || delta <= 0 {
		return
	}
	var updated *store.AgentJob
	h.mu.Lock()
	if aj, ok := h.active[jobID]; ok {
		aj.job.MemoryEdits += delta
		aj.job.UpdatedAt = store.Now()
		cp := aj.job
		updated = &cp
	}
	h.mu.Unlock()
	if h.store != nil {
		h.store.IncrementAgentJobMemoryEdits(jobID, delta)
	}
	if updated != nil {
		h.broadcast(Event{Type: "job_updated", Job: updated})
	}
}

// RecordContextTokens updates peak context_tokens on an active job.
func (h *Hub) RecordContextTokens(jobID string, tokens int) {
	if h == nil || jobID == "" || tokens <= 0 {
		return
	}
	var updated *store.AgentJob
	h.mu.Lock()
	if aj, ok := h.active[jobID]; ok && tokens > aj.job.ContextTokens {
		aj.job.ContextTokens = tokens
		aj.job.UpdatedAt = store.Now()
		cp := aj.job
		updated = &cp
	}
	h.mu.Unlock()
	if h.store != nil {
		h.store.UpdateAgentJobContextTokens(jobID, tokens)
	}
	if updated != nil {
		h.broadcast(Event{Type: "job_updated", Job: updated})
	}
}

// SetCursorAgent records the remote Cursor agent id, run id, and URL on an active job.
func (h *Hub) SetCursorAgent(jobID, agentID, runID, agentURL string) {
	if h == nil || jobID == "" {
		return
	}
	var updated *store.AgentJob
	h.mu.Lock()
	if aj, ok := h.active[jobID]; ok {
		aj.job.CursorAgentID = agentID
		aj.job.CursorRunID = runID
		aj.job.CursorAgentURL = agentURL
		aj.job.UpdatedAt = store.Now()
		cp := aj.job
		updated = &cp
	}
	h.mu.Unlock()
	if h.store != nil {
		_ = h.store.UpdateAgentJobCursor(jobID, agentID, runID, agentURL)
	}
	if updated != nil {
		h.broadcast(Event{Type: "job_updated", Job: updated})
	}
}

// SetStatus transitions an active job's status (e.g. running <-> waiting_input).
func (h *Hub) SetStatus(jobID, status, note string) {
	if h == nil || jobID == "" {
		return
	}
	now := store.Now()
	var updated *store.AgentJob
	h.mu.Lock()
	if aj, ok := h.active[jobID]; ok {
		if aj.cancelRequested {
			// A cancel is pending: keep showing "canceling".
			h.mu.Unlock()
			return
		}
		if aj.job.Status == status {
			h.mu.Unlock()
			return
		}
		aj.job.Status = status
		aj.job.UpdatedAt = now
		cp := aj.job
		updated = &cp
	}
	h.mu.Unlock()
	if updated == nil {
		return
	}
	if h.store != nil {
		_ = h.store.UpdateAgentJob(*updated)
	}
	h.broadcast(Event{Type: "job_updated", Job: updated})
	if strings.TrimSpace(note) != "" {
		h.RecordStep(jobID, updated.IterationCount, "status", "", note, 0, false)
	}
}

// FinishJob marks an active job as done, failed, or canceled, removes it from
// the active map, persists final fields, and broadcasts job_finished.
func (h *Hub) FinishJob(jobID, status, finalReply, errText string) {
	if h == nil || jobID == "" {
		return
	}
	if status == "" {
		status = "done"
	}
	now := store.Now()
	var (
		finished *store.AgentJob
		cancel   context.CancelFunc
	)
	h.mu.Lock()
	if aj, ok := h.active[jobID]; ok {
		cancel = aj.cancel
		aj.job.Status = status
		aj.job.FinalReply = TruncateRunes(RedactText(finalReply), 500)
		aj.job.ErrorText = TruncateRunes(RedactText(errText), 500)
		aj.job.UpdatedAt = now
		aj.job.FinishedAt = now
		cp := aj.job
		finished = &cp
		delete(h.active, jobID)
	}
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if finished == nil {
		return
	}
	if h.store != nil {
		_ = h.store.UpdateAgentJob(*finished)
	}
	h.broadcast(Event{Type: "job_finished", Job: finished})
}

// CancelJob cancels an active running job's context. Returns true if the job
// was currently active.
func (h *Hub) CancelJob(jobID string) bool {
	if h == nil || jobID == "" {
		return false
	}
	h.mu.Lock()
	aj, ok := h.active[jobID]
	var cancel context.CancelFunc
	var updated *store.AgentJob
	repeat := false
	if ok {
		cancel = aj.cancel
		if aj.cancelRequested {
			repeat = true
		} else {
			aj.cancelRequested = true
			// Surface "canceling" right away so the admin UI shows the
			// request was accepted while the run unwinds.
			aj.job.Status = "canceling"
			aj.job.UpdatedAt = store.Now()
			cp := aj.job
			updated = &cp
		}
	}
	h.mu.Unlock()
	if !ok || cancel == nil {
		return false
	}
	if repeat {
		return true
	}
	if updated != nil && h.store != nil {
		_ = h.store.UpdateAgentJob(*updated)
	}
	h.RecordStep(jobID, 0, "status", "", "管理員從後台手動中止任務", 0, true)
	if updated != nil {
		h.broadcast(Event{Type: "job_updated", Job: updated})
	}
	cancel()
	return true
}

// IsActive reports whether jobID is currently running in memory.
func (h *Hub) IsActive(jobID string) bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.active[jobID]
	return ok
}

// Subscribe returns a buffered channel receiving live job events and an
// unsubscribe function that closes and removes the subscription.
func (h *Hub) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, 64)
	if h == nil {
		close(ch)
		return ch, func() {}
	}
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subs, ch)
			h.mu.Unlock()
			close(ch)
		})
	}
	return ch, unsub
}

func (h *Hub) broadcast(ev Event) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- ev:
		default:
			// Slow subscriber: drop event rather than blocking the agent loop.
		}
	}
}

func (h *Hub) ListJobs(limit int, status string) ([]store.AgentJob, error) {
	if h == nil || h.store == nil {
		return []store.AgentJob{}, nil
	}
	return h.store.ListAgentJobs(limit, status)
}

func (h *Hub) GetJob(id string) (*store.AgentJob, []store.AgentJobStep, error) {
	if h == nil || h.store == nil {
		return nil, nil, nil
	}
	return h.store.GetAgentJob(id)
}

// --- Redaction & truncation ---

var sensitiveTools = map[string]bool{
	"vault_set":            true,
	"vault_get":            true,
	"vault_delete":         true,
	"request_secret_input": true,
	"wallet_create":        true,
	"wallet_import":        true,
	"wallet_send":          true,
}

var (
	reJSONSecret = regexp.MustCompile(`(?i)("(?:password|passwd|secret|token|api_key|apikey|access_token|refresh_token|private_key|mnemonic|seed|passphrase|auth|authorization|cookie|session|credential|value)"\s*:\s*)"([^"\\]|\\.)*"`)
	reBearer     = regexp.MustCompile(`(?i)(Bearer\s+)[A-Za-z0-9._\-+/=]{8,}`)
	reAPIKey     = regexp.MustCompile(`\b(sk-[A-Za-z0-9_-]{12,}|ghp_[A-Za-z0-9]{20,}|glpat-[A-Za-z0-9_-]{12,}|AIza[0-9A-Za-z_-]{20,})\b`)
	reKVSecret   = regexp.MustCompile(`(?i)\b(password|passwd|secret|token|api_key|apikey|private_key)\s*[:=]\s*\S+`)
)

// RedactToolSummary redacts sensitive fields and masks sensitive tool payloads.
func RedactToolSummary(toolName, s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if sensitiveTools[strings.ToLower(strings.TrimSpace(toolName))] {
		var obj map[string]any
		if json.Unmarshal([]byte(s), &obj) == nil {
			safe := make(map[string]any, len(obj))
			for k, v := range obj {
				kl := strings.ToLower(k)
				switch kl {
				case "name", "domain", "kind", "label", "prompt", "reason", "service", "username", "fields", "chain", "asset", "to", "amount":
					safe[k] = v
				default:
					safe[k] = "[REDACTED]"
				}
			}
			if b, err := json.Marshal(safe); err == nil {
				return RedactText(string(b))
			}
		}
		return "[sensitive tool payload redacted]"
	}
	return RedactText(s)
}

// RedactText strips common credential/secret patterns from free-form text.
func RedactText(s string) string {
	if s == "" {
		return ""
	}
	s = reJSONSecret.ReplaceAllString(s, `$1"[REDACTED]"`)
	s = reBearer.ReplaceAllString(s, `$1[REDACTED]`)
	s = reAPIKey.ReplaceAllString(s, `[REDACTED]`)
	s = reKVSecret.ReplaceAllString(s, `$1=[REDACTED]`)
	return s
}

func TruncateRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}
