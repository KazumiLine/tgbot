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
		// Flag off: no claim loop and no new dispatch, but the
		// heartbeat loop always runs — its tick degrades to
		// delivery-only收尾 for existing tasks and picks the flag
		// back up without a restart (audit M16).
		if s.Store != nil {
			s.startHeartbeatLoop()
		}
		return
	}
	mgr := s.dispatchManager()
	if mgr == nil {
		if s.Store != nil {
			s.startHeartbeatLoop()
		}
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

// dispatchIdempotencyKey derives the派工冪等鍵 (design §5.3:
// dispatch:<parent_msg_id>:<序號>). The sequence counts dispatches
// of the same kind+goal inside one foreground run, so two
// legitimate parallel dispatches from one message get distinct
// keys, while a retry of the first call (new run, same trigger
// message) reproduces the first key and dedupes against the
// still-active task. Without a trigger message or run id there is
// nothing stable to dedupe a retry against, so the key carries a
// per-service sequence instead: every such dispatch is a new task
// (explicitly no dedupe, rather than swallowing parallel work).
func (s *Service) dispatchIdempotencyKey(tc core.ToolContext, kind string, brief dispatch.Brief) string {
	sum := sha256.Sum256([]byte(kind + "\x00" + brief.Goal + "\x00" + brief.ExtraStr("workspace")))
	h := hex.EncodeToString(sum[:])[:16]
	var base string
	switch {
	case tc.TriggerMsgID > 0:
		base = fmt.Sprintf("dispatch:%s:%d:%d:%s", tc.AccountID, tc.ChatID, tc.TriggerMsgID, h)
	case tc.RunID != "":
		base = fmt.Sprintf("dispatch:%s:%s", tc.RunID, h)
	default:
		base = fmt.Sprintf("dispatch:%s:%d:nokey:%s", tc.AccountID, tc.ChatID, h)
	}
	s.dispatchSeqMu.Lock()
	if s.dispatchSeq == nil || len(s.dispatchSeq) > 10000 {
		s.dispatchSeq = map[string]int{}
	}
	seqKey := tc.RunID + "|" + base
	s.dispatchSeq[seqKey]++
	seq := s.dispatchSeq[seqKey]
	s.dispatchSeqMu.Unlock()
	if seq <= 1 && tc.TriggerMsgID > 0 {
		return base // first dispatch keeps the legacy key shape
	}
	return fmt.Sprintf("%s:%d", base, seq)
}

// createDispatchTask persists a task under its idempotency key. A
// duplicate key against a non-terminal task is a retry: return the
// original. A duplicate against a terminal task is a legitimate
// re-dispatch after completion: mint the next key in the series
// instead of swallowing it (audit M11).
func createDispatchTask(reg *dispatch.Registry, task *dispatch.Task) (*dispatch.Task, bool, error) {
	base := task.IdempotencyKey
	for attempt := 0; attempt < 8; attempt++ {
		stored, created, err := reg.CreateTask(task)
		if err != nil || created || base == "" || !stored.Status.Terminal() {
			return stored, created, err
		}
		task.ID = ""
		task.IdempotencyKey = fmt.Sprintf("%s:r%d", base, attempt+2)
	}
	return reg.CreateTask(task)
}

// recordTGInbox lands one Telegram message in the dispatch inbox
// before handling (signal 先落 inbox, §5.2). It returns a done
// func marking the row processed, and dup=true when this
// (account, chat, message) was already recorded — a redelivered
// update the caller must drop. Button callbacks (repeated clicks
// share a message id), synthetic messages and the flag-off legacy
// path are not recorded and never deduped.
func (s *Service) recordTGInbox(msg core.IncomingMessage) (done func(), dup bool) {
	if !s.dispatcherEnabled() || msg.MsgID <= 0 || msg.IsButtonCallback {
		return nil, false
	}
	reg := s.dispatchRegistry()
	if reg == nil {
		return nil, false
	}
	payload, _ := json.Marshal(map[string]any{
		"v": 1, "kind": "tg_message", "chat_id": msg.ChatID,
		"message_id": msg.MsgID, "sender_id": msg.SenderID,
		"sender_name": msg.SenderName, "chat_type": msg.ChatType,
		"text": dispatch.TruncateRunes(msg.Text, 2000),
	})
	inserted, err := reg.AddInbox(dispatch.InboxEvent{
		AccountID:   msg.AccountID,
		ChatID:      msg.ChatID,
		Kind:        dispatch.EventKind("tg_message"),
		DedupeKey:   fmt.Sprintf("tg:%s:%d:%d", msg.AccountID, msg.ChatID, msg.MsgID),
		PayloadJSON: string(payload),
	})
	if err != nil {
		return nil, false // inbox is a dedupe aid, never a gate on handling
	}
	if !inserted {
		return nil, true
	}
	var id int64
	_ = s.Store.DB().QueryRow(`SELECT id FROM inbox WHERE dedupe_key=?`,
		fmt.Sprintf("tg:%s:%d:%d", msg.AccountID, msg.ChatID, msg.MsgID)).Scan(&id)
	return func() { reg.MarkInboxProcessed(id) }, false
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
	// Admission (002 §2): classify the caller from verified facts;
	// GuardDispatch enforces ignore/inferred caps. Inferred work
	// (ambient member, bot, schedule, nested subagent) never
	// inherits full access — the brief is narrowed to standard
	// scope instead of refused, except cursor which has no
	// downgrade mode and is refused by the guard.
	adm := s.admissionForDispatch(tc)
	admStrength := dispatch.EvaluateAdmission(adm).Strength
	taskKind := dispatch.KindSubagent
	if kind == "cursor" {
		taskKind = dispatch.KindCursor
	}
	// Cursor dispatch is a full-access capability (audit H1): a
	// non-full-access chat must not reach a full-access Cursor run
	// through dispatch_task, and a read-only parent never dispatches
	// an editing agent. Refuse outright rather than silently
	// downgrading — Cursor has no read-only mode to downgrade to.
	if kind == "cursor" {
		if !tc.FullAccess || tc.ReadOnly || brief.ReadOnly {
			return "", fmt.Errorf("dispatch refused: kind=cursor requires a full-access parent chat (this chat is not full-access)")
		}
		brief.FullAccess = true
	} else if admStrength != dispatch.StrengthExplicit {
		brief.FullAccess = false // inferred cap: standard scope at most
	} else if tc.FullAccess && !brief.ReadOnly && !tc.ReadOnly {
		// A full-access parent's subagent inherits full access,
		// bounded by its allowlist (default minimal set below).
		brief.FullAccess = true
	}
	// Empty allowlist = default minimal set, never all tools;
	// a specified allowlist force-merges the read-only escape
	// hatch (audit H2, design §4.2/§9).
	brief.ToolAllowlist = tools.MergeSubagentAllowlist(
		brief.ToolAllowlist, brief.ReadOnly || tc.ReadOnly, brief.FullAccess, parentDepth+1)
	var dailyBudget int64
	if acct, aerr := s.LoadAccount(tc.AccountID); aerr == nil {
		dailyBudget = acct.DailyTokenBudget
	}
	guarded, err := dispatch.GuardDispatch(dispatch.GuardInput{
		Brief: brief, ParentDepth: parentDepth,
		ParentFullAccess: tc.FullAccess, ParentReadOnly: tc.ReadOnly,
		KnownTools: known, ReadOnlyTools: readOnlyTools, FullAccessTools: fullAccessTools,
		DailyRemaining: s.dailyBudgetRemaining(tc.AccountID),
		// Ledger-backed daily accounting (audit M13): when
		// DailyRemaining is 0 (no configured budget) the guard
		// derives the background share from DailyBudget (safe
		// default when unconfigured) minus today's ledger use,
		// protecting the 20% foreground reserve either way.
		DailyBudget:    dailyBudget,
		DailyUsedToday: reg.AccountDailyTokenUsed(tc.AccountID, ""),
		Admission:      &adm,
		TaskKind:       taskKind,
	})
	if err != nil {
		return "", err
	}
	brief = guarded.Brief
	if brief.OriginMsgID == 0 {
		brief.OriginMsgID = tc.TriggerMsgID
	}
	idemKey := s.dispatchIdempotencyKey(tc, kind, brief)
	// Acceptance gate for inferred work (002 §6 observe→auto):
	// explicit human dispatch never passes through it; inferred
	// dispatch (schedule/routine trigger, ambient, bot, nested)
	// records a decision and, under observe/off, creates nothing.
	if admStrength == dispatch.StrengthInferred {
		gate, gerr := reg.GateAcceptance(adm, tc.AccountID, tc.ChatID,
			"decision:"+idemKey, "dispatch "+kind+" "+brief.Title)
		if gerr != nil {
			return "", fmt.Errorf("dispatch refused: acceptance gate failed (fail closed): %w", gerr)
		}
		if !gate.Proceed {
			return "", fmt.Errorf("dispatch not accepted: %s (decision recorded, no task created)", gate.Decision.Reason)
		}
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
		IdempotencyKey: idemKey,
	}
	if taskKind == dispatch.KindCursor {
		task.MaxAttempts = 3
	}
	// Machine-readable deadline for heartbeat proactive checks;
	// free-text brief deadlines stay brief-only.
	if dl, perr := time.Parse(time.RFC3339, strings.TrimSpace(brief.Deadline)); perr == nil {
		task.DeadlineAt = dl.UTC().Format(time.RFC3339)
	}
	stored, created, err := createDispatchTask(reg, task)
	if err != nil {
		return "", err
	}
	if created {
		// Mandate + subscription before claim: a task whose
		// authorization cannot be recorded is cancelled, never
		// left executable without a mandate. Idempotent retries
		// (created=false) keep the original mandate state; a
		// pre-authz legacy task hit by an idempotent retry is
		// converged at resume time (conservative backfill, or
		// operator-explicit-only for full_access/cursor).
		if merr := s.attachMandateAndSubscription(reg, mgr, stored, adm,
			admStrength, mandateScope(kind, brief)); merr != nil {
			return "", merr
		}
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
		t, err := s.ownedTask(tc, taskID)
		if err != nil {
			return "", err
		}
		return jsonOut(taskStatusView(t))
	}
	tasks, err := reg.ListTasks(tc.AccountID, tc.ChatID, 10)
	if err != nil {
		return "", err
	}
	views := make([]map[string]any, 0, len(tasks))
	for _, t := range tasks {
		if !taskVisibleTo(tc, t) {
			continue
		}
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
	if bv, ok := t.Brief.Extra["brief_version"]; ok {
		v["brief_version"] = bv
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
	t, err := s.ownedTask(tc, taskID)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("task_steer requires non-empty text")
	}
	if t.Status.Terminal() {
		return "", fmt.Errorf("task_steer refused: task %s is %s (terminal); dispatch a new task or task_resume a failed one", taskID, t.Status)
	}
	// The brief itself carries the correction with a bumped
	// brief_version (§5.4: steer updates the brief, not only the
	// inbox), so a resumed attempt and task_status both see it.
	s.appendBriefSteer(t, text)
	updated, err := mgr.SignalTask(taskID, dispatch.EventSteer, "", map[string]any{"text": text})
	if err != nil {
		return "", err
	}
	if fresh, ferr := s.dispatchRegistry().GetTask(taskID); ferr == nil {
		updated = fresh
	}
	return jsonOut(taskStatusView(updated))
}

// appendBriefSteer records a steer correction in the task brief
// (Extra.steer_history + Extra.brief_version) with an optimistic
// version check, retrying once against a concurrent transition.
func (s *Service) appendBriefSteer(t *dispatch.Task, text string) {
	reg := s.dispatchRegistry()
	if reg == nil || s.Store == nil {
		return
	}
	for attempt := 0; attempt < 2; attempt++ {
		cur, err := reg.GetTask(t.ID)
		if err != nil {
			return
		}
		brief := cur.Brief
		if brief.Extra == nil {
			brief.Extra = map[string]any{}
		}
		hist, _ := brief.Extra["steer_history"].([]any)
		brief.Extra["steer_history"] = append(hist, text)
		version := 1
		if v, ok := brief.Extra["brief_version"].(float64); ok {
			version = int(v) + 1
		}
		brief.Extra["brief_version"] = version
		raw, merr := json.Marshal(brief)
		if merr != nil {
			return
		}
		res, uerr := s.Store.DB().Exec(
			`UPDATE agent_tasks SET brief_json=?, version=version+1, updated_at=? WHERE id=? AND version=?`,
			string(raw), store.Now(), t.ID, cur.Version)
		if uerr == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				return
			}
		}
	}
}

