package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/dispatch"
	"tgagent/internal/memory"
	"tgagent/internal/store"
	"tgagent/internal/tools"
)

// Dispatcher Phase 1 wiring (docs/dispatcher-design.md §10): durable
// background tasks via internal/dispatch, context packs instead of full
// history for subagents, foreground restricted runs for explicit
// background requests, cursor_task as a background task, and handoff
// delivery back to the foreground with initiator=subagent (never
// upgraded to operator).
//
// Feature flag: setting dispatcher_enabled=0 (or Service.DisableDispatcher)
// cuts back to the synchronous paths — in-memory subagents and blocking
// cursor_task — with no schema rollback needed.

func (s *Service) dispatcherEnabled() bool {
	if s.DisableDispatcher || s.Store == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(s.Store.GetSetting("dispatcher_enabled"))) {
	case "0", "false", "off", "no":
		return false
	}
	return true
}

func (s *Service) dispatchRegistry() *dispatch.Registry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dispatchReg == nil && s.Store != nil {
		reg, err := dispatch.NewRegistry(s.Store.DB())
		if err == nil {
			s.dispatchReg = reg
		}
	}
	return s.dispatchReg
}

func (s *Service) dispatchManager() *dispatch.Manager {
	reg := s.dispatchRegistry()
	if reg == nil {
		return nil
	}
	s.mu.Lock()
	if s.dispatchMgr == nil {
		s.dispatchMgr = &dispatch.Manager{
			Registry:       reg,
			Executor:       s.executeDispatchTask,
			Deliver:        s.deliverDispatchTask,
			OnStale:        s.staleTaskNotice,
			OnStaleSteer:   s.staleSteerNotice,
			OnQueuedStuck:  s.queuedStuckNotice,
			OnDeadlineSoon: s.deadlineNotice,
		}
	}
	mgr := s.dispatchMgr
	s.mu.Unlock()
	if s.MaxSubagentsPerAccount > 0 {
		mgr.Cap = s.MaxSubagentsPerAccount
	} else {
		mgr.Cap = dispatch.GlobalConcurrency
	}
	return mgr
}

// StartDispatcher runs the startup recovery scan (expired leases resume
// from checkpoints, paused tasks are surfaced, pending inbox/outbox
// replay) and starts the claim loop. Called from main; dispatch also
// lazily starts the loop on first use so tests need no wiring.
func (s *Service) StartDispatcher() {
	if !s.dispatcherEnabled() {
		return
	}
	mgr := s.dispatchManager()
	if mgr == nil {
		return
	}
	if rec, err := mgr.Recover(); err == nil && s.Store != nil &&
		(len(rec.ExpiredRunning)+len(rec.Queued)+len(rec.Paused) > 0) {
		s.Store.Log("info", fmt.Sprintf(
			"dispatcher recovery: expired_running=%d queued=%d paused=%d pending_inbox=%d pending_outbox=%d",
			len(rec.ExpiredRunning), len(rec.Queued), len(rec.Paused),
			len(rec.PendingInbox), len(rec.PendingOutbox)))
	}
	mgr.Start()
	s.startHeartbeatLoop()
}

// WaitDispatchTasks blocks until background dispatch executors exit.
func (s *Service) WaitDispatchTasks() {
	s.mu.Lock()
	mgr := s.dispatchMgr
	s.mu.Unlock()
	if mgr != nil {
		mgr.Wait()
	}
}

func toolCatalogMaps() (known, readOnly, fullAccess map[string]bool) {
	known = map[string]bool{}
	readOnly = map[string]bool{}
	fullAccess = map[string]bool{}
	for _, spec := range tools.Catalog() {
		known[spec.Name] = true
		if spec.ReadOnly {
			readOnly[spec.Name] = true
		}
		if spec.Category != tools.CatChat {
			fullAccess[spec.Name] = true
		}
	}
	return known, readOnly, fullAccess
}

func dispatchIdempotencyKey(tc core.ToolContext, kind string, brief dispatch.Brief) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + brief.Goal + "\x00" + brief.ExtraStr("workspace")))
	h := hex.EncodeToString(sum[:])[:16]
	if tc.TriggerMsgID > 0 {
		return fmt.Sprintf("dispatch:%s:%d:%d:%s", tc.AccountID, tc.ChatID, tc.TriggerMsgID, h)
	}
	if tc.RunID != "" {
		return fmt.Sprintf("dispatch:%s:%s", tc.RunID, h)
	}
	return ""
}

