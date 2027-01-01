package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/dispatch"
	"tgagent/internal/secrets"
	"tgagent/internal/tools"
)

const (
	defaultMaxSubagentsPerAccount = 2 // dispatcher global concurrency cap
	maxSubagentNestingDepth       = 2 // dispatcher guard: depth ≤2
	subagentJobTimeout            = 5 * time.Minute
)

type subagentJob struct {
	id            string
	accountID     string
	chatID        int64
	chatType      string
	senderID      int64
	senderName    string
	fullAccess    bool
	readOnly      bool
	depth         int
	task          string
	expected      string
	toolAllowlist []string
}

type subagentManager struct {
	mu      sync.Mutex
	active  map[string]int
	queues  map[string][]*subagentJob
	baseCtx context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

func (s *Service) getSubagentManager() *subagentManager {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.subagents == nil {
		bctx, cancel := context.WithCancel(context.Background())
		s.subagents = &subagentManager{
			active:  map[string]int{},
			queues:  map[string][]*subagentJob{},
			baseCtx: bctx,
			cancel:  cancel,
		}
	}
	return s.subagents
}

func (s *Service) subagentConcurrencyCap() int {
	if s.MaxSubagentsPerAccount > 0 {
		return s.MaxSubagentsPerAccount
	}
	return defaultMaxSubagentsPerAccount
}

// WaitSubagents blocks until all launched background subagent goroutines exit.
func (s *Service) WaitSubagents() {
	s.mu.Lock()
	mgr := s.subagents
	dmgr := s.dispatchMgr
	s.mu.Unlock()
	if mgr != nil {
		mgr.wg.Wait()
	}
	if dmgr != nil {
		dmgr.Wait()
	}
}

// ShutdownSubagents cancels all running/queued background subagents and waits for them.
func (s *Service) ShutdownSubagents() {
	s.mu.Lock()
	mgr := s.subagents
	dmgr := s.dispatchMgr
	s.mu.Unlock()
	if mgr != nil {
		mgr.cancel()
		mgr.wg.Wait()
	}
	if dmgr != nil {
		dmgr.Stop()
	}
}

// spawnSubagent queues or immediately starts a scoped background subagent and
// returns its job_id without blocking the parent turn. With the dispatcher
// enabled (default) the task is persisted first, fed a context pack instead
// of the full chat history, and delivered back as a handoff; with the
// feature flag off it uses the legacy in-memory path below.
func (s *Service) spawnSubagent(ctx context.Context, tc core.ToolContext, task, expected string, readOnly bool, toolAllowlist []string, parentDepth int) (string, error) {
	if parentDepth >= maxSubagentNestingDepth {
		return "", fmt.Errorf("subagent refused: maximum nesting depth (%d) reached", maxSubagentNestingDepth)
	}
	if s.dispatcherEnabled() {
		brief := dispatch.Brief{
			Goal:          task,
			DoneCriteria:  expected,
			ReadOnly:      readOnly || tc.ReadOnly,
			FullAccess:    tc.FullAccess && !readOnly && !tc.ReadOnly,
			ToolAllowlist: toolAllowlist,
		}
		// Brief completeness is AND (goal + done_criteria +
		// output_format); run_subagent's expected output fills both.
		if brief.DoneCriteria == "" {
			brief.DoneCriteria = "完成任務並回報結果"
		}
		brief.OutputFormat = "摘要回報：做了什麼、結果、產出物引用、未完成或風險"
		return s.dispatchTaskTool(ctx, tc, brief, "subagent", parentDepth)
	}
	return s.spawnSubagentLegacy(tc, task, expected, readOnly, toolAllowlist, parentDepth)
}

func (s *Service) spawnSubagentLegacy(tc core.ToolContext, task, expected string, readOnly bool, toolAllowlist []string, parentDepth int) (string, error) {
	effectiveReadOnly := readOnly || tc.ReadOnly
	effectiveFullAccess := !effectiveReadOnly && tc.FullAccess

	job := &subagentJob{
		id:         "sub_" + secrets.NewID(),
		accountID:  tc.AccountID,
		chatID:     tc.ChatID,
		chatType:   tc.ChatType,
		senderID:   tc.SenderID,
		senderName: tc.SenderName,
		fullAccess: effectiveFullAccess,
		readOnly:   effectiveReadOnly,
		depth:      parentDepth + 1,
		task:       task,
		expected:   expected,
		// The flag-off legacy path gets the same default minimal
		// set / escape-hatch merge as dispatched tasks (audit H2):
		// inheriting full_access never means inheriting all tools.
		toolAllowlist: tools.MergeSubagentAllowlist(
			toolAllowlist, effectiveReadOnly, effectiveFullAccess, parentDepth+1),
	}

	mgr := s.getSubagentManager()
	capN := s.subagentConcurrencyCap()

	mgr.mu.Lock()
	status := "running"
	if mgr.active[job.accountID] < capN {
		mgr.active[job.accountID]++
		mgr.wg.Add(1)
		go s.runSubagentWorker(mgr, job)
	} else {
		mgr.queues[job.accountID] = append(mgr.queues[job.accountID], job)
		status = "queued"
	}
	mgr.mu.Unlock()

	if s.Store != nil {
		s.Store.LogChat("info", job.accountID, job.chatID,
			fmt.Sprintf("background subagent %s %s (depth=%d read_only=%v)", job.id, status, job.depth, job.readOnly))
	}

	resp, _ := json.Marshal(map[string]any{
		"job_id":    job.id,
		"status":    status,
		"read_only": job.readOnly,
		"depth":     job.depth,
		"message":   "Background subagent started. Its result will be injected into this chat automatically when finished.",
	})
	return string(resp), nil
}

func (s *Service) runSubagentWorker(mgr *subagentManager, first *subagentJob) {
	defer mgr.wg.Done()
	job := first
	for job != nil {
		s.executeSubagentJob(mgr.baseCtx, job)

		// Drain next queued job for this account under lock so concurrency cap holds.
		mgr.mu.Lock()
		q := mgr.queues[job.accountID]
		if len(q) > 0 && mgr.baseCtx.Err() == nil {
			next := q[0]
			if len(q) == 1 {
				delete(mgr.queues, job.accountID)
			} else {
				mgr.queues[job.accountID] = q[1:]
			}
			job = next
		} else {
			mgr.active[job.accountID]--
			if mgr.active[job.accountID] <= 0 {
				delete(mgr.active, job.accountID)
			}
			job = nil
		}
		mgr.mu.Unlock()
	}
}

func (s *Service) executeSubagentJob(baseCtx context.Context, job *subagentJob) {
	ctx, cancel := context.WithTimeout(baseCtx, subagentJobTimeout)
	defer cancel()

	acct, err := s.LoadAccount(job.accountID)
	if err != nil || !acct.Enabled {
		s.deliverSubagentResult(job, "", fmt.Errorf("account unavailable: %v", err))
		return
	}
	profile, err := s.LoadProfile(acct.ModelProfileID)
	if err != nil {
		s.deliverSubagentResult(job, "", fmt.Errorf("model profile unavailable: %v", err))
		return
	}

	prompt := fmt.Sprintf("Background subagent task (job_id=%s):\n%s", job.id, job.task)
	if job.expected != "" {
		prompt += "\nExpected deliverable:\n" + job.expected
	}
	if job.readOnly {
		prompt += "\nConstraint: read-only mode (do not modify files or external state)."
	} else {
		prompt += "\nShared Memory: you share core memory blocks (<memory_blocks>) with the parent chat and may update writable shared blocks via core_memory_append/core_memory_replace/memory_rethink."
	}

	chatType := job.chatType
	if chatType == "" {
		chatType = "private"
	}
	synthetic := core.IncomingMessage{
		AccountID:  job.accountID,
		ChatID:     job.chatID,
		ChatType:   chatType,
		SenderID:   job.senderID,
		SenderName: "subagent",
		Text:       prompt,
		At:         time.Now(),
	}
	pol := chatPolicy{Found: true, Accepted: true, FullAccess: job.fullAccess}
	out, runErr := s.runAgent(ctx, acct, profile, synthetic, pol, runOptions{
		initiator:      "subagent",
		sessionID:      job.id,
		subagentRunID:  job.id,
		overridePrompt: prompt,
		readOnly:       job.readOnly,
		fullAccess:     job.fullAccess,
		suppressSend:   true,
		skipLearning:   true,
		handoffDepth:   job.depth,
		toolAllowlist:  job.toolAllowlist,
	})
	s.deliverSubagentResult(job, out, runErr)
}

// deliverSubagentResult injects the completed subagent result into the parent
// chat's mid-turn steering buffer if the parent is actively running, or wakes
// the parent chat queue to handle it on the next turn.
func (s *Service) deliverSubagentResult(job *subagentJob, out string, runErr error) {
	status := "ok"
	body := core.SanitizeOutgoingText(out)
	if runErr != nil {
		status = "error"
		body = runErr.Error()
	}
	if body == "" {
		body = "(empty result)"
	}
	notice := fmt.Sprintf("[Background subagent %s completed (status=%s)]:\n%s", job.id, status, body)

	if s.Store != nil {
		s.Store.LogChat("info", job.accountID, job.chatID,
			fmt.Sprintf("background subagent %s finished (status=%s)", job.id, status))
	}

	pol := s.policy(job.accountID, job.chatID)
	if !pol.Found {
		pol = chatPolicy{Found: true, Accepted: true, FullAccess: job.fullAccess}
	}
	chatType := job.chatType
	if chatType == "" {
		chatType = "private"
	}
	msg := core.IncomingMessage{
		AccountID:  job.accountID,
		ChatID:     job.chatID,
		ChatType:   chatType,
		SenderID:   job.senderID,
		SenderName: "subagent:" + job.id,
		Text:       notice,
		IsOperator: false, // handoff never upgrades to operator
		At:         time.Now(),
	}

	key := fmt.Sprintf("%s:%d", job.accountID, job.chatID)
	s.mu.Lock()
	if s.queues == nil {
		s.queues = map[string]*chatQueue{}
	}
	q, ok := s.queues[key]
	if !ok {
		q = &chatQueue{}
		s.queues[key] = q
	}
	s.mu.Unlock()

	q.mu.Lock()
	if q.running && q.steerable {
		q.steering = append(q.steering, msg)
		q.mu.Unlock()
		return
	}
	if s.Memory != nil {
		_ = s.Memory.Record(job.accountID, job.chatID, chatType, 0, msg.SenderName, "user", notice, 0)
	}
	q.pending = append(q.pending, msg)
	if q.timer != nil {
		q.timer.Stop()
	}
	q.timer = time.AfterFunc(s.debounceDelay(), func() { s.flush(key, q, pol) })
	q.mu.Unlock()
}