// taskResumeTool requeues a paused or transiently-failed task from
// its last checkpoint, optionally appending token budget/attempts
// (§5.4 續作). Ownership is the same check as cancel/steer.
func (s *Service) taskResumeTool(_ context.Context, tc core.ToolContext, taskID string, extraTokenBudget int64, extraAttempts int, force bool) (string, error) {
	mgr := s.dispatchManager()
	reg := s.dispatchRegistry()
	if mgr == nil || reg == nil {
		return "", fmt.Errorf("task_resume unavailable: no store")
	}
	t, err := s.ownedTask(tc, taskID)
	if err != nil {
		return "", err
	}
	switch {
	case t.Status == dispatch.StatusPaused:
		// budget/retry/waiting-deadline pause: resumable.
	case t.Status == dispatch.StatusFailed && (t.ErrorClass == "transient" || force):
		// transient failure, or operator-forced rerun.
	default:
		return "", fmt.Errorf("task_resume refused: task %s is %s (error_class=%q); only paused or transiently-failed tasks resume (force=true overrides a permanent failure)",
			taskID, t.Status, t.ErrorClass)
	}
	if extraTokenBudget < 0 || extraAttempts < 0 {
		return "", fmt.Errorf("task_resume refused: extra_token_budget/extra_attempts must be >= 0")
	}
	// Guarantee at least one claimable attempt remains.
	if need := t.Attempts - t.MaxAttempts + 1; need > extraAttempts {
		extraAttempts = need
	}
	// Mandate revalidation (002 §5) against the caller's current
	// standing before anything is granted: revoked authorization,
	// strength downgrade, scope loss, or policy accept_mode=off
	// block the resume (force overrides error class, never
	// authorization). A legacy task without a mandate is converged
	// inside revalidation: standard scope gets a conservative
	// inferred mandate backfilled (revocation/policy=off then
	// apply), full_access/cursor legacy work resumes only on an
	// operator-explicit (operator DM) admission and is never
	// backfilled into an explicit mandate. Budget append happens
	// only after revalidation passes, so a blocked resume changes
	// nothing.
	updated, err := reg.ResumeWithAdmission(taskID, extraAttempts, s.admissionForDispatch(tc))
	if err != nil {
		return "", err
	}
	if extraTokenBudget > 0 && s.Store != nil {
		if _, err := s.Store.DB().Exec(
			`UPDATE agent_tasks SET token_budget=token_budget+?, updated_at=? WHERE id=?`,
			extraTokenBudget, store.Now(), taskID); err != nil {
			return "", err
		}
	}
	if s.Store != nil {
		s.Store.AuditTask(tc.AccountID, "dispatch", "task_resume",
			fmt.Sprintf("task=%s extra_token_budget=%d extra_attempts=%d force=%v",
				taskID, extraTokenBudget, extraAttempts, force), "", "", taskID)
	}
	_, _ = mgr.ClaimAndStart(taskID)
	mgr.Start()
	if fresh, ferr := reg.GetTask(taskID); ferr == nil {
		updated = fresh
	}
	return jsonOut(taskStatusView(updated))
}

