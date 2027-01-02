package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"tgagent/internal/core"
	"tgagent/internal/dispatch"
)

// Dispatcher Phase 3 wiring (docs/dispatcher-design.md §8/§9/§10):
// proactive advancement (stale steer-first, queued-stuck and
// deadline notices, watchlist patrols, Feed-style morning digest)
// and the taint-lite park hook. Every proactive act is deduped and
// capped; idle heartbeat ticks still make zero model calls —
// patrol dispatch is the only model-spending act and it is opt-in.
//
// Settings (all optional, conservative defaults):
//   dispatch_proactive_enabled=1    watchlist patrols + digest on
//   dispatch_proactive_daily_cap    patrols per account per day (3)
//   dispatch_patrol_token_budget    per-patrol token budget (20000)
//   dispatch_digest_hour            morning digest hour (8)
//   dispatch_stale_steer_first=0    disable steer-first (Phase 2
//                                   notify-immediately behavior)
//   taint_lite_enabled=0            disable the taint gate

func (s *Service) proactiveEnabled() bool {
	return s.dispatchSettingBool("dispatch_proactive_enabled", false)
}

func (s *Service) staleSteerFirst() bool {
	return s.dispatchSettingBool("dispatch_stale_steer_first", true)
}

// parkTaskForApproval parks a background task in waiting_approval
// linked to an existing approval row (taint gate): the operator
// already got the approval card, so no second question is sent;
// approve/deny signals the task via the task_wait link.
func (s *Service) parkTaskForApproval(tc core.ToolContext, approvalID, question string) error {
	reg := s.dispatchRegistry()
	if reg == nil || tc.TaskID == "" {
		return fmt.Errorf("no dispatch registry/task")
	}
	t, err := reg.GetTask(tc.TaskID)
	if err != nil {
		return err
	}
	if t.Status != dispatch.StatusRunning {
		return nil // already parked/terminal; approval card stands
	}
	// Park fenced to the attempt's lease owner (audit M12); owner
	// rides ToolContext, falling back to the task row.
	owner := tc.TaskLeaseOwner
	if owner == "" {
		owner = t.LeaseOwner
	}
	updated, err := reg.ParkTask(tc.TaskID, owner, dispatch.StatusWaitingApproval,
		dispatch.TransitionOpts{
			ProgressNote: dispatch.TruncateRunes(question, 200),
			Detail:       "taint-approval:" + approvalID,
		})
	if err != nil {
		return err
	}
	_, _ = reg.Emit(updated, dispatch.EventApprovalRequest, "",
		map[string]any{"question": question, "approval_id": approvalID})
	if s.Store != nil {
		_ = s.Store.SetSetting("task_wait:"+approvalID, tc.TaskID)
	}
	return nil
}

// --- Watchlist management (watch_manage tool) ---------------------------

func (s *Service) watchManageTool(_ context.Context, tc core.ToolContext,
	action, id, title, prompt string, intervalHours int, enabled bool) (string, error) {
	if tc.Initiator != "operator" || tc.ReadOnly {
		return "", fmt.Errorf("watch_manage 僅限操作者使用")
	}
	reg := s.dispatchRegistry()
	if reg == nil {
		return "", fmt.Errorf("watch_manage unavailable: no store")
	}
	switch action {
	case "add":
		if strings.TrimSpace(prompt) == "" {
			return "", fmt.Errorf("watch_manage add needs prompt (what to check)")
		}
		item, err := reg.AddWatchItem(&dispatch.WatchItem{
			AccountID: tc.AccountID, ChatID: tc.ChatID,
			Title: title, Prompt: prompt,
			IntervalHours: intervalHours, Enabled: true,
		})
		if err != nil {
			return "", err
		}
		note := ""
		if !s.proactiveEnabled() {
			note = "（注意：dispatch_proactive_enabled 未開啟，巡檢不會自動跑）"
		}
		out, _ := json.Marshal(item)
		return string(out) + note, nil
	case "list":
		items, err := reg.ListWatchItems(tc.AccountID)
		if err != nil {
			return "", err
		}
		if len(items) == 0 {
			return "關注清單是空的。", nil
		}
		out, _ := json.Marshal(items)
		return string(out), nil
	case "remove":
		if id == "" || !reg.DeleteWatchItem(id) {
			return "", fmt.Errorf("watch item %q not found", id)
		}
		return "removed " + id, nil
	case "toggle":
		if id == "" || !reg.SetWatchEnabled(id, enabled) {
			return "", fmt.Errorf("watch item %q not found", id)
		}
		return fmt.Sprintf("watch %s enabled=%v", id, enabled), nil
	default:
		return "", fmt.Errorf("watch_manage action must be add|list|remove|toggle")
	}
}