// dispatchTaskTool is the dispatch_task implementation: guard, persist,
// assemble the context pack, claim under the global cap, ack immediately.
func (s *Service) dispatchTaskTool(ctx context.Context, tc core.ToolContext, brief dispatch.Brief, kind string, parentDepth int) (string, error) {
	if !s.dispatcherEnabled() {
		return "", fmt.Errorf("dispatch_task unavailable: dispatcher disabled (dispatcher_enabled=0)")
	}
	reg := s.dispatchRegistry()
	mgr := s.dispatchManager()
	if reg == nil || mgr == nil {
		return "", fmt.Errorf("dispatch_task unavailable: no store")
	}
	known, readOnlyTools, fullAccessTools := toolCatalogMaps()
	brief.FullAccess = brief.FullAccess || (tc.FullAccess && !brief.ReadOnly && kind == "cursor")
	guarded, err := dispatch.GuardDispatch(dispatch.GuardInput{
		Brief: brief, ParentDepth: parentDepth,
		ParentFullAccess: tc.FullAccess, ParentReadOnly: tc.ReadOnly,
		KnownTools: known, ReadOnlyTools: readOnlyTools, FullAccessTools: fullAccessTools,
		DailyRemaining: s.dailyBudgetRemaining(tc.AccountID),
	})
	if err != nil {
		return "", err
	}
	brief = guarded.Brief
	if brief.OriginMsgID == 0 {
		brief.OriginMsgID = tc.TriggerMsgID
	}
	taskKind := dispatch.KindSubagent
	if kind == "cursor" {
		taskKind = dispatch.KindCursor
		brief.FullAccess = true
	}
	initiator := tc.Initiator
	if initiator == "" {
		initiator = "person"
	}
	task := &dispatch.Task{
		ParentTaskID:   tc.TaskID,
		ParentJobID:    tc.RunID,
		AccountID:      tc.AccountID,
		ChatID:         tc.ChatID,
		ChatType:       tc.ChatType,
		SenderID:       tc.SenderID,
		SenderName:     tc.SenderName,
		Initiator:      initiator,
		Kind:           taskKind,
		Title:          brief.Title,
		Brief:          brief,
		ToolAllowlist:  brief.ToolAllowlist,
		ReadOnly:       brief.ReadOnly,
		FullAccess:     brief.FullAccess,
		Depth:          guarded.Depth,
		TokenBudget:    brief.TokenBudget,
		IterBudget:     brief.IterBudget,
		MaxAttempts:    2,
		DeliveryMode:   "wake",
		IdempotencyKey: dispatchIdempotencyKey(tc, kind, brief),
	}
	if taskKind == dispatch.KindCursor {
		task.MaxAttempts = 3
	}
	// Machine-readable deadline for heartbeat proactive checks;
	// free-text brief deadlines stay brief-only.
	if dl, perr := time.Parse(time.RFC3339, strings.TrimSpace(brief.Deadline)); perr == nil {
		task.DeadlineAt = dl.UTC().Format(time.RFC3339)
	}
	stored, created, err := reg.CreateTask(task)
	if err != nil {
		return "", err
	}
	// The context pack is assembled and persisted by the executor before
	// the model run starts (recovery reuses the persisted pack), keeping
	// the dispatch ack path to create+claim only.
	status := stored.Status
	if created || status == dispatch.StatusQueued {
		if st, cerr := mgr.ClaimAndStart(stored.ID); cerr == nil {
			status = st
		}
	}
	mgr.Start()
	resp, _ := json.Marshal(map[string]any{
		"task_id":   stored.ID,
		"job_id":    stored.ID,
		"status":    string(status),
		"kind":      string(taskKind),
		"depth":     stored.Depth,
		"read_only": stored.ReadOnly,
		"message":   "Background task dispatched and persisted. Ack briefly and end your turn; the handoff result will be injected into this chat automatically. Do not claim it is done yet.",
	})
	return string(resp), nil
}

// dailyBudgetRemaining is what a new background task may reserve
// against the account's daily token budget (design §6.1/§11.6): the
// last 20% of the daily budget is a foreground reserve background
// tasks may not touch, today's usage counts against the background
// share, and active tasks' unspent reservations are already spoken
// for (two concurrent dispatches must not each reserve the full
// share). 0 = no daily budget configured (unlimited).
func (s *Service) dailyBudgetRemaining(accountID string) int64 {
	acct, err := s.LoadAccount(accountID)
	if err != nil || acct.DailyTokenBudget <= 0 {
		return 0
	}
	backgroundShare := acct.DailyTokenBudget * 80 / 100
	rem := backgroundShare - s.UsageToday(accountID)
	if s.Store != nil {
		var reserved int64
		_ = s.Store.DB().QueryRow(`SELECT COALESCE(SUM(MAX(token_budget-token_used,0)),0)
			FROM agent_tasks WHERE account_id=?
			AND status IN ('queued','running','waiting_input','waiting_approval','paused')`,
			accountID).Scan(&reserved)
		rem -= reserved
	}
	if rem > 0 {
		return rem
	}
	return 1 // exhausted: any positive reservation is refused by the guard
}

// taskStatusTool answers task_status from the registry (Temporal Query
// shape: read-only, never disturbs execution).
func (s *Service) taskStatusTool(_ context.Context, tc core.ToolContext, taskID string) (string, error) {
	reg := s.dispatchRegistry()
	if reg == nil {
		return "", fmt.Errorf("task_status unavailable: no store")
	}
	if taskID != "" {
		t, err := reg.GetTask(taskID)
		if err != nil {
			return "", err
		}
		if t.AccountID != tc.AccountID {
			return "", fmt.Errorf("task %s not found", taskID)
		}
		return jsonOut(taskStatusView(t))
	}
	tasks, err := reg.ListTasks(tc.AccountID, tc.ChatID, 10)
	if err != nil {
		return "", err
	}
	views := make([]map[string]any, 0, len(tasks))
	for _, t := range tasks {
		views = append(views, taskStatusView(t))
	}
	return jsonOut(map[string]any{"tasks": views})
}

func taskStatusView(t *dispatch.Task) map[string]any {
	v := map[string]any{
		"task_id": t.ID, "title": t.Title, "kind": string(t.Kind),
		"status": string(t.Status), "depth": t.Depth, "attempts": t.Attempts,
		"progress": t.ProgressNote, "token_used": t.TokenUsed,
		"token_budget": t.TokenBudget, "created_at": t.CreatedAt,
		"started_at": t.StartedAt, "finished_at": t.FinishedAt,
	}
	if t.ResultSummary != "" {
		v["result_summary"] = t.ResultSummary
	}
	if t.ErrorText != "" {
		v["error"] = t.ErrorText
		v["error_class"] = t.ErrorClass
	}
	return v
}

func jsonOut(v any) (string, error) {
	raw, err := json.Marshal(v)
	return string(raw), err
}

func (s *Service) taskCancelTool(_ context.Context, tc core.ToolContext, taskID, reason string) (string, error) {
	mgr := s.dispatchManager()
	if mgr == nil {
		return "", fmt.Errorf("task_cancel unavailable: no store")
	}
	t, err := s.ownedTask(tc, taskID)
	if err != nil {
		return "", err
	}
	_ = t
	updated, err := mgr.CancelTask(taskID, reason)
	if err != nil {
		return "", err
	}
	return jsonOut(taskStatusView(updated))
}