// taskVisibleTo is the ownership rule for task_status/cancel/
// steer/resume (audit H4): a task belongs to its dispatching
// chat+sender. The operator may manage tasks from the same chat,
// and from their private DM may manage any of the account's tasks
// (operator 私訊管理自己任務). A member of another accepted chat —
// or another member of the same chat — gets "not found", never a
// cross-chat handle on someone else's task. Background subagents
// may only touch tasks in their own chat (nested dispatch control).
func taskVisibleTo(tc core.ToolContext, t *dispatch.Task) bool {
	if t.AccountID != tc.AccountID {
		return false
	}
	if tc.Initiator == "operator" {
		// Operator private DM manages the account's tasks; in a
		// group the operator manages that group's tasks.
		return tc.ChatType == "private" || t.ChatID == tc.ChatID
	}
	if t.ChatID != tc.ChatID {
		return false
	}
	if tc.Initiator == "subagent" || tc.TaskID != "" {
		return true // nested control inside the owning chat
	}
	return t.SenderID == 0 || tc.SenderID == 0 || t.SenderID == tc.SenderID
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
	if !taskVisibleTo(tc, t) {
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
	// Park fenced to this attempt's lease owner (audit M12): the
	// owner rides ToolContext from the executor; fall back to the
	// task row for direct callers. WakeAt: Transition substitutes
	// the 24h default for a missing/free-text deadline (L2).
	owner := tc.TaskLeaseOwner
	if owner == "" {
		owner = t.LeaseOwner
	}
	updated, err := reg.ParkTask(tc.TaskID, owner, to, dispatch.TransitionOpts{
		ProgressNote: dispatch.TruncateRunes(question, 200),
		WakeAt:       t.Brief.Deadline,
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
	// Selected ids may be message row ids or TG msg ids; they are
	// normalized to row ids, and any selected id outside the recent
	// window is fetched by id (audit M3: selected history must not
	// silently drop just because it aged out of Recent(30)).
	var hist []dispatch.HistoryInput
	var replyChain []dispatch.HistoryInput
	selectedIDs := append([]int64{}, task.Brief.SelectedMessageIDs...)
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
		selectedIDs = selectedIDs[:0]
		for _, id := range task.Brief.SelectedMessageIDs {
			if e, ok := byID[id]; ok {
				selectedIDs = append(selectedIDs, e.ID)
				if !added[e.ID] {
					hist = append(hist, dispatch.HistoryInput{
						ID: e.ID, Sender: e.Sender, Content: elider.elide(e.Content),
						Selected: true, ReplyToID: int64(e.ReplyToID),
					})
					added[e.ID] = true
				}
			} else {
				selectedIDs = append(selectedIDs, id)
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
				Selected:  selected[e.ID] || selected[int64(e.TGMsgID)],
				ReplyToID: int64(e.ReplyToID),
			})
			added[e.ID] = true
		}
		// Fetch selected ids the recent window missed, by id.
		probe := dispatch.PackInput{History: hist, SelectedMessageIDs: selectedIDs}
		for _, id := range dispatch.MissingSelectedIDs(probe) {
			e := s.messageByAnyID(task.AccountID, task.ChatID, id)
			if e == nil || added[e.ID] {
				continue
			}
			hist = append(hist, dispatch.HistoryInput{
				ID: e.ID, Sender: e.Sender, Content: elider.elide(e.Content),
				Selected: true, ReplyToID: int64(e.ReplyToID),
			})
			added[e.ID] = true
			for i, sid := range selectedIDs {
				if sid == id {
					selectedIDs[i] = e.ID
				}
			}
		}
		sort.SliceStable(hist, func(i, j int) bool { return hist[i].ID < hist[j].ID })
		replyChain = s.replyChainFor(task, elider)
	}
	identity := s.personContext(acct, msg)
	brief := task.Brief
	brief.SelectedMessageIDs = selectedIDs
	return dispatch.AssembleContextPack(dispatch.PackInput{
		TaskID:             task.ID,
		Brief:              brief,
		Rules:              rules,
		Memories:           mems,
		History:            hist,
		PinnedDigest:       s.pinnedDigest(acct, msg),
		Identity:           identity,
		ToolAllowlist:      task.ToolAllowlist,
		ReadOnly:           task.ReadOnly,
		FullAccess:         task.FullAccess,
		TokenBudget:        task.TokenBudget,
		Depth:              task.Depth,
		InjectFormat:       plan.injectFormat,
		SelectedMessageIDs: selectedIDs,
		ReplyChain:         replyChain,
	})
}

// messageByAnyID fetches one recorded message by row id or TG msg
// id within a chat (context-pack selected/reply lookups).
func (s *Service) messageByAnyID(accountID string, chatID, id int64) *memory.Entry {
	if s.Store == nil || id <= 0 {
		return nil
	}
	var e memory.Entry
	err := s.Store.DB().QueryRow(`SELECT id,role,sender_name,sender_id,content,tg_msg_id,reply_to_id,reply_quote,media_path,media_mime,created_at
		FROM messages WHERE account_id=? AND chat_id=? AND (id=? OR tg_msg_id=?)
		ORDER BY CASE WHEN id=? THEN 0 ELSE 1 END, id DESC LIMIT 1`,
		accountID, chatID, id, id, id).Scan(&e.ID, &e.Role, &e.Sender, &e.SenderID,
		&e.Content, &e.TGMsgID, &e.ReplyToID, &e.ReplyQuote, &e.MediaPath,
		&e.MediaMIME, &e.CreatedAt)
	if err != nil {
		return nil
	}
	return &e
}

// messageByTGID fetches one recorded message by TG msg id
// (origin/reply ids are TG ids; a row-id collision must not
// shadow them), falling back to row id when no TG match exists.
func (s *Service) messageByTGID(accountID string, chatID, tgID int64) *memory.Entry {
	if s.Store == nil || tgID <= 0 {
		return nil
	}
	var e memory.Entry
	err := s.Store.DB().QueryRow(`SELECT id,role,sender_name,sender_id,content,tg_msg_id,reply_to_id,reply_quote,media_path,media_mime,created_at
		FROM messages WHERE account_id=? AND chat_id=? AND tg_msg_id=?
		ORDER BY id DESC LIMIT 1`,
		accountID, chatID, tgID).Scan(&e.ID, &e.Role, &e.Sender, &e.SenderID,
		&e.Content, &e.TGMsgID, &e.ReplyToID, &e.ReplyQuote, &e.MediaPath,
		&e.MediaMIME, &e.CreatedAt)
	if err != nil {
		return s.messageByAnyID(accountID, chatID, tgID)
	}
	return &e
}

// replyChainFor walks the reply chain of the task's originating
// message (brief reply_to, else origin msg) oldest-first, bounded
// and cycle-safe. Empty when no chain data was recorded.
func (s *Service) replyChainFor(task *dispatch.Task, elider *historyElider) []dispatch.HistoryInput {
	start := int64(task.Brief.ReplyToMsgID)
	if start == 0 {
		start = int64(task.Brief.OriginMsgID)
	}
	if start == 0 {
		return nil
	}
	var chain []dispatch.HistoryInput
	seen := map[int64]bool{}
	for id := start; id > 0 && len(chain) < 10; {
		e := s.messageByTGID(task.AccountID, task.ChatID, id)
		if e == nil || seen[e.ID] {
			break
		}
		seen[e.ID] = true
		chain = append(chain, dispatch.HistoryInput{
			ID: e.ID, Sender: e.Sender, Content: elider.elide(e.Content),
			Selected: true, ReplyToID: int64(e.ReplyToID), ReplyChain: true,
		})
		id = int64(e.ReplyToID)
	}
	if len(chain) < 2 {
		return nil // origin alone is already in the recent window
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return chain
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

type steerEvent struct {
	id   int64
	text string
}

// pendingSteerEvents returns unprocessed steer/answer events for a
// task without marking them: callers mark processed only after the
// run that consumed them finishes, so a crash mid-run replays the
// steer on the next attempt instead of losing it, and processed
// history is never re-appended (audit M10).
func (s *Service) pendingSteerEvents(taskID string) []steerEvent {
	reg := s.dispatchRegistry()
	if reg == nil {
		return nil
	}
	events, err := reg.InboxForTask(taskID, dispatch.EventSteer)
	if err != nil {
		return nil
	}
	var out []steerEvent
	for _, ev := range events {
		if ev.Status != "pending" {
			continue
		}
		env, perr := dispatch.ParseEnvelope(ev.PayloadJSON)
		if perr != nil {
			continue
		}
		var data struct {
			Text   string `json:"text"`
			Answer string `json:"answer"`
		}
		_ = json.Unmarshal(env.Data, &data)
		text := data.Text
		if text == "" {
			text = data.Answer
		}
		if text != "" {
			out = append(out, steerEvent{id: ev.ID, text: text})
		}
	}
	return out
}

func (s *Service) markSteerProcessed(events []steerEvent) {
	reg := s.dispatchRegistry()
	if reg == nil {
		return
	}
	for _, ev := range events {
		reg.MarkInboxProcessed(ev.id)
	}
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
	env.Progress(fmt.Sprintf("started: attempt %d", task.Attempts))
	pack := task.ContextPack
	if pack == nil {
		tc := core.ToolContext{AccountID: task.AccountID, ChatID: task.ChatID, ChatType: task.ChatType,
			SenderID: task.SenderID, Initiator: task.Initiator}
		pack = s.assembleContextPack(ctx, task, tc)
		if pack != nil && reg != nil {
			_ = reg.SetContextPackOwned(task.ID, env.Owner, pack)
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
	// Pending steer/answer notes ride into this attempt's prompt.
	// They are marked processed only after the run consumes them
	// (below), never before: a crash here replays them next attempt
	// instead of losing the correction (audit M10).
	consumedSteer := s.pendingSteerEvents(task.ID)
	consumedIDs := map[int64]bool{}
	for _, ev := range consumedSteer {
		consumedIDs[ev.id] = true
		prompt += "\n\n[補充/修正（steer）] " + ev.text
	}
	if len(consumedSteer) > 0 {
		env.Progress(fmt.Sprintf("steer: 收到 %d 則補充/修正", len(consumedSteer)))
	}
	// Context-only follow-ups (003 §4): attached as context, never
	// as instructions — the sender held no authority over the task.
	if hist, ok := task.Brief.Extra["context_history"].([]any); ok && len(hist) > 0 {
		var lines []string
		for _, h := range hist {
			if sv, ok := h.(string); ok && sv != "" {
				lines = append(lines, "- "+sv)
			}
		}
		if len(lines) > 0 {
			prompt += "\n\n[後續訊息上下文（context-only，無授權，僅供參考）]\n" + strings.Join(lines, "\n")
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
	budgetReason := ""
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
		// Pre-iteration budget gate (audit M13): counts the iter and
		// checks token/iter budgets BEFORE the model call spends;
		// over budget cancels the run into the budget-paused path.
		preIterCheck: func(iter int) {
			if ok, reason := env.PreIterCheck(); !ok {
				budgetExceeded = true
				budgetReason = reason
				cancelRun()
			}
		},
		utilityTokenSink: func(n int64) {
			if n > 0 {
				_, _ = env.AddTokens("utility", n)
			}
		},
		// Effective allowlist: tasks persisted before the default
		// minimal set existed (or created by patrol paths that
		// bypass dispatchTaskTool) still never run with all tools.
		toolAllowlist: tools.MergeSubagentAllowlist(
			task.ToolAllowlist, task.ReadOnly, task.FullAccess, task.Depth),
		drainSteering: func() []agent.SteeringMessage {
			var msgs []agent.SteeringMessage
			for _, ev := range s.pendingSteerEvents(task.ID) {
				if consumedIDs[ev.id] {
					continue
				}
				consumedIDs[ev.id] = true
				consumedSteer = append(consumedSteer, ev)
				msgs = append(msgs, agent.SteeringMessage{Sender: "foreground-steer", Text: ev.text})
			}
			if len(msgs) > 0 {
				env.Progress(fmt.Sprintf("steer: 執行中收到 %d 則補充/修正", len(msgs)))
			}
			return msgs
		},
		onToolComplete: func(toolName string, toolErr error) {
			// Real progress on every tool completion (audit M1):
			// progress_note/progress_at move with work, so stale
			// detection measures silence, not lease renewals.
			if toolErr != nil {
				env.Progress("tool: " + toolName + " 失敗")
			} else {
				env.Progress("tool: " + toolName + " 完成")
			}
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
			env.Progress(fmt.Sprintf("llm: 第 %d 輪完成", iter))
			if pt+ct > 0 {
				total, _ := env.AddTokens("main", int64(pt+ct))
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
			s.markSteerProcessed(consumedSteer)
			question, options, approvalID := s.taskWaitEvent(cur)
			oc := dispatch.Outcome{
				Waiting: cur.Status.Waiting(), WaitingApproval: cur.Status == dispatch.StatusWaitingApproval,
				Paused: cur.Status == dispatch.StatusPaused, Result: out,
				Question: question, Options: options,
				MemoryProposalIDs: s.taskMemoryProposals(task.ID),
			}
			if cur.Status == dispatch.StatusWaitingApproval {
				oc.ApprovalAction = &dispatch.ApprovalAction{
					Kind: "other", Summary: question, ApprovalID: approvalID,
				}
			}
			return oc, nil
		}
	}
	if budgetExceeded {
		// Steer stays pending: the resumed attempt must still see it.
		env.Progress("paused: budget exceeded (" + budgetReason + ")")
		return dispatch.Outcome{Result: out, MemoryProposalIDs: s.taskMemoryProposals(task.ID)},
			&dispatch.ExecError{Class: "budget", Err: fmt.Errorf("task budget exceeded (%s, token_budget=%d iter_budget=%d)", budgetReason, task.TokenBudget, task.IterBudget)}
	}
	if runErr != nil {
		class := dispatch.ClassifyError(runErr)
		if strings.Contains(runErr.Error(), "budget") {
			class = "budget"
		}
		if class != "transient" && class != "budget" {
			s.markSteerProcessed(consumedSteer)
		}
		return dispatch.Outcome{Result: out}, &dispatch.ExecError{Class: class, Err: runErr}
	}
	s.markSteerProcessed(consumedSteer)
	env.Progress("done: handoff 摘要完成")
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
	proposals := s.taskMemoryProposals(task.ID)
	if len(proposals) > 0 {
		out += "\n[記憶提案 pending: " + strings.Join(proposals, ", ") + "]"
	}
	return dispatch.Outcome{Result: out, ResultRef: resultRef, MemoryProposalIDs: proposals}, nil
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

// taskWaitEvent reads the latest question/approval event payload
// for a parked task (question, options, linked approval id) so the
// executor Outcome carries them structured (audit M9).
func (s *Service) taskWaitEvent(task *dispatch.Task) (string, []string, string) {
	question := task.ProgressNote
	reg := s.dispatchRegistry()
	if reg == nil {
		return question, nil, ""
	}
	events, _ := reg.InboxForTask(task.ID, dispatch.EventQuestion, dispatch.EventApprovalRequest)
	for i := len(events) - 1; i >= 0; i-- {
		env, err := dispatch.ParseEnvelope(events[i].PayloadJSON)
		if err != nil {
			continue
		}
		var data struct {
			Question   string   `json:"question"`
			Options    []string `json:"options"`
			ApprovalID string   `json:"approval_id"`
		}
		if json.Unmarshal(env.Data, &data) == nil && data.Question != "" {
			return data.Question, data.Options, data.ApprovalID
		}
	}
	return question, nil, ""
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
		FullAccess: task.FullAccess, RunID: task.ID, TaskID: task.ID,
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
				_, sendErr := b.SendText(noticeCtx, task.ChatID, "已交給 Cursor 處理："+agentURL, 0)
				cancel()
				if s.Store != nil {
					errText := ""
					if sendErr != nil {
						errText = sendErr.Error()
					}
					s.Store.AuditTask(task.AccountID, "dispatch", "direct_notice",
						"cursor launched chat="+fmt.Sprint(task.ChatID)+" "+agentURL, "", errText, task.ID)
				}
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
	// Cursor spend accounting (audit M13): the Cursor API exposes no
	// usage field, so charge the runes/2 estimate of prompt+result
	// to the task ledger under the cursor category.
	if est := int64(EstimateTokens(req.Prompt + out)); est > 0 {
		_, _ = env.AddTokens("cursor", est)
	}
	if err != nil {
		return dispatch.Outcome{Result: out}, &dispatch.ExecError{Class: dispatch.ClassifyError(err), Err: err}
	}
	// Always keep the complete output: the background full-result
	// delivery (inline <=3500 runes, else .md document) reads it
	// back when the report reaches the chat, including after a
	// restart. The 2000-rune handoff summary stays as before.
	resultRef := ""
	if strings.TrimSpace(out) != "" {
		resultRef = s.persistCursorFullResult(task, out)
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
			events := s.pendingSteerEvents(task.ID)
			if len(events) == 0 {
				continue
			}
			launched, ok := env.HasStep("cursor:launched")
			if !ok {
				continue // steer stays pending until the agent exists
			}
			var info struct {
				AgentID string `json:"agent_id"`
			}
			_ = json.Unmarshal([]byte(launched.OutputSummary), &info)
			for _, ev := range events {
				// Mark processed only after the follow-up actually
				// landed; a failed/crashed forward replays (M10).
				if _, err := tools.RunCursorFollowupSync(ctx, deps, tc, info.AgentID, ev.text); err == nil {
					s.markSteerProcessed([]steerEvent{ev})
					env.Progress("steer: 已轉交 Cursor")
				}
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
	// ReportNow: inject first, mark delivered only after the
	// notice landed (audit M4 at-least-once; silent above keeps
	// mark-first since nothing is sent). A crash between inject
	// and mark redelivers via heartbeat instead of losing it.
	if task.Status.Waiting() {
		return s.deliverWaitingTask(task)
	}
	if cur, gerr := reg.GetTask(task.ID); gerr == nil && cur.DeliveredAt != "" {
		return true // already delivered
	}
	if !s.injectDispatchNotice(task) {
		return false
	}
	if task.Status.Terminal() || task.Status == dispatch.StatusPaused {
		reg.MarkDelivered(task.ID)
		s.markDispatchOutboxSent(task.ID)
	}
	if task.Status.Terminal() {
		s.deliverBackgroundCursorResult(task)
	}
	return true
}

// injectDispatchNotice wakes the foreground with the handoff notice
// (steering injection when a turn is running, else a queued turn).
func (s *Service) injectDispatchNotice(task *dispatch.Task) bool {
	notice := dispatchNotice(task)
	if s.Store != nil {
		s.Store.LogChat("info", task.AccountID, task.ChatID,
			fmt.Sprintf("dispatch task %s %s delivered to foreground", task.ID, task.Status))
	}
	if s.Store != nil {
		s.Store.AuditTask(task.AccountID, "dispatch", "direct_notice",
			fmt.Sprintf("handoff %s status=%s chat=%d", task.ID, task.Status, task.ChatID),
			"", "", task.ID)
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

// foregroundToolAllowlist is the restricted foreground set
// (dispatch.ForegroundTools, task_resume included since M10).
func foregroundToolAllowlist() []string {
	return append([]string{}, dispatch.ForegroundTools...)
}

const foregroundDispatchRules = "[前台調度模式] 你是前台調度 agent：能直接答就直接答；需要多步工具、長時間或平行探索的工作，用 dispatch_task 派給背景 subagent（簡報必須自包含：goal＋done_criteria/output_format），派完短 ack 就結束回合，不要自己做背景工作，也不要聲稱已完成。查/取消/補需求/續跑用 task_status/task_cancel/task_steer/task_resume。結果會以 handoff 自動回來，屆時再整理回報。"

// handleDispatchPreRoute executes deterministic status/cancel/steer
// routes without a model call. Returns true when handled.
func (s *Service) handleDispatchPreRoute(ctx context.Context, acct *Account, msgs []core.IncomingMessage, route dispatch.Route) bool {
	if !s.dispatcherEnabled() {
		return false
	}
	last := msgs[len(msgs)-1]
	// Identity follows the turn target (audit H4), not whichever
	// message happened to close the debounced batch.
	target := s.pickTurnTarget(msgs)
	tc := core.ToolContext{
		AccountID: acct.ID, ChatID: target.ChatID, ChatType: target.ChatType,
		SenderID: target.SenderID, SenderName: target.SenderName,
		Initiator: "person", FullAccess: target.IsOperator,
		TriggerMsgID: target.MsgID, ReplyToID: target.ReplyToID,
		Mentioned: target.Mentioned || target.IsButtonCallback,
	}
	if target.IsOperator {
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
	if s.Store != nil {
		s.Store.AuditTask(acct.ID, "dispatch", "direct_notice",
			fmt.Sprintf("pre-route %s chat=%d", route.Mode, last.ChatID), reply, "", route.TaskID)
	}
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