// --- Proactive heartbeat pass -------------------------------------------

// ProactiveResult reports one proactive pass for tests/logs.
type ProactiveResult struct {
	PatrolsDispatched int
	PatrolsCapped     int
	DigestsSent       int
}

// proactivePass runs after the Phase 2 heartbeat scan: watchlist
// patrols and the morning digest, both opt-in and capped. Stale
// steer/queued/deadline actions happen inside HeartbeatOnce via
// manager callbacks.
func (s *Service) proactivePass(now time.Time) *ProactiveResult {
	res := &ProactiveResult{}
	if !s.proactiveEnabled() || !s.dispatcherEnabled() {
		return res
	}
	reg := s.dispatchRegistry()
	mgr := s.dispatchManager()
	if reg == nil || mgr == nil {
		return res
	}
	capPerDay := s.dispatchSettingInt("dispatch_proactive_daily_cap", 3)
	if capPerDay < 0 {
		capPerDay = 0 // audit M17: negative cap must not mean unlimited patrols
	}
	patrolBudget := int64(s.dispatchSettingInt("dispatch_patrol_token_budget", 20000))
	if patrolBudget <= 0 {
		patrolBudget = 20000
	}

	// Watchlist patrols: read-only, heartbeat-initiated (§7 patrol
	// policy silences no-anomaly results), idempotent per slot,
	// daily-capped, foreground reserve respected via the guard.
	if due, err := reg.DueWatchItems(now); err == nil {
		for _, item := range due {
			// Reserve first (records nothing): unified daily cap +
			// slot check under the Asia/Taipei ProactiveDate bucket
			// (audit M6/M7). Guard failure releases the reservation
			// so neither slot nor cap is consumed.
			reservation, capped, ok := reg.ReservePatrol(item, now, capPerDay)
			if !ok {
				if capped {
					res.PatrolsCapped++
				}
				continue
			}
			slotKey := dispatch.WatchSlotKey(item, now)
			brief := dispatch.Brief{
				Title:        "關注巡檢：" + item.Title,
				Goal:         item.Prompt,
				DoneCriteria: "回報檢查結果；無異常就一句話說明正常，有異常說明異常內容與建議",
				OutputFormat: "一句到三句摘要",
				ReadOnly:     true,
				TokenBudget:  patrolBudget,
				TopicTags:    []string{"watchlist", item.ID},
			}
			var dailyBudget int64
			if acct, aerr := s.LoadAccount(item.AccountID); aerr == nil {
				dailyBudget = acct.DailyTokenBudget
			}
			patrolAdm := dispatch.AdmissionInput{Source: dispatch.SourcePatrol, InAllowlist: true}
			guarded, gerr := dispatch.GuardDispatch(dispatch.GuardInput{
				Brief: brief, ParentDepth: 0, ParentReadOnly: true,
				DailyRemaining: s.dailyBudgetRemaining(item.AccountID),
				DailyBudget:    dailyBudget,
				DailyUsedToday: reg.AccountDailyTokenUsed(item.AccountID, ""),
				Admission:      &patrolAdm,
				TaskKind:       dispatch.KindSubagent,
			})
			if gerr != nil {
				reg.ReleasePatrol(reservation)
				if s.Store != nil {
					s.Store.Log("warn", "proactive patrol guard: "+gerr.Error())
				}
				continue
			}
			// Commit after the guard passes, before creating the
			// task: the slot record + unified-cap charge land once
			// (crash-safe dedupe), and a lost commit means another
			// dispatcher won the slot/cap — do not dispatch.
			if !reg.CommitPatrol(reservation, "") {
				res.PatrolsCapped++
				continue
			}
			task := &dispatch.Task{
				AccountID: item.AccountID, ChatID: item.ChatID,
				ChatType: "private", Initiator: "heartbeat",
				Kind: dispatch.KindSubagent, Title: guarded.Brief.Title,
				Brief: guarded.Brief, ReadOnly: true,
				Depth: guarded.Depth, TokenBudget: guarded.Brief.TokenBudget,
				MaxAttempts: 2, DeliveryMode: "wake",
				IdempotencyKey: slotKey,
			}
			stored, created, cerr := reg.CreateTask(task)
			if cerr != nil {
				continue
			}
			if created {
				// Mandate (patrol/inferred/read-only) + context-only
				// subscription before claim; failure cancels the
				// patrol task instead of running it unmandated.
				// Acceptance was already gated in ReservePatrol
				// (GateAcceptance: observe records, creates nothing).
				if merr := s.attachMandateAndSubscription(reg, mgr, stored, patrolAdm,
					dispatch.StrengthInferred, dispatch.ScopeReadOnly); merr != nil {
					if s.Store != nil {
						s.Store.Log("warn", "proactive patrol mandate: "+merr.Error())
					}
					continue
				}
			}
			reg.MarkWatchRun(item.ID, stored.ID, now)
			if created || stored.Status == dispatch.StatusQueued {
				_, _ = mgr.ClaimAndStart(stored.ID)
			}
			mgr.Start()
			res.PatrolsDispatched++
		}
	}

	// Morning digest per account with dispatch activity.
	res.DigestsSent = s.sendDueDigests(now)
	return res
}