func (s *Service) taskSteerTool(_ context.Context, tc core.ToolContext, taskID, text string) (string, error) {
	mgr := s.dispatchManager()
	if mgr == nil {
		return "", fmt.Errorf("task_steer unavailable: no store")
	}
	if _, err := s.ownedTask(tc, taskID); err != nil {
		return "", err
	}
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("task_steer requires non-empty text")
	}
	updated, err := mgr.SignalTask(taskID, dispatch.EventSteer, "", map[string]any{"text": text})
	if err != nil {
		return "", err
	}
	return jsonOut(taskStatusView(updated))
}

func (s *Service) ownedTask(tc core.ToolContext, taskID string) (*dispatch.Task, error) {
	reg := s.dispatchRegistry()
	if reg == nil {
		return nil, fmt.Errorf("dispatcher unavailable: no store")
	}
	t, err := reg.GetTask(taskID)
	if err != nil {
		return nil, err
	}
	if t.AccountID != tc.AccountID {
		return nil, fmt.Errorf("task %s not found", taskID)
	}
	return t, nil
}

// taskQuestionTool parks a background task in waiting_input /
// waiting_approval: the event is persisted, the operator is notified via
// the delivery path, and the executor goroutine exits. A steer/answer
// signal requeues it.
func (s *Service) taskQuestionTool(_ context.Context, tc core.ToolContext, question string, options []string, approval bool) (string, error) {
	reg := s.dispatchRegistry()
	if reg == nil || tc.TaskID == "" {
		return "", fmt.Errorf("task_question only available inside a background task")
	}
	t, err := reg.GetTask(tc.TaskID)
	if err != nil {
		return "", err
	}
	to := dispatch.StatusWaitingInput
	kind := dispatch.EventQuestion
	if approval {
		to = dispatch.StatusWaitingApproval
		kind = dispatch.EventApprovalRequest
	}
	wakeAt := ""
	if t.Brief.Deadline != "" {
		wakeAt = t.Brief.Deadline
	} else {
		wakeAt = time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
	}
	updated, err := reg.Transition(tc.TaskID, to, dispatch.TransitionOpts{
		ProgressNote: dispatch.TruncateRunes(question, 200),
		WakeAt:       wakeAt,
		Detail:       string(kind),
	})
	if err != nil {
		return "", err
	}
	_, _ = reg.Emit(updated, kind, "", map[string]any{
		"question": question, "options": options,
	})
	// Delivery happens in the manager when the executor returns; also
	// surface immediately so the operator sees it even if the model
	// keeps talking for a few more steps.
	s.deliverDispatchTask(updated)
	return "Question recorded; task parked in " + string(to) + ". End your turn now — you will be resumed with the answer. Do not call more tools.", nil
}

// dispatchCursorTool persists a cursor_task as a background task.
func (s *Service) dispatchCursorTool(ctx context.Context, tc core.ToolContext, req tools.CursorTaskRequest, parentDepth int) (string, error) {
	if info, err := os.Stat(req.Workspace); err != nil || !info.IsDir() {
		return "", fmt.Errorf("cursor workspace %q not found", req.Workspace)
	}
	brief := dispatch.Brief{
		Title:        dispatch.TruncateRunes(req.Prompt, 80),
		Goal:         req.Prompt,
		DoneCriteria: "Cursor 完成並回報變更/測試結果",
		OutputFormat: "Cursor 結果摘要＋產出物引用",
		FullAccess:   true,
		Extra: map[string]any{
			"workspace": req.Workspace, "prompt": req.Prompt, "model": req.Model,
			"resume": req.Resume, "repo_url": req.RepoURL, "ref": req.RepoRef,
			"attachments": req.Attachments, "msg_ids": req.MsgIDs,
			"user_text": tc.UserText, "trigger_msg_id": tc.TriggerMsgID,
			"reply_to_id": tc.ReplyToID, "media_path": tc.MediaPath, "media_mime": tc.MediaMIME,
			"batch_msg_ids": tc.BatchMsgIDs,
		},
	}
	return s.dispatchTaskTool(ctx, tc, brief, "cursor", parentDepth)
}

