package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/dispatch"
	"tgagent/internal/secrets"
	"tgagent/internal/store"
)

// Dispatcher Phase 2 wiring (docs/dispatcher-design.md §7/§8/§10):
// selective reporting (must-report / 60s merge window / silent /
// quiet-hours defer to digest, dedupe via delivered_at), heartbeat
// scan loop (pure DB, zero model calls when idle), approval
// awakeables (operator DM answer / payment decision signals the
// parked task), and the subagent memory-proposal consolidation queue.
//
// Settings (all optional; booleans accept 1/true/yes/on and
// 0/false/no/off via dispatchSettingBool, empty/invalid = default):
//   dispatcher_enabled=0            Phase 1+2 off, synchronous fallback
//   dispatch_merge_window_seconds   merge window (default 60, 0=immediate)
//   dispatch_heartbeat_seconds      heartbeat tick (default 30, 0=off)
//   dispatch_report_timezone        quiet-hours zone (default Asia/Taipei)
//   dispatch_quiet_start/_end       quiet hours local (default 0..7)
//   dispatch_digest_hour            morning digest hour (default 8)
//   dispatch_report_judge=1         merged utility judgment for the
//                                   ambiguous patrol-anomaly class
//   dispatch_proposal_autoapprove=1 sleep-time auto-approve of
//                                   non-conflicting subagent proposals
//
// Delivery reliability (audit M4, design §5.3 at-least-once): the
// report path marks delivered_at/outbox sent only AFTER the bubble
// send / foreground injection succeeds, so a crash or send failure
// leaves the task undelivered for heartbeat to redeliver. A crash
// after a successful send but before the mark can duplicate one
// report — the accepted at-least-once window. Pending outbox rows
// older than outboxRedeliverGrace are actually redelivered by the
// heartbeat sweep (covers claim-before-send crash windows in other
// delivery paths), and pending handoff/failure inbox events for
// undelivered terminal tasks are replayed the same way.

// dispatchSettingBool is the single boolean parser for dispatch
// settings (audit M17: previously ==\"1\", !=\"0\" and a word list in
// three places). Empty or unrecognized values fall back to def so a
// typo never silently flips a safety switch.
func (s *Service) dispatchSettingBool(key string, def bool) bool {
	if s.Store == nil {
		return def
	}
	return dispatch.ParseBoolSetting(s.Store.GetSetting(key), def)
}

func (s *Service) dispatchSettingInt(key string, def int) int {
	if s.Store == nil {
		return def
	}
	if v, err := strconv.Atoi(strings.TrimSpace(s.Store.GetSetting(key))); err == nil {
		return v
	}
	return def
}

func (s *Service) dispatchMergeWindow() time.Duration {
	sec := s.dispatchSettingInt("dispatch_merge_window_seconds", 60)
	if sec < 0 {
		sec = 0
	}
	return time.Duration(sec) * time.Second
}

func (s *Service) reportLocation() *time.Location {
	name := "Asia/Taipei"
	if s.Store != nil {
		if v := strings.TrimSpace(s.Store.GetSetting("dispatch_report_timezone")); v != "" {
			name = v
		}
	}
	if loc, err := time.LoadLocation(name); err == nil {
		return loc
	}
	return time.Local
}

// reportContextFor builds the deterministic policy inputs for a task:
// clock, operator-local hour, last human activity in the chat.
func (s *Service) reportContextFor(task *dispatch.Task) dispatch.ReportContext {
	now := time.Now()
	// Quiet window from raw settings via ParseQuietWindow (audit
	// M17): explicit 0,0 disables quiet hours instead of meaning
	// the default 0..7 window.
	var quietStartRaw, quietEndRaw string
	if s.Store != nil {
		quietStartRaw = s.Store.GetSetting("dispatch_quiet_start")
		quietEndRaw = s.Store.GetSetting("dispatch_quiet_end")
	}
	quietStart, quietEnd, quietDisabled := dispatch.ParseQuietWindow(quietStartRaw, quietEndRaw)
	ctx := dispatch.ReportContext{
		Now:           now,
		LocalHour:     now.In(s.reportLocation()).Hour(),
		QuietStart:    quietStart,
		QuietEnd:      quietEnd,
		QuietDisabled: quietDisabled,
	}
	if s.Store != nil {
		var last string
		_ = s.Store.DB().QueryRow(`SELECT COALESCE(MAX(created_at),'') FROM messages
			WHERE account_id=? AND chat_id=? AND role='user'`,
			task.AccountID, task.ChatID).Scan(&last)
		if t, err := time.Parse(time.RFC3339, last); err == nil {
			ctx.LastUserAt = t
		}
		// ActiveChatID (§7 相關性）: the chat with the most recent
		// human message, when that activity is fresh; a group
		// result for a different chat defers to its next
		// interaction instead of interrupting the active chat.
		var activeChat int64
		var activeAt string
		_ = s.Store.DB().QueryRow(`SELECT chat_id, created_at FROM messages
			WHERE account_id=? AND role='user'
			ORDER BY created_at DESC, id DESC LIMIT 1`,
			task.AccountID).Scan(&activeChat, &activeAt)
		if t, err := time.Parse(time.RFC3339, activeAt); err == nil &&
			now.Sub(t) <= dispatch.FreshReportWindow {
			ctx.ActiveChatID = activeChat
		}
	}
	return ctx
}

// --- Merge-window batcher -------------------------------------------------