// sendDueDigests composes the Feed-style digest for each account
// whose digest is due and has something to report. Claim-then-send-
// then-mark (audit L6): an empty digest releases its claim (no cap
// burned, nothing sent — 沒事不吵）, a crash between claim and mark
// lets the claim lease expire and a later pass resend, and the
// digest draws from the unified proactive cap (M6).
func (s *Service) sendDueDigests(now time.Time) int {
	reg := s.dispatchRegistry()
	if reg == nil || s.Store == nil {
		return 0
	}
	loc := s.reportLocation()
	digestHour := s.dispatchSettingInt("dispatch_digest_hour", 8)
	rows, err := s.Store.DB().Query(
		`SELECT DISTINCT account_id FROM agent_tasks
		 UNION SELECT DISTINCT account_id FROM dispatch_watchlist`)
	if err != nil {
		return 0
	}
	var accounts []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil && id != "" {
			accounts = append(accounts, id)
		}
	}
	rows.Close()
	capPerDay := s.dispatchSettingInt("dispatch_proactive_daily_cap", 3)
	if capPerDay < 0 {
		capPerDay = 0
	}
	sent := 0
	for _, accountID := range accounts {
		lastKey := "dispatch_digest_last:" + accountID
		if !dispatch.DigestDue(now, loc, digestHour, s.Store.GetSetting(lastKey)) {
			continue
		}
		date := dispatch.ProactiveDate(now)
		token, ok := reg.ClaimDigest(accountID, date, capPerDay)
		if !ok {
			continue // already sent/claimed today, or unified cap full
		}
		input := s.digestInput(accountID, date, now)
		text := dispatch.BuildDigest(input)
		if text == "" {
			reg.ReleaseDigestClaim(accountID, date, token)
			continue
		}
		acct, err := s.LoadAccount(accountID)
		if err != nil || acct.OperatorUserID == 0 {
			reg.ReleaseDigestClaim(accountID, date, token)
			continue
		}
		sentID := s.sendBubbles(context.Background(), accountID, acct.OperatorUserID, text, 0)
		if sentID == 0 {
			// Send failed: release so a later pass retries instead
			// of the date being silently lost.
			reg.ReleaseDigestClaim(accountID, date, token)
			continue
		}
		reg.MarkDigestSent(accountID, date, token)
		_ = s.Store.SetSetting(lastKey, date)
		if s.Memory != nil {
			_ = s.Memory.Record(accountID, acct.OperatorUserID, "private", 0,
				"assistant", "assistant", text, sentID)
		}
		s.Store.AuditTask(accountID, "dispatch", "direct_notice",
			fmt.Sprintf("morning digest date=%s chat=%d", date, acct.OperatorUserID),
			dispatch.TruncateRunes(text, 500), "", "")
		s.Store.LogChat("info", accountID, acct.OperatorUserID, "proactive morning digest sent")
		sent++
	}
	return sent
}