// assembleContextPack gathers rules/memories/history for a subagent task
// and renders the bounded pack (§4.2). History text passes elision;
// private notes only ride along for operator private-chat tasks.
func (s *Service) assembleContextPack(ctx context.Context, task *dispatch.Task, tc core.ToolContext) *dispatch.ContextPack {
	acct, err := s.LoadAccount(task.AccountID)
	if err != nil {
		return nil
	}
	plan := classifyTask(task.Brief.Goal)
	msg := core.IncomingMessage{
		AccountID: task.AccountID, ChatID: task.ChatID, ChatType: task.ChatType,
		SenderID: task.SenderID, SenderName: task.SenderName,
		IsOperator: tc.Initiator == "operator" && task.ChatType == "private",
		Text:       task.Brief.Goal,
	}
	// Current-rules slice: hard rules always, format section per G5,
	// scope/tag hits first.
	var rules []dispatch.RuleInput
	seenRule := map[string]bool{}
	if s.Memory != nil {
		for _, m := range s.prefixMemories(acct, task.ChatID, task.ChatType) {
			cls := classifyRule(m)
			rules = append(rules, dispatch.RuleInput{
				ID: m.ID, Content: m.Content, Level: string(cls.level),
				Scope: cls.scope, Format: cls.format, Pinned: m.Pinned,
				ValidFrom: m.ValidFrom,
			})
			seenRule[m.ID] = true
		}
		// Scope/tag-matched approved memories join the slice even when
		// retrieval mode keeps them out of the stable prefix.
		if len(task.Brief.TopicTags) > 0 {
			for _, m := range s.Memory.ApprovedVisible(task.AccountID, task.ChatID, task.ChatType) {
				if seenRule[m.ID] || !tagsIntersect(m.Tags, task.Brief.TopicTags) {
					continue
				}
				cls := classifyRule(m)
				rules = append(rules, dispatch.RuleInput{
					ID: m.ID, Content: m.Content, Level: string(cls.level),
					Scope: cls.scope, Format: cls.format, Pinned: m.Pinned,
					ValidFrom: m.ValidFrom,
				})
				seenRule[m.ID] = true
			}
		}
	}
	// Relevant memories: retrieval top-k (program-picked) + pinned.
	var mems []dispatch.MemoryInput
	if s.Memory != nil && s.Memory.RetrievalEnabled() {
		cfg := s.Memory.RetrievalConfig()
		topK := cfg.TopK
		if topK <= 0 {
			topK = 6
		}
		rctx, cancel := context.WithTimeout(ctx, retrievalTimeout)
		hits, _ := s.Memory.Retrieve(rctx, task.AccountID, task.ChatID, task.ChatType,
			task.Brief.Goal, topK, seenRule)
		cancel()
		for _, h := range hits {
			if !plan.injectFormat && classifyRule(h.LongTerm).format {
				continue
			}
			mems = append(mems, dispatch.MemoryInput{
				ID: h.ID, Content: h.Content, Score: h.Score,
				Source: "retrieval", ValidFrom: h.ValidFrom, Pinned: h.Pinned,
			})
		}
	}
	// Recent history window: selected ids + last 10, elided.
	var hist []dispatch.HistoryInput
	if s.Memory != nil {
		elider := s.newHistoryElider(task.AccountID, task.ChatID, task.ChatType, "dispatch-pack")
		selected := map[int64]bool{}
		for _, id := range task.Brief.SelectedMessageIDs {
			selected[id] = true
		}
		entries, _ := s.Memory.Recent(task.AccountID, task.ChatID, 30)
		byID := map[int64]memory.Entry{}
		for _, e := range entries {
			byID[e.ID] = e
			if e.TGMsgID > 0 {
				byID[int64(e.TGMsgID)] = e
			}
		}
		added := map[int64]bool{}
		for _, id := range task.Brief.SelectedMessageIDs {
			if e, ok := byID[id]; ok && !added[e.ID] {
				hist = append(hist, dispatch.HistoryInput{
					ID: e.ID, Sender: e.Sender, Content: elider.elide(e.Content), Selected: true,
				})
				added[e.ID] = true
			}
		}
		recent := entries
		if len(recent) > 10 {
			recent = recent[len(recent)-10:]
		}
		for _, e := range recent {
			if added[e.ID] {
				continue
			}
			hist = append(hist, dispatch.HistoryInput{
				ID: e.ID, Sender: e.Sender, Content: elider.elide(e.Content),
				Selected: selected[e.ID] || selected[int64(e.TGMsgID)],
			})
			added[e.ID] = true
		}
		sort.SliceStable(hist, func(i, j int) bool { return hist[i].ID < hist[j].ID })
	}
	identity := s.personContext(acct, msg)
	return dispatch.AssembleContextPack(dispatch.PackInput{
		TaskID:        task.ID,
		Brief:         task.Brief,
		Rules:         rules,
		Memories:      mems,
		History:       hist,
		PinnedDigest:  s.pinnedDigest(acct, msg),
		Identity:      identity,
		ToolAllowlist: task.ToolAllowlist,
		ReadOnly:      task.ReadOnly,
		FullAccess:    task.FullAccess,
		TokenBudget:   task.TokenBudget,
		Depth:         task.Depth,
		InjectFormat:  plan.injectFormat,
	})
}

func tagsIntersect(a, b []string) bool {
	set := map[string]bool{}
	for _, t := range a {
		set[strings.ToLower(strings.TrimSpace(t))] = true
	}
	for _, t := range b {
		if set[strings.ToLower(strings.TrimSpace(t))] {
			return true
		}
	}
	return false
}

