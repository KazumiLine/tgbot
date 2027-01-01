package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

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
// Settings (all optional):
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
	ctx := dispatch.ReportContext{
		Now:        now,
		LocalHour:  now.In(s.reportLocation()).Hour(),
		QuietStart: s.dispatchSettingInt("dispatch_quiet_start", 0),
		QuietEnd:   s.dispatchSettingInt("dispatch_quiet_end", 7),
	}
	if s.Store != nil {
		var last string
		_ = s.Store.DB().QueryRow(`SELECT COALESCE(MAX(created_at),'') FROM messages
			WHERE account_id=? AND chat_id=? AND role='user'`,
			task.AccountID, task.ChatID).Scan(&last)
		if t, err := time.Parse(time.RFC3339, last); err == nil {
			ctx.LastUserAt = t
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

// flushReportTasks delivers a coalesced batch: one task keeps the
// foreground-synthesis handoff; several become one deterministic
// digest bubble (title + one-line summary each, quoting the origin
// message) recorded in history — zero model calls for the digest.
func (s *Service) flushReportTasks(tasks []*dispatch.Task) {
	reg := s.dispatchRegistry()
	if reg == nil || len(tasks) == 0 {
		return
	}
	tasks = s.judgeReportBatch(tasks)
	var claimed []*dispatch.Task
	for _, t := range tasks {
		if reg.MarkDelivered(t.ID) {
			claimed = append(claimed, t)
			s.markDispatchOutboxSent(t.ID)
		}
	}
	if len(claimed) == 0 {
		return
	}
	if len(claimed) == 1 {
		s.injectDispatchNotice(claimed[0])
		return
	}
	sort.Slice(claimed, func(i, j int) bool { return claimed[i].CreatedAt < claimed[j].CreatedAt })
	var lines []string
	lines = append(lines, fmt.Sprintf("背景任務彙報（%d 件完成）：", len(claimed)))
	replyTo := 0
	for _, t := range claimed {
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
	first := claimed[0]
	sentID := s.sendBubbles(context.Background(), first.AccountID, first.ChatID, text, replyTo)
	if s.Memory != nil {
		chatType := first.ChatType
		if chatType == "" {
			chatType = "private"
		}
		_ = s.Memory.Record(first.AccountID, first.ChatID, chatType, 0, "assistant", "assistant", text, sentID)
	}
	if s.Store != nil {
		s.Store.LogChat("info", first.AccountID, first.ChatID,
			fmt.Sprintf("dispatch merged report delivered: %d tasks", len(claimed)))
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
	if s.Store == nil || s.Store.GetSetting("dispatch_report_judge") != "1" {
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
	out, err := s.generateUtility(ctx, acct,
		"你是回報判斷器。以下巡檢任務結果可能含異常。只回 JSON 物件，key 是任務 id，value 是 \"report\"（值得通知使用者）或 \"silent\"（無異常不用吵）。不要其他文字。",
		strings.Join(lines, "\n"))
	if err != nil {
		return tasks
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
// user interacts again (design §7: 合併進下次互動）.
func (s *Service) flushDeferredForChat(accountID string, chatID int64) {
	reg := s.dispatchRegistry()
	if reg == nil || !s.dispatcherEnabled() {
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

// --- Heartbeat loop ---------------------------------------------------------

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
func (s *Service) heartbeatTick(now time.Time) *dispatch.HeartbeatResult {
	if !s.dispatcherEnabled() {
		return nil
	}
	mgr := s.dispatchManager()
	if mgr == nil {
		return nil
	}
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
	inserted, _ := reg.AddInbox(dispatch.InboxEvent{
		AccountID: task.AccountID, ChatID: task.ChatID, TaskID: task.ID,
		Kind:        dispatch.EventProgress,
		DedupeKey:   fmt.Sprintf("deliver-notice:%s:%s:%d", task.ID, task.Status, task.Version),
		PayloadJSON: "{}",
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
	autoApprove := s.Store.GetSetting("dispatch_proposal_autoapprove") == "1"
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