type reportBatch struct {
	tasks []*dispatch.Task
	timer *time.Timer
}

// enqueueReportMerge holds a mergeable completion for the merge
// window; same-chat completions coalesce into one digest notice.
func (s *Service) enqueueReportMerge(task *dispatch.Task) {
	window := s.dispatchMergeWindow()
	if window <= 0 {
		s.flushReportTasks([]*dispatch.Task{task})
		return
	}
	key := chatKey(task.AccountID, task.ChatID)
	s.reportMu.Lock()
	if s.reportBatches == nil {
		s.reportBatches = map[string]*reportBatch{}
	}
	b := s.reportBatches[key]
	if b == nil {
		b = &reportBatch{}
		s.reportBatches[key] = b
		b.timer = time.AfterFunc(window, func() { s.flushReportBatch(key) })
	}
	for _, t := range b.tasks {
		if t.ID == task.ID {
			s.reportMu.Unlock()
			return // already in the window (dedupe)
		}
	}
	b.tasks = append(b.tasks, task)
	s.reportMu.Unlock()
	// Nothing left running in this chat that could join the batch:
	// flush now instead of taxing a lone completion with the full
	// window. The timer remains the backstop when siblings run long.
	if !s.chatHasActiveTasks(task) {
		s.flushReportBatch(key)
	}
}

// chatHasActiveTasks reports whether queued/running tasks remain in
// the chat (potential merge siblings).
func (s *Service) chatHasActiveTasks(task *dispatch.Task) bool {
	reg := s.dispatchRegistry()
	if reg == nil {
		return false
	}
	active, err := reg.ListTasks(task.AccountID, task.ChatID, 20,
		dispatch.StatusQueued, dispatch.StatusRunning)
	return err == nil && len(active) > 0
}

func (s *Service) flushReportBatch(key string) {
	s.reportMu.Lock()
	b := s.reportBatches[key]
	delete(s.reportBatches, key)
	s.reportMu.Unlock()
	if b == nil {
		return
	}
	if b.timer != nil {
		b.timer.Stop()
	}
	s.flushReportTasks(b.tasks)
}

// deliveryLocks serializes report flushing per Service (audit M15
// delivery single-writer): concurrent flushes (merge timer,
// heartbeat, interaction, outbox sweep) must not double-send the
// same batch now that delivered_at is marked after the send.
var deliveryLocks sync.Map // *Service -> *sync.Mutex

func (s *Service) deliveryLock() *sync.Mutex {
	m, _ := deliveryLocks.LoadOrStore(s, &sync.Mutex{})
	return m.(*sync.Mutex)
}