// executeDispatchTask is the manager executor: subagent tasks run the
// normal runAgent path fed only the context pack; cursor tasks run the
// Cursor dispatch synchronously in the background.
func (s *Service) executeDispatchTask(ctx context.Context, task *dispatch.Task, env *dispatch.ExecEnv) (dispatch.Outcome, error) {
	if task.Kind == dispatch.KindCursor {
		return s.executeCursorTask(ctx, task, env)
	}
	acct, err := s.LoadAccount(task.AccountID)
	if err != nil || !acct.Enabled {
		return dispatch.Outcome{}, &dispatch.ExecError{Class: "permanent", Err: fmt.Errorf("account unavailable: %v", err)}
	}
	profile, err := s.LoadProfile(acct.ModelProfileID)
	if err != nil {
		return dispatch.Outcome{}, &dispatch.ExecError{Class: "permanent", Err: fmt.Errorf("model profile unavailable: %v", err)}
	}
	reg := s.dispatchRegistry()
	pack := task.ContextPack
	if pack == nil {
		tc := core.ToolContext{AccountID: task.AccountID, ChatID: task.ChatID, ChatType: task.ChatType,
			SenderID: task.SenderID, Initiator: task.Initiator}
		pack = s.assembleContextPack(ctx, task, tc)
		if pack != nil && reg != nil {
			_ = reg.SetContextPack(task.ID, pack)
		}
	}
	prompt := ""
	if pack != nil {
		prompt = pack.Text
	} else {
		prompt = "[任務簡報]\n目標：" + task.Brief.Goal
	}
	// Resume digest: completed steps + steer/answer notes ride along so
	// a resumed attempt continues instead of redoing checkpointed work.
	if task.Attempts > 1 && reg != nil {
		if steps, serr := reg.ListSteps(task.ID); serr == nil && len(steps) > 0 {
			var lines []string
			for _, st := range steps {
				lines = append(lines, "- "+st.StepName+": "+dispatch.TruncateRunes(st.OutputSummary, 300))
			}
			prompt += "\n\n[已完成步驟（checkpoint，不要重做，從這裡續作）]\n" + strings.Join(lines, "\n")
		}
	}
	if reg != nil {
		if events, eerr := reg.InboxForTask(task.ID, dispatch.EventSteer); eerr == nil {
			for _, ev := range events {
				if env2, perr := dispatch.ParseEnvelope(ev.PayloadJSON); perr == nil {
					var data struct {
						Text string `json:"text"`
					}
					_ = json.Unmarshal(env2.Data, &data)
					if data.Text != "" {
						prompt += "\n\n[補充/修正（steer）] " + data.Text
					}
				}
				reg.MarkInboxProcessed(ev.ID)
			}
		}
	}
	chatType := task.ChatType
	if chatType == "" {
		chatType = "private"
	}
	synthetic := core.IncomingMessage{
		AccountID: task.AccountID, ChatID: task.ChatID, ChatType: chatType,
		SenderID: task.SenderID, SenderName: "subagent",
		Text: task.Brief.Goal, At: time.Now(),
	}
	pol := chatPolicy{Found: true, Accepted: true, FullAccess: task.FullAccess}
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	budgetExceeded := false
	jobID := task.ID
	if task.Attempts > 1 {
		jobID = fmt.Sprintf("%s-r%d", task.ID, task.Attempts)
	}
	out, runErr := s.runAgent(runCtx, acct, profile, synthetic, pol, runOptions{
		initiator:       "subagent",
		sessionID:       jobID,
		subagentRunID:   task.ID,
		overridePrompt:  task.Brief.Goal,
		historyOverride: []*agent.Message{agent.UserMessage(prompt)},
		readOnly:        task.ReadOnly,
		fullAccess:      task.FullAccess,
		suppressSend:    true,
		skipLearning:    true,
		handoffDepth:    task.Depth,
		taskID:          task.ID,
		parentJobID:     task.ParentJobID,
		taskLeaseOwner:  env.Owner,
		taskResumed:     task.Attempts > 1,
		toolAllowlist:   task.ToolAllowlist,
		drainSteering: func() []agent.SteeringMessage {
			var msgs []agent.SteeringMessage
			for _, text := range env.DrainSteer() {
				msgs = append(msgs, agent.SteeringMessage{Sender: "foreground-steer", Text: text})
			}
			return msgs
		},
		checkpointLLM: func(iter int, content string, toolCalls []string, pt, ct int) {
			summary := content
			if len(toolCalls) > 0 {
				summary = "呼叫工具: " + strings.Join(toolCalls, ", ") + " " + summary
			}
			_, _ = env.Checkpoint(dispatch.Step{
				StepName:      fmt.Sprintf("llm:%d", iter),
				OutputSummary: summary,
				TokenUsed:     int64(pt + ct),
			})
			if reg != nil && pt+ct > 0 {
				total, _ := reg.AddTokenUsed(task.ID, env.Owner, int64(pt+ct))
				if task.TokenBudget > 0 && total > task.TokenBudget {
					budgetExceeded = true
					cancelRun()
				}
			}
		},
	})
	// Parked by a question/approval tool during the run.
	if reg != nil {
		if cur, gerr := reg.GetTask(task.ID); gerr == nil && (cur.Status.Waiting() || cur.Status == dispatch.StatusPaused) {
			return dispatch.Outcome{Waiting: cur.Status.Waiting(), WaitingApproval: cur.Status == dispatch.StatusWaitingApproval, Paused: cur.Status == dispatch.StatusPaused, Result: out}, nil
		}
	}
	if budgetExceeded {
		return dispatch.Outcome{Result: out}, &dispatch.ExecError{Class: "budget", Err: fmt.Errorf("task token budget exceeded (%d)", task.TokenBudget)}
	}
	if runErr != nil {
		class := dispatch.ClassifyError(runErr)
		if strings.Contains(runErr.Error(), "budget") {
			class = "budget"
		}
		return dispatch.Outcome{Result: out}, &dispatch.ExecError{Class: class, Err: runErr}
	}
	// Full result reference when the handoff summary truncates.
	resultRef := ""
	if len([]rune(out)) > 2000 && s.Store != nil {
		res, ierr := s.Store.DB().Exec(`INSERT INTO tool_results(account_id,run_id,tool,args,result,created_at)
			VALUES(?,?,?,?,?,?)`, task.AccountID, task.ID, "dispatch_handoff", task.Title, out, store.Now())
		if ierr == nil {
			if id, _ := res.LastInsertId(); id > 0 {
				resultRef = fmt.Sprintf("result_id=%d", id)
			}
		}
	}
	_, _ = env.Checkpoint(dispatch.Step{StepName: "handoff:summary", OutputSummary: out})
	if proposals := s.taskMemoryProposals(task.ID); len(proposals) > 0 {
		out += "\n[記憶提案 pending: " + strings.Join(proposals, ", ") + "]"
	}
	return dispatch.Outcome{Result: out, ResultRef: resultRef}, nil
}

func (s *Service) taskMemoryProposals(taskID string) []string {
	if s.Store == nil {
		return nil
	}
	rows, err := s.Store.DB().Query(`SELECT id FROM memories WHERE status='pending' AND source LIKE ? ORDER BY created_at`,
		"subagent:"+taskID+":%")
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			out = append(out, id)
		}
	}
	return out
}