// digestInput gathers registry truth for one account's digest:
// last-24h completions, in-flight, waiting, paused/failed, recent
// patrol results, pending memory proposals.
func (s *Service) digestInput(accountID, date string, now time.Time) *dispatch.DigestInput {
	input := &dispatch.DigestInput{Date: date}
	reg := s.dispatchRegistry()
	if reg == nil {
		return input
	}
	since := now.Add(-24 * time.Hour)
	collect := func(statuses ...dispatch.Status) []*dispatch.Task {
		tasks, _ := reg.ListTasks(accountID, 0, 50, statuses...)
		return tasks
	}
	for _, t := range collect(dispatch.StatusDone) {
		finished, err := time.Parse(time.RFC3339, t.FinishedAt)
		if err != nil || finished.Before(since) {
			continue
		}
		if dispatch.IsPatrol(t) {
			input.WatchResults = append(input.WatchResults, t)
		} else {
			input.Completed = append(input.Completed, t)
		}
	}
	input.Running = collect(dispatch.StatusRunning, dispatch.StatusQueued)
	input.Waiting = collect(dispatch.StatusWaitingInput, dispatch.StatusWaitingApproval)
	input.PausedOrFailed = collect(dispatch.StatusPaused, dispatch.StatusFailed)
	// Tasks already surfaced by the deferred/merge report flush
	// must not repeat in the digest (audit L6). Waiting tasks stay
	// visible: their question still needs an answer.
	input.AlreadyReportedIDs = map[string]bool{}
	for _, list := range [][]*dispatch.Task{input.Completed, input.WatchResults, input.PausedOrFailed} {
		for _, t := range list {
			if t.DeliveredAt != "" {
				input.AlreadyReportedIDs[t.ID] = true
			}
		}
	}
	if s.Store != nil {
		_ = s.Store.DB().QueryRow(`SELECT COUNT(*) FROM memories
			WHERE account_id=? AND status='pending' AND source LIKE 'subagent:%'`,
			accountID).Scan(&input.PendingProposals)
		input.ConflictProposals = s.pendingConflictProposals(accountID)
	}
	return input
}

// pendingConflictProposals counts pending subagent memory
// proposals that conflict with an approved value (operator decision
// needed; digest surfaces the count, audit L6).
func (s *Service) pendingConflictProposals(accountID string) int {
	if s.Store == nil {
		return 0
	}
	rows, err := s.Store.DB().Query(`SELECT content FROM memories
		WHERE account_id=? AND status='pending' AND source LIKE 'subagent:%'`, accountID)
	if err != nil {
		return 0
	}
	var contents []string
	for rows.Next() {
		var c string
		if rows.Scan(&c) == nil {
			contents = append(contents, c)
		}
	}
	rows.Close()
	if len(contents) == 0 {
		return 0
	}
	approved, _ := s.approvedMemories(accountID)
	n := 0
	for _, c := range contents {
		if proposalConflicts(c, approved) {
			n++
		}
	}
	return n
}