// flushReportTasks delivers a coalesced batch: one task keeps the
// foreground-synthesis handoff; several become one deterministic
// digest bubble (title + one-line summary each, quoting the origin
// message) recorded in history — zero model calls for the digest.
//
// Audit M4: delivered_at and the outbox intent are marked only
// after the send/injection succeeds. A crash or send failure
// before that leaves every task undelivered, and heartbeat
// (undelivered scan / outbox sweep) redelivers — at-least-once,
// never silently lost.
func (s *Service) flushReportTasks(tasks []*dispatch.Task) {
	reg := s.dispatchRegistry()
	if reg == nil || len(tasks) == 0 {
		return
	}
	lock := s.deliveryLock()
	lock.Lock()
	defer lock.Unlock()
	tasks = s.judgeReportBatch(tasks)
	// Fresh delivered check: another path may have delivered (or
	// claimed) a task since this batch was assembled.
	var pending []*dispatch.Task
	for _, t := range tasks {
		if cur, err := reg.GetTask(t.ID); err == nil {
			if cur.DeliveredAt != "" {
				continue
			}
			t = cur
		}
		pending = append(pending, t)
	}
	if len(pending) == 0 {
		return
	}
	if len(pending) == 1 {
		if s.injectDispatchNotice(pending[0]) {
			reg.MarkDelivered(pending[0].ID)
			s.markDispatchOutboxSent(pending[0].ID)
			s.deliverBackgroundCursorResult(pending[0])
		}
		return
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].CreatedAt < pending[j].CreatedAt })
	var lines []string
	lines = append(lines, fmt.Sprintf("背景任務彙報（%d 件完成）：", len(pending)))
	replyTo := 0
	for _, t := range pending {
		summary := dispatch.TruncateRunes(firstLine(t.ResultSummary), 160)
		if summary == "" {
			summary = dispatch.TruncateRunes(t.ErrorText, 160)
		}
		lines = append(lines, fmt.Sprintf("• %s（%s）：%s", t.Title, t.ID, summary))
		if replyTo == 0 && t.Brief.OriginMsgID > 0 {
			replyTo = t.Brief.OriginMsgID
		}
	}
	text := strings.Join(lines, "\n")
	first := pending[0]
	sentID := s.sendBubbles(context.Background(), first.AccountID, first.ChatID, text, replyTo)
	if sentID == 0 {
		// Send failed (bridge down / no bridge): leave every task
		// undelivered so heartbeat redelivers instead of losing
		// the batch (audit M4).
		if s.Store != nil {
			s.Store.LogChat("warn", first.AccountID, first.ChatID,
				fmt.Sprintf("dispatch merged report send failed: %d tasks left undelivered for heartbeat redelivery", len(pending)))
		}
		return
	}
	if s.Memory != nil {
		chatType := first.ChatType
		if chatType == "" {
			chatType = "private"
		}
		_ = s.Memory.Record(first.AccountID, first.ChatID, chatType, 0, "assistant", "assistant", text, sentID)
	}
	for _, t := range pending {
		reg.MarkDelivered(t.ID)
		s.markDispatchOutboxSent(t.ID)
		if s.Store != nil {
			s.Store.AuditTask(t.AccountID, "dispatch", "direct_notice",
				fmt.Sprintf("merged-report %s chat=%d batch=%d", t.ID, t.ChatID, len(pending)),
				dispatch.TruncateRunes(text, 500), "", t.ID)
		}
	}
	// Merged digest went out: background Cursor full results follow
	// it into the same chat (never dropped by merging).
	s.deliverBackgroundCursorResults(pending)
	if s.Store != nil {
		s.Store.LogChat("info", first.AccountID, first.ChatID,
			fmt.Sprintf("dispatch merged report delivered: %d tasks", len(pending)))
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

func (s *Service) markDispatchOutboxSent(taskID string) {
	reg := s.dispatchRegistry()
	if reg == nil {
		return
	}
	if pending, err := reg.PendingOutbox(200); err == nil {
		for _, ob := range pending {
			if ob.TaskID == taskID {
				reg.MarkOutboxSent(ob.ID)
			}
		}
	}
}

// judgeReportBatch spends ONE merged utility call on the ambiguous
// class (patrol anomaly hints) when enabled; deterministic fallback
// keeps every task. Never a per-event fixed tax: no ambiguous items
// or judge disabled means zero calls.
func (s *Service) judgeReportBatch(tasks []*dispatch.Task) []*dispatch.Task {
	if !s.dispatchSettingBool("dispatch_report_judge", false) {
		return tasks
	}
	var ambiguous []*dispatch.Task
	for _, t := range tasks {
		if dispatch.DecideReport(t, s.reportContextFor(t)).NeedsJudgment {
			ambiguous = append(ambiguous, t)
		}
	}
	if len(ambiguous) == 0 {
		return tasks
	}
	acct, err := s.LoadAccount(tasks[0].AccountID)
	if err != nil {
		return tasks
	}
	var lines []string
	for _, t := range ambiguous {
		lines = append(lines, fmt.Sprintf("%s | %s | %s", t.ID, t.Title,
			dispatch.TruncateRunes(t.ResultSummary, 300)))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	judgePrompt := strings.Join(lines, "\n")
	out, err := s.generateUtility(ctx, acct,
		"你是回報判斷器。以下巡檢任務結果可能含異常。只回 JSON 物件，key 是任務 id，value 是 \"report\"（值得通知使用者）或 \"silent\"（無異常不用吵）。不要其他文字。",
		judgePrompt)
	if err != nil {
		return tasks
	}
	// Utility spend accounting (audit M13): generateUtility exposes
	// no provider usage, so charge the runes/2 estimate split
	// across the ambiguous tasks the call judged. Tasks are done
	// (no lease held), so the ownerless category write is fenced
	// correctly by the registry.
	if reg := s.dispatchRegistry(); reg != nil && len(ambiguous) > 0 {
		est := int64(EstimateTokens(judgePrompt + out))
		share := est / int64(len(ambiguous))
		if share <= 0 {
			share = 1
		}
		for _, t := range ambiguous {
			_, _ = reg.AddTokenUsedCategory(t.ID, "", "utility", share)
		}
	}
	var verdicts map[string]string
	if json.Unmarshal([]byte(extractJSONObject(out)), &verdicts) != nil {
		return tasks
	}
	reg := s.dispatchRegistry()
	var kept []*dispatch.Task
	for _, t := range tasks {
		if verdicts[t.ID] == "silent" {
			if reg != nil {
				reg.MarkDelivered(t.ID)
				s.markDispatchOutboxSent(t.ID)
			}
			continue
		}
		kept = append(kept, t)
	}
	return kept
}

func extractJSONObject(s string) string {
	start := strings.Index(s, "{")
	end := strings.LastIndex(s, "}")
	if start < 0 || end <= start {
		return s
	}
	return s[start : end+1]
}

// --- Deferred / digest flushing -------------------------------------------

// flushDueReports groups undelivered done tasks whose merge window
// has elapsed or whose quiet-hours deferral has ended, per chat, and
// flushes each group as one digest. Called by heartbeat and on user
// interaction (next-interaction delivery). Returns tasks flushed.
func (s *Service) flushDueReports(now time.Time) int {
	reg := s.dispatchRegistry()
	if reg == nil {
		return 0
	}
	scan, err := reg.HeartbeatScanAt(now, dispatch.HeartbeatConfig{})
	if err != nil {
		return 0
	}
	window := s.dispatchMergeWindow()
	groups := map[string][]*dispatch.Task{}
	for _, t := range scan.Undelivered {
		if t.Status != dispatch.StatusDone {
			continue
		}
		dec := dispatch.DecideReport(t, s.reportContextFor(t))
		switch dec.Action {
		case dispatch.ReportMerge:
			finished, perr := time.Parse(time.RFC3339, t.FinishedAt)
			if perr == nil && now.Sub(finished) < window {
				continue // still inside the merge window; batcher owns it
			}
		case dispatch.ReportDefer:
			continue // still quiet; digest hour / interaction flushes
		default:
			continue // silent/now handled by heartbeat scan
		}
		key := chatKey(t.AccountID, t.ChatID)
		groups[key] = append(groups[key], t)
	}
	flushed := 0
	for _, tasks := range groups {
		s.flushReportTasks(tasks)
		flushed += len(tasks)
	}
	return flushed
}

// flushDeferredForChat delivers quiet-hours-deferred reports when the
// user interacts again (design §7: 合併進下次互動）. It runs even
// when dispatcher_enabled was switched off mid-flight (audit M16):
// existing tasks still finish delivering; only new dispatch stops.
func (s *Service) flushDeferredForChat(accountID string, chatID int64) {
	s.syncHeartbeatLoop()
	reg := s.dispatchRegistry()
	if reg == nil {
		return
	}
	tasks, err := reg.ListTasks(accountID, chatID, 20, dispatch.StatusDone)
	if err != nil {
		return
	}
	var due []*dispatch.Task
	for _, t := range tasks {
		if t.DeliveredAt != "" {
			continue
		}
		dec := dispatch.DecideReport(t, s.reportContextFor(t))
		if dec.Action == dispatch.ReportDefer || dec.Action == dispatch.ReportMerge {
			due = append(due, t)
		}
	}
	if len(due) > 0 {
		// Interaction ends the deferral; deliver as one digest now.
		// The synthetic digest is recorded, not injected as a turn,
		// so it never hijacks the user's current message.
		s.flushReportTasks(due)
	}
}

// --- Outbox / inbox redelivery sweep (audit M4) -----------------------------

// outboxRedeliverGrace is how old a pending outbox intent must be
// before heartbeat treats it as a crashed/failed delivery and
// redelivers. The grace keeps the sweep from racing an in-flight
// send in this process.
const outboxRedeliverGrace = 90 * time.Second

// redeliverPendingOutbox actually delivers pending outbox intents
// (previously heartbeat only counted them). A pending row whose
// task is terminal/paused means the delivery either never happened
// (crash after claim, send failure) or happened but the mark was
// lost; redelivering is the at-least-once choice. Silent-policy
// tasks are marked sent without sending; quiet-hours deferrals
// stay pending until the digest/interaction flush. Returns the
// number of intents resolved.
func (s *Service) redeliverPendingOutbox(now time.Time) int {
	reg := s.dispatchRegistry()
	if reg == nil {
		return 0
	}
	pending, err := reg.PendingOutbox(200)
	if err != nil {
		return 0
	}
	resolved := 0
	seen := map[string]bool{}
	for _, ob := range pending {
		if ob.TaskID == "" || seen[ob.TaskID] {
			continue
		}
		seen[ob.TaskID] = true
		if created, perr := time.Parse(time.RFC3339, ob.CreatedAt); perr == nil &&
			now.Sub(created) < outboxRedeliverGrace {
			continue // possibly in-flight; next tick decides
		}
		task, gerr := reg.GetTask(ob.TaskID)
		if gerr != nil || !(task.Status.Terminal() || task.Status == dispatch.StatusPaused) {
			continue
		}
		dec := dispatch.DecideReport(task, s.reportContextFor(task))
		switch dec.Action {
		case dispatch.ReportSilent:
			reg.MarkDelivered(task.ID)
			s.markDispatchOutboxSent(task.ID)
			resolved++
		case dispatch.ReportDefer:
			continue // quiet hours: digest/interaction owns it
		default:
			if task.DeliveredAt != "" {
				// Claimed but outbox never marked: the send may
				// have been lost in the claim->send crash window.
				// Re-inject once, then mark the intent sent so
				// this does not repeat every tick.
				s.injectDispatchNotice(task)
				s.markDispatchOutboxSent(task.ID)
				s.deliverBackgroundCursorResult(task)
				resolved++
			} else {
				s.flushReportTasks([]*dispatch.Task{task})
				if cur, cerr := reg.GetTask(task.ID); cerr == nil && cur.DeliveredAt != "" {
					resolved++
				}
			}
		}
	}
	if resolved > 0 && s.Store != nil {
		s.Store.Log("info", fmt.Sprintf("dispatcher outbox sweep: redelivered/resolved %d pending intents", resolved))
	}
	return resolved
}

// replayPendingInbox replays unprocessed handoff/failure inbox
// events whose task finished but was never delivered (crash between
// Emit and delivery). Events for already-delivered tasks are marked
// processed (cleanup); steer/question events are left pending for
// the executor/awakeable paths that own them. Quiet-hours deferrals
// stay pending. Returns events resolved.
func (s *Service) replayPendingInbox(now time.Time) int {
	reg := s.dispatchRegistry()
	if reg == nil {
		return 0
	}
	events, err := reg.PendingInbox(200)
	if err != nil {
		return 0
	}
	resolved := 0
	for _, ev := range events {
		if ev.Kind != dispatch.EventHandoff && ev.Kind != dispatch.EventFailure {
			continue
		}
		if created, perr := time.Parse(time.RFC3339, ev.CreatedAt); perr == nil &&
			now.Sub(created) < outboxRedeliverGrace {
			continue
		}
		task, gerr := reg.GetTask(ev.TaskID)
		if gerr != nil {
			continue
		}
		if task.DeliveredAt != "" {
			reg.MarkInboxProcessed(ev.ID)
			resolved++
			continue
		}
		if !(task.Status.Terminal() || task.Status == dispatch.StatusPaused) {
			continue
		}
		dec := dispatch.DecideReport(task, s.reportContextFor(task))
		switch dec.Action {
		case dispatch.ReportSilent:
			reg.MarkDelivered(task.ID)
			s.markDispatchOutboxSent(task.ID)
			reg.MarkInboxProcessed(ev.ID)
			resolved++
		case dispatch.ReportDefer:
			continue
		default:
			s.flushReportTasks([]*dispatch.Task{task})
			if cur, cerr := reg.GetTask(task.ID); cerr == nil && cur.DeliveredAt != "" {
				reg.MarkInboxProcessed(ev.ID)
				resolved++
			}
		}
	}
	return resolved
}

// --- Heartbeat loop ---------------------------------------------------------

// syncHeartbeatLoop reconciles the heartbeat loop with settings
// (audit M16): the loop runs whenever dispatch_heartbeat_seconds>0
// regardless of dispatcher_enabled, because the tick itself decides
// full vs delivery-only behavior — that is what lets a mid-flight
// flag flip take effect without a restart, lets existing tasks
// finish delivering after the flag goes off, and lets re-enabling
// resume full heartbeat on the next tick. Changing the interval
// value itself still needs a restart (ticker period is fixed at
// start); 0 stops the loop.
func (s *Service) syncHeartbeatLoop() {
	if s.dispatchSettingInt("dispatch_heartbeat_seconds", 30) <= 0 {
		s.stopHeartbeatLoop()
		return
	}
	s.startHeartbeatLoop()
}

func (s *Service) stopHeartbeatLoop() {
	s.reportMu.Lock()
	stop := s.heartbeatStop
	s.heartbeatStop = nil
	s.reportMu.Unlock()
	if stop != nil {
		close(stop)
	}
}

func (s *Service) startHeartbeatLoop() {
	sec := s.dispatchSettingInt("dispatch_heartbeat_seconds", 30)
	if sec <= 0 {
		return
	}
	s.reportMu.Lock()
	if s.heartbeatStop != nil {
		s.reportMu.Unlock()
		return
	}
	stop := make(chan struct{})
	s.heartbeatStop = stop
	s.reportMu.Unlock()
	go func() {
		ticker := time.NewTicker(time.Duration(sec) * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				s.heartbeatTick(time.Now())
			}
		}
	}()
}

// heartbeatTick is one heartbeat pass: due-report digest flush, the
// pure-DB scan actions, and throttled proposal consolidation. Idle
// ticks make zero model calls and send nothing.
//
// Flag switched off mid-flight (audit M16): the tick degrades to
// delivery-only收尾 — due reports, outbox redelivery and inbox
// replay still finish existing tasks' delivery, but no claim
// nudges, stale/deadline notices, proposal consolidation or
// proactive patrols/digests run, and nil is returned (the
// pre-existing disabled contract). Re-enabling resumes the full
// tick on the next interval; no restart needed for the flag itself.
func (s *Service) heartbeatTick(now time.Time) *dispatch.HeartbeatResult {
	if !s.dispatcherEnabled() {
		s.flushDueReports(now)
		s.redeliverPendingOutbox(now)
		s.replayPendingInbox(now)
		s.sweepBackgroundCursorResults()
		return nil
	}
	mgr := s.dispatchManager()
	if mgr == nil {
		return nil
	}
	// Claim loop gating (audit M16): Start is idempotent; ensuring
	// it here lets a mid-flight flag flip back on resume claiming
	// queued/expired tasks without a restart or a new dispatch.
	mgr.Start()
	s.flushDueReports(now)
	res, err := mgr.HeartbeatOnce(now, dispatch.HeartbeatConfig{
		StaleSteerFirst: s.staleSteerFirst(),
	}, func(t *dispatch.Task) dispatch.ReportContext { return s.reportContextFor(t) })
	if err != nil {
		if s.Store != nil {
			s.Store.Log("warn", "dispatcher heartbeat: "+err.Error())
		}
		return nil
	}
	if s.Store != nil && (len(res.ParkedOverdue)+len(res.Delivered)+len(res.StaleNotified) > 0) {
		s.Store.Log("info", fmt.Sprintf(
			"dispatcher heartbeat: parked=%d delivered=%d silenced=%d stale=%d suppressed=%d model_calls=%d",
			len(res.ParkedOverdue), len(res.Delivered), len(res.Silenced),
			len(res.StaleNotified), res.StaleSuppressed, res.ModelCalls))
	}
	// Delivery reliability sweep (audit M4): pending outbox intents
	// and handoff/failure inbox events are actually redelivered,
	// not just counted.
	s.redeliverPendingOutbox(now)
	s.replayPendingInbox(now)
	// Background Cursor full results whose report was delivered but
	// whose full result is still unsent (failure/crash) are retried.
	s.sweepBackgroundCursorResults()
	// Proposal consolidation at most hourly (sleep-time cadence).
	s.reportMu.Lock()
	due := now.Sub(s.lastConsolidation) >= time.Hour
	if due {
		s.lastConsolidation = now
	}
	s.reportMu.Unlock()
	if due {
		s.consolidateAllProposals()
	}
	// Phase 3 proactive pass: watchlist patrols + morning digest
	// (opt-in, capped; idle = zero model calls).
	if pres := s.proactivePass(now); s.Store != nil &&
		(pres.PatrolsDispatched+pres.DigestsSent > 0) {
		s.Store.Log("info", fmt.Sprintf(
			"dispatcher proactive: patrols=%d capped=%d digests=%d",
			pres.PatrolsDispatched, pres.PatrolsCapped, pres.DigestsSent))
	}
	return res
}

// staleTaskNotice is the proactive stale-running notice (capped and
// deduped by heartbeat; deterministic template, zero model calls).
func (s *Service) staleTaskNotice(task *dispatch.Task) {
	text := fmt.Sprintf("背景任務「%s」（%s）已一段時間沒有進度更新（最後進度：%s）。要我查狀態、補需求還是取消？",
		task.Title, task.ID, dispatch.TruncateRunes(task.ProgressNote, 120))
	sentID := s.sendBubbles(context.Background(), task.AccountID, task.ChatID, text, task.Brief.OriginMsgID)
	if s.Store != nil {
		s.Store.AuditTask(task.AccountID, "dispatch", "direct_notice",
			fmt.Sprintf("stale-notice %s chat=%d", task.ID, task.ChatID), text, "", task.ID)
	}
	if s.Memory != nil {
		chatType := task.ChatType
		if chatType == "" {
			chatType = "private"
		}
		_ = s.Memory.Record(task.AccountID, task.ChatID, chatType, 0, "assistant", "assistant", text, sentID)
	}
}

// --- Approval awakeables ----------------------------------------------------

// deliverWaitingTask surfaces a waiting_input/waiting_approval task to
// the operator DM as a question (buttons when options exist) and
// records the awakeable link: the operator's reply/button answer
// signals the parked task, which resumes from checkpoint. No
// goroutine polls. Falls back to the foreground notice when the
// operator DM is unreachable.
func (s *Service) deliverWaitingTask(task *dispatch.Task) bool {
	reg := s.dispatchRegistry()
	if reg == nil || s.Store == nil {
		return s.injectDispatchNotice(task)
	}
	// Dedupe per status+version (same notice never sent twice).
	// Payload is a legal versioned envelope (audit L7), not "{}".
	payload := dispatch.DeliverNoticeEnvelope(task)
	inserted, _ := reg.AddInbox(dispatch.InboxEvent{
		AccountID: task.AccountID, ChatID: task.ChatID, TaskID: task.ID,
		Kind:        dispatch.EventProgress,
		DedupeKey:   fmt.Sprintf("deliver-notice:%s:%s:%d", task.ID, task.Status, task.Version),
		PayloadJSON: payload,
	})
	if !inserted {
		return true
	}
	question, options := s.taskWaitQuestion(task)
	approvalID := secrets.NewID()
	expires := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
	if task.WakeAt != "" {
		expires = task.WakeAt
	}
	if _, err := s.Store.DB().Exec(`INSERT INTO approvals(id,kind,ref_id,payload,status,created_at,expires_at)
		VALUES(?,'ask_person',?,?,'pending',?,?)`,
		approvalID, task.AccountID, question, store.Now(), expires); err != nil {
		return s.injectDispatchNotice(task)
	}
	_ = s.Store.SetSetting("task_wait:"+approvalID, task.ID)
	s.SetApprovalMeta(approvalID, task.AccountID, task.ChatID, "subagent")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	chatID, msgID, err := s.SendOperatorQuestion(ctx, task.AccountID, approvalID, question, options)
	if err != nil {
		// Operator DM unreachable: foreground notice is the fallback;
		// the awakeable row stays so a later answer still signals.
		return s.injectDispatchNotice(task)
	}
	if chatID != 0 || msgID != 0 {
		_, _ = s.Store.DB().Exec(`UPDATE approvals SET chat_id=?, tg_msg_id=? WHERE id=?`,
			chatID, msgID, approvalID)
	}
	if s.Memory != nil {
		_ = s.Memory.Record(task.AccountID, chatID, "private", 0, "assistant", "assistant", question, msgID)
	}
	s.Store.AuditTask(task.AccountID, "dispatch", "direct_notice",
		fmt.Sprintf("waiting-question %s status=%s chat=%d", task.ID, task.Status, chatID),
		dispatch.TruncateRunes(question, 500), "", task.ID)
	return true
}

// taskWaitQuestion renders the waiting question + options from the
// latest question/approval inbox event.
func (s *Service) taskWaitQuestion(task *dispatch.Task) (string, []string) {
	question := task.ProgressNote
	var options []string
	if reg := s.dispatchRegistry(); reg != nil {
		events, _ := reg.InboxForTask(task.ID, dispatch.EventQuestion, dispatch.EventApprovalRequest)
		for i := len(events) - 1; i >= 0; i-- {
			env, err := dispatch.ParseEnvelope(events[i].PayloadJSON)
			if err != nil {
				continue
			}
			var data struct {
				Question string   `json:"question"`
				Options  []string `json:"options"`
			}
			if json.Unmarshal(env.Data, &data) == nil && data.Question != "" {
				question = data.Question
				options = data.Options
				break
			}
		}
	}
	kind := "需要你回答"
	if task.Status == dispatch.StatusWaitingApproval {
		kind = "需要你核准"
	}
	text := fmt.Sprintf("背景任務「%s」（%s）%s：\n%s\n直接回覆這則訊息即可，任務會接著跑；也可以用 task_steer %s <答案>。",
		task.Title, task.ID, kind, question, task.ID)
	return text, options
}

// signalTaskAnswer wakes a parked task when its operator question is
// answered (reply/button/answer command). No-op for plain ask_person.
func (s *Service) signalTaskAnswer(approvalID, answer string, decline bool) {
	if s.Store == nil {
		return
	}
	taskID := s.Store.GetSetting("task_wait:" + approvalID)
	if taskID == "" {
		return
	}
	_ = s.Store.SetSetting("task_wait:"+approvalID, "")
	text := "operator 回答：" + answer
	if decline {
		text = "operator 拒絕/取消了這個請求（" + answer + "）。請不要執行被拒的動作，改走替代方案或結束任務並說明。"
	}
	mgr := s.dispatchManager()
	if mgr == nil {
		return
	}
	if _, err := mgr.SignalTask(taskID, dispatch.EventSteer,
		"answer:"+approvalID, map[string]any{"text": text}); err == nil {
		s.Store.Log("info", fmt.Sprintf("dispatcher awakeable: task %s signalled by operator answer", taskID))
	}
}

// signalPaymentTask wakes a task parked on a payment intent when the
// operator approves/rejects it in private chat (ADR-0004 path).
func (s *Service) signalPaymentTask(intentID, outcome string) {
	if s.Store == nil {
		return
	}
	taskID := s.Store.GetSetting("payment_task:" + intentID)
	if taskID == "" {
		return
	}
	_ = s.Store.SetSetting("payment_task:"+intentID, "")
	mgr := s.dispatchManager()
	if mgr == nil {
		return
	}
	_, _ = mgr.SignalTask(taskID, dispatch.EventSteer,
		"payment:"+intentID, map[string]any{"text": "付款審批結果（intent " + intentID + "）：" + outcome})
}

// --- Bench dispatch entry points (audit M20) --------------------------------
//
// cmd/benchadapter's dispatch mode (BENCH_DISPATCH=1) drives the
// real dispatch path — same guard/persist/claim/executor/handoff as
// the dispatch_task tool — through these narrow wrappers, because
// BenchTools replaces the tool registry and would otherwise hide
// dispatch_task from the bench model. Production code does not use
// them; the tool path remains the only production entry.

// BenchDispatchTask dispatches one background subagent task for the
// bench operator chat and returns the dispatch ack JSON.
func (s *Service) BenchDispatchTask(ctx context.Context, accountID string, chatID int64, brief dispatch.Brief) (string, error) {
	tc := core.ToolContext{
		AccountID: accountID, ChatID: chatID, ChatType: "private",
		SenderID: chatID, SenderName: "bench", Initiator: "operator",
		FullAccess: true,
	}
	return s.dispatchTaskTool(ctx, tc, brief, "subagent", 0)
}

// BenchTaskStatus / BenchTaskCancel / BenchTaskSteer mirror the
// task_* tools for the bench operator chat.
func (s *Service) BenchTaskStatus(ctx context.Context, accountID string, chatID int64, taskID string) (string, error) {
	return s.taskStatusTool(ctx, benchToolContext(accountID, chatID), taskID)
}

func (s *Service) BenchTaskCancel(ctx context.Context, accountID string, chatID int64, taskID, reason string) (string, error) {
	return s.taskCancelTool(ctx, benchToolContext(accountID, chatID), taskID, reason)
}

func (s *Service) BenchTaskSteer(ctx context.Context, accountID string, chatID int64, taskID, text string) (string, error) {
	return s.taskSteerTool(ctx, benchToolContext(accountID, chatID), taskID, text)
}

func benchToolContext(accountID string, chatID int64) core.ToolContext {
	return core.ToolContext{
		AccountID: accountID, ChatID: chatID, ChatType: "private",
		SenderID: chatID, SenderName: "bench", Initiator: "operator",
		FullAccess: true,
	}
}

// BenchDrainResult reports the registry state after a drain.
type BenchDrainResult struct {
	Tasks   []*dispatch.Task // all tasks for the account, newest first
	Drained bool             // no queued/running tasks remain
}

// BenchDrainDispatch waits until no queued/running dispatch tasks
// remain for the account (waiting/paused tasks are reported, not
// waited on — they need an operator), flushing due reports and the
// outbox/inbox sweep each poll so handoff delivery completes inside
// the drain. This is the CTRB dispatch measurement boundary: the
// bench scores task completion + handoff, not the foreground ack.
// Polling is pure DB (zero model calls), like heartbeat idle.
func (s *Service) BenchDrainDispatch(ctx context.Context, accountID string, timeout time.Duration) (*BenchDrainResult, error) {
	reg := s.dispatchRegistry()
	if reg == nil {
		return nil, fmt.Errorf("bench drain: no dispatch registry")
	}
	deadline := time.Now().Add(timeout)
	for {
		s.flushDueReports(time.Now())
		s.redeliverPendingOutbox(time.Now())
		s.replayPendingInbox(time.Now())
		active, err := reg.ListTasks(accountID, 0, 50,
			dispatch.StatusQueued, dispatch.StatusRunning)
		if err != nil {
			return nil, err
		}
		if len(active) == 0 {
			tasks, err := reg.ListTasks(accountID, 0, 50)
			if err != nil {
				return nil, err
			}
			return &BenchDrainResult{Tasks: tasks, Drained: true}, nil
		}
		if time.Now().After(deadline) {
			tasks, _ := reg.ListTasks(accountID, 0, 50)
			return &BenchDrainResult{Tasks: tasks, Drained: false}, nil
		}
		select {
		case <-ctx.Done():
			tasks, _ := reg.ListTasks(accountID, 0, 50)
			return &BenchDrainResult{Tasks: tasks, Drained: false}, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// --- Memory proposal consolidation -------------------------------------------

// ProposalStats summarizes one consolidation pass over the subagent
// memory-proposal queue.
type ProposalStats struct {
	Pending      int
	Deduped      int
	Conflicts    int // similar to an approved value: operator-only
	AutoApproved int
}

// consolidateAllProposals runs the queue pass for every account with
// pending subagent proposals.
func (s *Service) consolidateAllProposals() {
	if s.Store == nil || s.Memory == nil {
		return
	}
	rows, err := s.Store.DB().Query(`SELECT DISTINCT account_id FROM memories
		WHERE status='pending' AND source LIKE 'subagent:%'`)
	if err != nil {
		return
	}
	var accounts []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			accounts = append(accounts, id)
		}
	}
	rows.Close()
	for _, id := range accounts {
		stats := s.ConsolidateMemoryProposals(id)
		if stats.Pending > 0 {
			s.Store.Log("info", fmt.Sprintf(
				"memory proposal consolidation account=%s pending=%d deduped=%d conflicts=%d auto_approved=%d",
				id, stats.Pending, stats.Deduped, stats.Conflicts, stats.AutoApproved))
		}
	}
}

// ConsolidateMemoryProposals is the sleep-time pass over pending
// subagent proposals (design §4.5/§10 Phase 2): exact duplicates are
// rejected, proposals similar to an approved value are conflicts that
// stay pending for the operator (a subagent proposal can never
// supersede an operator-approved value — replaces_id is stripped and
// approval never retires the approved row), and non-conflicting
// proposals auto-approve only when the operator enabled it.
// Deterministic; zero model calls.
func (s *Service) ConsolidateMemoryProposals(accountID string) ProposalStats {
	var stats ProposalStats
	if s.Store == nil || s.Memory == nil {
		return stats
	}
	rows, err := s.Store.DB().Query(`SELECT id, scope, chat_id, content, COALESCE(replaces_id,'')
		FROM memories WHERE account_id=? AND status='pending' AND source LIKE 'subagent:%'
		ORDER BY created_at ASC`, accountID)
	if err != nil {
		return stats
	}
	type proposal struct {
		id, scope, content, replaces string
		chatID                       int64
	}
	var proposals []proposal
	for rows.Next() {
		var p proposal
		if rows.Scan(&p.id, &p.scope, &p.chatID, &p.content, &p.replaces) == nil {
			proposals = append(proposals, p)
		}
	}
	rows.Close()
	stats.Pending = len(proposals)
	if len(proposals) == 0 {
		return stats
	}
	approved, _ := s.approvedMemories(accountID)
	autoApprove := s.dispatchSettingBool("dispatch_proposal_autoapprove", false)
	seen := map[string]string{} // normalized content -> kept id
	for _, p := range proposals {
		// A subagent proposal must never carry a supersede target.
		if p.replaces != "" {
			_, _ = s.Store.DB().Exec(`UPDATE memories SET replaces_id='' WHERE id=?`, p.id)
		}
		key := normalizeProposalContent(p.content)
		if kept, dup := seen[key]; dup && kept != p.id {
			_ = s.Memory.SetStatus(p.id, "rejected")
			stats.Deduped++
			continue
		}
		seen[key] = p.id
		if proposalConflicts(p.content, approved) {
			stats.Conflicts++
			continue // operator-only; never auto, never supersede
		}
		if autoApprove {
			if _, err := s.Memory.ApproveMemory(p.id); err == nil {
				s.Memory.EmbedMemoryAsync(p.id)
				stats.AutoApproved++
			}
		}
	}
	return stats
}

func (s *Service) approvedMemories(accountID string) ([]memoryLongTerm, error) {
	rows, err := s.Store.DB().Query(`SELECT id, content, source FROM memories
		WHERE account_id=? AND status='approved'`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []memoryLongTerm
	for rows.Next() {
		var m memoryLongTerm
		if rows.Scan(&m.ID, &m.Content, &m.Source) == nil {
			out = append(out, m)
		}
	}
	return out, rows.Err()
}

// memoryLongTerm is the minimal approved-memory shape for conflicts.
type memoryLongTerm struct {
	ID      string
	Content string
	Source  string
}

func normalizeProposalContent(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(s))), " ")
}

// proposalConflicts reports whether a proposal is similar enough to an
// approved value that approving it could shadow that value (bigram
// containment ≥0.6 either way, or one contains the other).
func proposalConflicts(content string, approved []memoryLongTerm) bool {
	c := normalizeProposalContent(content)
	for _, a := range approved {
		ac := normalizeProposalContent(a.Content)
		if ac == "" || c == "" {
			continue
		}
		if strings.Contains(ac, c) || strings.Contains(c, ac) {
			return true
		}
		if bigramContainment(c, ac) >= 0.6 || bigramContainment(ac, c) >= 0.6 {
			return true
		}
	}
	return false
}

func bigramContainment(a, b string) float64 {
	grams := runeBigrams(a)
	if len(grams) == 0 {
		return 0
	}
	hit := 0
	for _, g := range grams {
		if strings.Contains(b, g) {
			hit++
		}
	}
	return float64(hit) / float64(len(grams))
}