// executeCursorTask runs one cursor dispatch in the background. Resume
// polls the already-launched agent instead of creating a duplicate.
func (s *Service) executeCursorTask(ctx context.Context, task *dispatch.Task, env *dispatch.ExecEnv) (dispatch.Outcome, error) {
	var deps *tools.Deps
	if s.ToolsDeps != nil {
		deps = s.ToolsDeps(task.AccountID)
	}
	if deps == nil {
		deps = &tools.Deps{Store: s.Store, Memory: s.Memory}
	}
	if s.BridgeFor != nil {
		if b, ok := s.BridgeFor(task.AccountID); ok {
			deps.Bridge = b
		}
	}
	extra := task.Brief.Extra
	str := func(k string) string { v, _ := extra[k].(string); return v }
	num := func(k string) int {
		switch v := extra[k].(type) {
		case float64:
			return int(v)
		case int:
			return v
		}
		return 0
	}
	strSlice := func(k string) []string {
		var out []string
		if arr, ok := extra[k].([]any); ok {
			for _, v := range arr {
				if sv, ok := v.(string); ok {
					out = append(out, sv)
				}
			}
		}
		return out
	}
	intSlice := func(k string) []int {
		var out []int
		if arr, ok := extra[k].([]any); ok {
			for _, v := range arr {
				if fv, ok := v.(float64); ok {
					out = append(out, int(fv))
				}
			}
		}
		return out
	}
	req := tools.CursorTaskRequest{
		Workspace: str("workspace"), Prompt: str("prompt"), Model: str("model"),
		RepoURL: str("repo_url"), RepoRef: str("ref"),
		Attachments: strSlice("attachments"), MsgIDs: intSlice("msg_ids"),
	}
	if req.Prompt == "" {
		req.Prompt = task.Brief.Goal
	}
	tc := core.ToolContext{
		AccountID: task.AccountID, ChatID: task.ChatID, ChatType: task.ChatType,
		Initiator: "subagent", SenderID: task.SenderID, SenderName: "subagent",
		FullAccess: true, RunID: task.ID, TaskID: task.ID,
		UserText: str("user_text"), TriggerMsgID: num("trigger_msg_id"),
		ReplyToID: num("reply_to_id"), MediaPath: str("media_path"), MediaMIME: str("media_mime"),
		BatchMsgIDs: intSlice("batch_msg_ids"), BackgroundCursor: true,
		TaskResumed: task.Attempts > 1,
	}
	deps.OnCursorAgentLaunched = func(jobID, agentID, cursorRunID, agentURL string) {
		raw, _ := json.Marshal(map[string]string{
			"agent_id": agentID, "run_id": cursorRunID, "url": agentURL,
		})
		_, _ = env.Checkpoint(dispatch.Step{StepName: "cursor:launched", OutputSummary: string(raw)})
		env.Progress("Cursor 已啟動：" + agentURL)
		if s.BridgeFor != nil {
			if b, ok := s.BridgeFor(task.AccountID); ok && b != nil {
				noticeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				_, _ = b.SendText(noticeCtx, task.ChatID, "已交給 Cursor 處理："+agentURL, 0)
				cancel()
			}
		}
	}
	// Steer forwarding while Cursor runs: pending steer events become
	// cursor follow-ups once the agent exists.
	steerCtx, stopSteer := context.WithCancel(ctx)
	defer stopSteer()
	go s.forwardCursorSteer(steerCtx, task, env, deps, tc)

	auditID := int64(0)
	if s.Store != nil {
		auditID = s.Store.AuditIntentTask(task.AccountID, "subagent", "cursor_task",
			fmt.Sprintf(`{"workspace":%q,"prompt":%q}`, req.Workspace, dispatch.TruncateRunes(req.Prompt, 500)), task.ID)
	}
	var out string
	var err error
	if launched, ok := env.HasStep("cursor:launched"); ok {
		var info struct {
			AgentID string `json:"agent_id"`
			RunID   string `json:"run_id"`
			URL     string `json:"url"`
		}
		_ = json.Unmarshal([]byte(launched.OutputSummary), &info)
		out, err = tools.PollCursorRun(ctx, deps, tc, info.AgentID, info.RunID, info.URL, req.Workspace)
	} else if task.Attempts > 1 {
		// A previous attempt may have launched an agent before dying;
		// find it by job id instead of dispatching a duplicate.
		if ca := s.cursorAgentByJob(task.ID); ca != nil {
			raw, _ := json.Marshal(map[string]string{"agent_id": ca.AgentID, "run_id": ca.RunID, "url": ca.AgentURL})
			_, _ = env.Checkpoint(dispatch.Step{StepName: "cursor:launched", OutputSummary: string(raw)})
			out, err = tools.PollCursorRun(ctx, deps, tc, ca.AgentID, ca.RunID, ca.AgentURL, req.Workspace)
		} else if _, started := env.HasStep("cursor:started"); started {
			// Local CLI path may have partially edited the workspace;
			// never silently re-run it.
			return dispatch.Outcome{
				Paused: true,
				Result: "Cursor 任務在重啟前已開始（本機 CLI 路徑、無 agent id 可續 poll），為避免重複修改已暫停，請確認 workspace 狀態後 resume 或重新派工。",
			}, nil
		} else {
			_, _ = env.Checkpoint(dispatch.Step{StepName: "cursor:started", OutputSummary: req.Workspace})
			out, err = tools.RunCursorTaskSync(ctx, deps, tc, req)
		}
	} else {
		_, _ = env.Checkpoint(dispatch.Step{StepName: "cursor:started", OutputSummary: req.Workspace})
		out, err = tools.RunCursorTaskSync(ctx, deps, tc, req)
	}
	if s.Store != nil {
		errText := ""
		if err != nil {
			errText = err.Error()
		}
		s.Store.AuditFinish(auditID, dispatch.TruncateRunes(out, 2000), errText)
	}
	if err != nil {
		return dispatch.Outcome{Result: out}, &dispatch.ExecError{Class: dispatch.ClassifyError(err), Err: err}
	}
	resultRef := ""
	if len([]rune(out)) > 2000 && s.Store != nil {
		res, ierr := s.Store.DB().Exec(`INSERT INTO tool_results(account_id,run_id,tool,args,result,created_at)
			VALUES(?,?,?,?,?,?)`, task.AccountID, task.ID, "cursor_handoff", req.Workspace, out, store.Now())
		if ierr == nil {
			if id, _ := res.LastInsertId(); id > 0 {
				resultRef = fmt.Sprintf("result_id=%d", id)
			}
		}
	}
	return dispatch.Outcome{Result: out, ResultRef: resultRef}, nil
}