// --- Heartbeat proactive callbacks ---------------------------------------

// staleSteerNotice steers a stale subagent to report progress
// (Phase 3 steer-first; the operator is not notified yet).
func (s *Service) staleSteerNotice(task *dispatch.Task) {
	mgr := s.dispatchManager()
	if mgr == nil {
		return
	}
	_, _ = mgr.SignalTask(task.ID, dispatch.EventSteer,
		"heartbeat-stale-steer:"+task.ID+":"+task.UpdatedAt,
		map[string]any{"text": "heartbeat：你已一段時間沒有進度更新。請在下一步回報目前進度；若卡住，說明卡點或用 task_question 提問。"})
	if s.Store != nil {
		s.Store.LogChat("info", task.AccountID, task.ChatID,
			fmt.Sprintf("dispatcher heartbeat: stale task %s steered for progress", task.ID))
	}
}

// queuedStuckNotice surfaces a queued-too-long task to its chat.
func (s *Service) queuedStuckNotice(task *dispatch.Task) {
	text := fmt.Sprintf("背景任務「%s」（%s）排隊已久還沒開始（建立於 %s）。可能是併發上限或執行器卡住；要我查狀態還是取消？",
		task.Title, task.ID, task.CreatedAt)
	sentID := s.sendBubbles(context.Background(), task.AccountID, task.ChatID, text, task.Brief.OriginMsgID)
	if s.Store != nil {
		s.Store.AuditTask(task.AccountID, "dispatch", "direct_notice",
			fmt.Sprintf("queued-stuck %s chat=%d", task.ID, task.ChatID), text, "", task.ID)
	}
	if s.Memory != nil {
		chatType := task.ChatType
		if chatType == "" {
			chatType = "private"
		}
		_ = s.Memory.Record(task.AccountID, task.ChatID, chatType, 0, "assistant", "assistant", text, sentID)
	}
}

// deadlineNotice steers a running task near/past deadline and
// surfaces non-running ones to the chat.
func (s *Service) deadlineNotice(task *dispatch.Task, overdue bool) {
	if task.Status == dispatch.StatusRunning {
		if mgr := s.dispatchManager(); mgr != nil {
			_, _ = mgr.SignalTask(task.ID, dispatch.EventSteer,
				"heartbeat-deadline:"+task.ID+":"+task.DeadlineAt,
				map[string]any{"text": fmt.Sprintf("heartbeat：任務 deadline（%s）%s。請優先收尾並回報，或說明還需要什麼。",
					task.DeadlineAt, map[bool]string{true: "已逾期", false: "即將到期"}[overdue])})
		}
		if !overdue {
			return // running + merely near: steer only, no operator noise
		}
	}
	verb := "即將到期"
	if overdue {
		verb = "已逾期"
	}
	text := fmt.Sprintf("背景任務「%s」（%s）deadline %s（%s），目前狀態 %s。",
		task.Title, task.ID, verb, task.DeadlineAt, task.Status)
	sentID := s.sendBubbles(context.Background(), task.AccountID, task.ChatID, text, task.Brief.OriginMsgID)
	if s.Store != nil {
		s.Store.AuditTask(task.AccountID, "dispatch", "direct_notice",
			fmt.Sprintf("deadline %s chat=%d overdue=%v", task.ID, task.ChatID, overdue), text, "", task.ID)
	}
	if s.Memory != nil {
		chatType := task.ChatType
		if chatType == "" {
			chatType = "private"
		}
		_ = s.Memory.Record(task.AccountID, task.ChatID, chatType, 0, "assistant", "assistant", text, sentID)
	}
}