func (s *Service) cursorAgentByJob(jobID string) *store.CursorAgent {
	if s.Store == nil {
		return nil
	}
	var ca store.CursorAgent
	err := s.Store.DB().QueryRow(`SELECT agent_id,job_id,account_id,chat_id,run_id,agent_url,workspace,repo_url,status,trigger_msg_id,progress_msg_id,final_msg_id,prompt_preview,created_at,updated_at
		FROM cursor_agents WHERE job_id=? ORDER BY updated_at DESC LIMIT 1`, jobID).
		Scan(&ca.AgentID, &ca.JobID, &ca.AccountID, &ca.ChatID, &ca.RunID, &ca.AgentURL,
			&ca.Workspace, &ca.RepoURL, &ca.Status, &ca.TriggerMsgID, &ca.ProgressMsgID,
			&ca.FinalMsgID, &ca.PromptPreview, &ca.CreatedAt, &ca.UpdatedAt)
	if err != nil {
		return nil
	}
	return &ca
}

func (s *Service) forwardCursorSteer(ctx context.Context, task *dispatch.Task, env *dispatch.ExecEnv, deps *tools.Deps, tc core.ToolContext) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			texts := env.DrainSteer()
			if len(texts) == 0 {
				continue
			}
			launched, ok := env.HasStep("cursor:launched")
			if !ok {
				continue // steer stays recorded in the task brief trail
			}
			var info struct {
				AgentID string `json:"agent_id"`
			}
			_ = json.Unmarshal([]byte(launched.OutputSummary), &info)
			for _, text := range texts {
				_, _ = tools.RunCursorFollowupSync(ctx, deps, tc, info.AgentID, text)
			}
		}
	}
}

// deliverDispatchTask surfaces a terminal/paused/waiting task exactly
// once, routed by the Phase 2 selective-reporting policy (§7):
// must-report now, done results through the merge window, patrol-ok /
// progress / own-cancel silent, quiet-hours deferral to the digest.
// Dedupe is the delivered_at claim; merge/defer leave it unclaimed so
// heartbeat can recover the report after a crash. The synthetic
// foreground message is never operator.
func (s *Service) deliverDispatchTask(task *dispatch.Task) bool {
	reg := s.dispatchRegistry()
	if reg == nil {
		return false
	}
	dec := dispatch.DecideReport(task, s.reportContextFor(task))
	switch dec.Action {
	case dispatch.ReportSilent:
		reg.MarkDelivered(task.ID)
		s.markDispatchOutboxSent(task.ID)
		if s.Store != nil {
			s.Store.LogChat("info", task.AccountID, task.ChatID,
				fmt.Sprintf("dispatch task %s %s silent (%s)", task.ID, task.Status, dec.Reason))
		}
		return true
	case dispatch.ReportMerge:
		s.enqueueReportMerge(task)
		return true
	case dispatch.ReportDefer:
		if s.Store != nil {
			s.Store.LogChat("info", task.AccountID, task.ChatID,
				fmt.Sprintf("dispatch task %s deferred to digest (%s)", task.ID, dec.Reason))
		}
		return true // heartbeat/digest/interaction flushes it
	}
	// ReportNow.
	if task.Status.Waiting() {
		return s.deliverWaitingTask(task)
	}
	if task.Status.Terminal() || task.Status == dispatch.StatusPaused {
		if !reg.MarkDelivered(task.ID) {
			return true // already delivered exactly once
		}
	}
	return s.injectDispatchNotice(task)
}

// injectDispatchNotice wakes the foreground with the handoff notice
// (steering injection when a turn is running, else a queued turn).
func (s *Service) injectDispatchNotice(task *dispatch.Task) bool {
	notice := dispatchNotice(task)
	if s.Store != nil {
		s.Store.LogChat("info", task.AccountID, task.ChatID,
			fmt.Sprintf("dispatch task %s %s delivered to foreground", task.ID, task.Status))
	}
	pol := s.policy(task.AccountID, task.ChatID)
	if !pol.Found {
		pol = chatPolicy{Found: true, Accepted: true}
	}
	chatType := task.ChatType
	if chatType == "" {
		chatType = "private"
	}
	msg := core.IncomingMessage{
		AccountID:  task.AccountID,
		ChatID:     task.ChatID,
		ChatType:   chatType,
		SenderID:   task.SenderID,
		SenderName: "subagent:" + task.ID,
		Text:       notice,
		IsOperator: false,                  // handoff never upgrades to operator
		ReplyToID:  task.Brief.OriginMsgID, // quote the origin message
		At:         time.Now(),
	}
	key := chatKey(task.AccountID, task.ChatID)
	q := s.queueFor(task.AccountID, task.ChatID)
	q.mu.Lock()
	if q.running && q.steerable {
		q.steering = append(q.steering, msg)
		q.mu.Unlock()
		return true
	}
	if s.Memory != nil {
		_ = s.Memory.Record(task.AccountID, task.ChatID, chatType, 0, msg.SenderName, "user", notice, 0)
	}
	q.pending = append(q.pending, msg)
	if q.timer != nil {
		q.timer.Stop()
	}
	q.timer = time.AfterFunc(s.debounceDelay(), func() { s.flush(key, q, pol) })
	q.mu.Unlock()
	return true
}

func dispatchNotice(task *dispatch.Task) string {
	switch task.Status {
	case dispatch.StatusDone:
		body := task.ResultSummary
		if body == "" {
			body = "(empty result)"
		}
		if task.ResultRef != "" {
			body += "\n[完整結果引用：" + task.ResultRef + "，可用 tool_result_read 讀取]"
		}
		return fmt.Sprintf("[Background subagent %s completed (status=ok)]:\n%s\n（這是背景任務 handoff，請整理後回報使用者；不要重做任務。）", task.ID, body)
	case dispatch.StatusFailed:
		return fmt.Sprintf("[Background subagent %s completed (status=error)]:\n%s\n（任務失敗，請向使用者說明並給出下一步選項。）", task.ID, task.ErrorText)
	case dispatch.StatusCancelled:
		return fmt.Sprintf("[Background task %s cancelled]: %s", task.ID, task.ResultSummary)
	case dispatch.StatusPaused:
		return fmt.Sprintf("[Background task %s paused]: %s %s\n（需要 operator 決定是否 resume/追加預算，請轉達。）",
			task.ID, task.Title, task.ErrorText)
	case dispatch.StatusWaitingInput, dispatch.StatusWaitingApproval:
		return fmt.Sprintf("[Background task %s waiting]: %s\n問題：%s\n（請向使用者提問；使用者回答後用 task_steer 把答案送回任務 %s。）",
			task.ID, task.Title, task.ProgressNote, task.ID)
	default:
		return fmt.Sprintf("[Background task %s %s]: %s", task.ID, task.Status, task.ProgressNote)
	}
}

// activeTasksHint renders the deterministic in-flight task list for the
// foreground context (§4.4): registry truth, zero model cost.
func (s *Service) activeTasksHint(accountID string, chatID int64) string {
	reg := s.dispatchRegistry()
	if reg == nil {
		return ""
	}
	tasks, err := reg.ListTasks(accountID, chatID, 10,
		dispatch.StatusQueued, dispatch.StatusRunning,
		dispatch.StatusWaitingInput, dispatch.StatusWaitingApproval, dispatch.StatusPaused)
	if err != nil || len(tasks) == 0 {
		return ""
	}
	var lines []string
	for _, t := range tasks {
		line := fmt.Sprintf("- %s [%s/%s] %s", t.ID, t.Kind, t.Status, t.Title)
		if t.ProgressNote != "" {
			line += "（" + dispatch.TruncateRunes(t.ProgressNote, 80) + "）"
		}
		lines = append(lines, line)
	}
	return "[進行中背景任務（registry 現況，勿重複派工；查狀態用 task_status）]\n" + strings.Join(lines, "\n")
}

const foregroundDispatchRules = "[前台調度模式] 你是前台調度 agent：能直接答就直接答；需要多步工具、長時間或平行探索的工作，用 dispatch_task 派給背景 subagent（簡報必須自包含：goal＋done_criteria/output_format），派完短 ack 就結束回合，不要自己做背景工作，也不要聲稱已完成。查/取消/補需求用 task_status/task_cancel/task_steer。結果會以 handoff 自動回來，屆時再整理回報。"

// handleDispatchPreRoute executes deterministic status/cancel/steer
// routes without a model call. Returns true when handled.
func (s *Service) handleDispatchPreRoute(ctx context.Context, acct *Account, msgs []core.IncomingMessage, route dispatch.Route) bool {
	if !s.dispatcherEnabled() {
		return false
	}
	last := msgs[len(msgs)-1]
	tc := core.ToolContext{
		AccountID: acct.ID, ChatID: last.ChatID, ChatType: last.ChatType,
		SenderID: last.SenderID, SenderName: last.SenderName,
		Initiator: "person", FullAccess: last.IsOperator,
	}
	if last.IsOperator {
		tc.Initiator = "operator"
	}
	var reply string
	switch route.Mode {
	case dispatch.RouteStatus:
		out, err := s.taskStatusTool(ctx, tc, route.TaskID)
		if err != nil {
			reply = "查不到任務：" + err.Error()
		} else {
			reply = formatTaskStatusReply(out)
		}
	case dispatch.RouteCancel:
		out, err := s.taskCancelTool(ctx, tc, route.TaskID, "operator cancel via chat")
		if err != nil {
			reply = "取消失敗：" + err.Error()
		} else {
			reply = "已取消任務 " + route.TaskID + "（" + out + "）"
		}
	case dispatch.RouteSteer:
		out, err := s.taskSteerTool(ctx, tc, route.TaskID, route.Steer)
		if err != nil {
			reply = "補需求失敗：" + err.Error()
		} else {
			reply = "已把補充送進任務 " + route.TaskID + "（" + out + "）"
		}
	default:
		return false
	}
	sentID := s.sendBubbles(ctx, acct.ID, last.ChatID, reply, 0)
	if s.Memory != nil {
		_ = s.Memory.Record(acct.ID, last.ChatID, last.ChatType, 0, acct.Name, "assistant", reply, sentID)
	}
	return true
}

func formatTaskStatusReply(raw string) string {
	var single map[string]any
	if json.Unmarshal([]byte(raw), &single) == nil {
		if tasks, ok := single["tasks"].([]any); ok {
			if len(tasks) == 0 {
				return "目前這個聊天室沒有背景任務。"
			}
			var lines []string
			for _, item := range tasks {
				if m, ok := item.(map[string]any); ok {
					lines = append(lines, fmt.Sprintf("- %v [%v] %v", m["task_id"], m["status"], m["title"]))
				}
			}
			return "背景任務狀態：\n" + strings.Join(lines, "\n")
		}
		return fmt.Sprintf("任務 %v [%v] %v", single["task_id"], single["status"], single["title"])
	}
	return raw
}
