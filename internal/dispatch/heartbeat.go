package dispatch

import (
	"fmt"
	"time"
)

// Heartbeat (design §8, Phase 2): a periodic pure-DB scan. No
// candidates means zero model calls and zero sends — the scan itself
// never calls a model; only a policy-approved report wakes the
// foreground, exactly like a completion delivery. Candidates:
// wake_at due (retry backoff / scheduled), waiting past deadline
// (park paused, must-report), stale running (valid lease but no
// progress), expired leases (reclaim), and terminal tasks whose
// result was never delivered (merge-window crash backstop).

// HeartbeatConfig bounds one scan.
type HeartbeatConfig struct {
	// StaleAfter: running with a valid lease but no registry update
	// for this long is stale. Default 15m (§8).
	StaleAfter time.Duration
	// UndeliveredGrace: a merge/defer decision older than this is
	// delivered anyway (batcher lost it / digest overdue). Default
	// MergeWindow+2m.
	UndeliveredGrace time.Duration
	// ProactiveDailyCap caps ALL non-must-report proactive actions
	// per account per Asia/Taipei day (unified bucket, audit M6).
	// Default 3 (§8); negative clamps to 0, never unlimited.
	ProactiveDailyCap int
	// StaleSteerFirst (Phase 3): steer the stale subagent to report
	// progress before notifying the operator; the notice fires
	// only if it is still stale another StaleAfter window later.
	// Default off = Phase 2 notify-immediately behavior.
	StaleSteerFirst bool
	// QueuedStuckAfter: queued (claimable) longer than this is
	// stuck. Default 30m; negative disables the scan.
	QueuedStuckAfter time.Duration
	// DeadlineWarnBefore: non-terminal tasks whose deadline_at is
	// within this window (or past) get a proactive steer/notice.
	// Default 30m; negative disables the scan.
	DeadlineWarnBefore time.Duration
}

func (c HeartbeatConfig) queuedStuckAfter() time.Duration {
	if c.QueuedStuckAfter != 0 {
		return c.QueuedStuckAfter
	}
	return DefaultQueuedStuckAfter
}

func (c HeartbeatConfig) deadlineWarnBefore() time.Duration {
	if c.DeadlineWarnBefore != 0 {
		return c.DeadlineWarnBefore
	}
	return DefaultDeadlineWarn
}

func (c HeartbeatConfig) staleAfter() time.Duration {
	if c.StaleAfter > 0 {
		return c.StaleAfter
	}
	return DefaultStaleAfter
}

func (c HeartbeatConfig) undeliveredGrace() time.Duration {
	if c.UndeliveredGrace > 0 {
		return c.UndeliveredGrace
	}
	return MergeWindow + 2*time.Minute
}

func (c HeartbeatConfig) proactiveCap() int {
	if c.ProactiveDailyCap == 0 {
		return DefaultProactiveCap
	}
	// Negative clamps to 0 (no proactive notices), never unlimited
	// (audit M17).
	return ClampProactiveCap(c.ProactiveDailyCap)
}

// HeartbeatScan is the raw candidate set from one DB scan.
type HeartbeatScan struct {
	WakeDue        []*Task // queued, wake_at arrived
	ExpiredLease   []*Task // running, lease expired (reclaimable)
	WaitingOverdue []*Task // waiting_* past wake_at deadline
	Stale          []*Task // running, lease valid, no progress
	Undelivered    []*Task // terminal/paused, delivered_at empty
	QueuedStuck    []*Task // queued claimable too long (Phase 3)
	DeadlineSoon   []*Task // non-terminal, deadline near/past (Phase 3)
	PendingOutbox  int
}

// Empty reports whether the scan found nothing to do (zero-cost tick).
func (s *HeartbeatScan) Empty() bool {
	return len(s.WakeDue)+len(s.ExpiredLease)+len(s.WaitingOverdue)+
		len(s.Stale)+len(s.Undelivered)+len(s.QueuedStuck)+
		len(s.DeadlineSoon) == 0 && s.PendingOutbox == 0
}

func (r *Registry) scanTasks(where string, args ...any) ([]*Task, error) {
	rows, err := r.db.Query(`SELECT `+taskCols+` FROM agent_tasks WHERE `+where+
		` ORDER BY created_at ASC LIMIT 200`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// HeartbeatScanAt runs the candidate queries as of now. Pure reads.
func (r *Registry) HeartbeatScanAt(now time.Time, cfg HeartbeatConfig) (*HeartbeatScan, error) {
	nowS := now.UTC().Format(time.RFC3339)
	staleS := now.Add(-cfg.staleAfter()).UTC().Format(time.RFC3339)
	scan := &HeartbeatScan{}
	var err error
	if scan.WakeDue, err = r.scanTasks(
		`status='queued' AND wake_at<>'' AND wake_at<=?`, nowS); err != nil {
		return nil, err
	}
	if scan.ExpiredLease, err = r.scanTasks(
		`status='running' AND lease_until<>'' AND lease_until<=?`, nowS); err != nil {
		return nil, err
	}
	// Waiting past deadline, including legacy rows with no wake_at
	// (park after the default waiting deadline; audit L2).
	waitCutoff := now.Add(-DefaultWaitingDeadline).UTC().Format(time.RFC3339)
	if scan.WaitingOverdue, err = r.scanTasks(
		`status IN ('waiting_input','waiting_approval')
		 AND ((wake_at<>'' AND wake_at<=?) OR (wake_at='' AND updated_at<=?))`,
		nowS, waitCutoff); err != nil {
		return nil, err
	}
	// Stale = valid lease but no real progress: basis is
	// progress_at, falling back to started_at/created_at for rows
	// predating progress_at. Lease renewals never move progress_at,
	// so a wedged-but-renewing executor still goes stale (M1).
	if scan.Stale, err = r.scanTasks(
		`status='running' AND lease_until>?
		 AND COALESCE(NULLIF(progress_at,''), NULLIF(started_at,''), created_at)<=?`,
		nowS, staleS); err != nil {
		return nil, err
	}
	if scan.Undelivered, err = r.scanTasks(
		`status IN ('done','failed','cancelled','paused') AND delivered_at='' AND finished_at<>''`); err != nil {
		return nil, err
	}
	// Paused tasks have no finished_at until terminal; include parked
	// ones via updated_at so a budget pause is never lost.
	paused, err := r.scanTasks(`status='paused' AND delivered_at='' AND finished_at=''`)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, t := range scan.Undelivered {
		seen[t.ID] = true
	}
	for _, t := range paused {
		if !seen[t.ID] {
			scan.Undelivered = append(scan.Undelivered, t)
		}
	}
	if after := cfg.queuedStuckAfter(); after > 0 {
		stuckS := now.Add(-after).UTC().Format(time.RFC3339)
		if scan.QueuedStuck, err = r.scanTasks(
			`status='queued' AND (wake_at='' OR wake_at<=?) AND created_at<=?`,
			nowS, stuckS); err != nil {
			return nil, err
		}
	}
	if warn := cfg.deadlineWarnBefore(); warn > 0 {
		soonS := now.Add(warn).UTC().Format(time.RFC3339)
		if scan.DeadlineSoon, err = r.scanTasks(
			`status IN ('queued','running','waiting_input','waiting_approval','paused')
			 AND deadline_at<>'' AND deadline_at<=?`, soonS); err != nil {
			return nil, err
		}
	}
	_ = r.db.QueryRow(`SELECT COUNT(*) FROM outbox WHERE status='pending'`).Scan(&scan.PendingOutbox)
	return scan, nil
}

// ProactiveNoticesToday counts heartbeat proactive notices already
// recorded for the account on the given local date (YYYY-MM-DD).
func (r *Registry) ProactiveNoticesToday(accountID, date string) int {
	var n int
	_ = r.db.QueryRow(`SELECT COUNT(*) FROM inbox WHERE dedupe_key LIKE ?`,
		"heartbeat-notice:"+accountID+":"+date+":%").Scan(&n)
	return n
}

// RecordProactiveNotice claims one proactive-notice slot for a task
// (dedupe: same task+date+reason records once). Returns false when
// already recorded.
func (r *Registry) RecordProactiveNotice(t *Task, date, reason string) bool {
	inserted, _ := r.AddInbox(InboxEvent{
		AccountID: t.AccountID, ChatID: t.ChatID, TaskID: t.ID,
		Kind:        EventProgress,
		DedupeKey:   fmt.Sprintf("heartbeat-notice:%s:%s:%s:%s", t.AccountID, date, t.ID, reason),
		PayloadJSON: mustEnvelope(EventProgress, t.ID, map[string]any{"heartbeat": reason}),
	})
	return inserted
}

// HeartbeatResult reports what one heartbeat tick did. ModelCalls is
// always 0 by construction — recorded so tests/dashboards can assert
// the zero-cost-when-idle contract.
type HeartbeatResult struct {
	Scan                *HeartbeatScan
	ParkedOverdue       []*Task
	Delivered           []*Task
	Silenced            []*Task
	StaleNotified       []*Task
	StaleSteered        []*Task // Phase 3 steer-first: asked subagent, operator not yet notified
	StaleSuppressed     int     // stale but cap/dedupe held the notice
	QueuedStuckNotified []*Task
	DeadlineActed       []*Task
	ModelCalls          int
}

// HeartbeatOnce executes one scan: park overdue waiting tasks
// (must-report), reclaim/nudge claimable work, surface stale tasks
// under the proactive cap, and deliver undelivered results per the
// reporting policy (silent claims delivery without sending; merge/
// defer are left to the batcher/digest until the grace expires).
// reportCtx supplies per-task clock/activity inputs; nil uses now
// with quiet hours disabled.
func (m *Manager) HeartbeatOnce(now time.Time, cfg HeartbeatConfig,
	reportCtx func(*Task) ReportContext) (*HeartbeatResult, error) {
	scan, err := m.Registry.HeartbeatScanAt(now, cfg)
	if err != nil {
		return nil, err
	}
	res := &HeartbeatResult{Scan: scan}
	if scan.Empty() {
		return res, nil
	}
	ctxFor := func(t *Task) ReportContext {
		if reportCtx != nil {
			return reportCtx(t)
		}
		return ReportContext{Now: now, LocalHour: -1}
	}
	// Overdue waiting: park + must-report (never wait forever).
	for _, t := range scan.WaitingOverdue {
		parked, terr := m.Registry.Transition(t.ID, StatusPaused, TransitionOpts{
			ErrorClass: "transient", ErrorText: "waiting deadline exceeded (heartbeat)",
			Detail: "heartbeat:waiting-overdue",
		})
		if terr != nil {
			continue
		}
		_, _ = m.Registry.Emit(parked, EventFailure,
			"heartbeat-overdue:"+t.ID+":"+t.WakeAt,
			map[string]any{"error_class": "transient", "error": "waiting deadline exceeded", "suggestion": "resume"})
		res.ParkedOverdue = append(res.ParkedOverdue, parked)
		m.deliver(parked)
	}
	// Claimable work: nudge the claim loop (expired leases resume
	// from checkpoints; wake_at retries start).
	if len(scan.WakeDue)+len(scan.ExpiredLease) > 0 {
		m.Wake()
	}
	// Stale running: one proactive notice per task per day, capped.
	// Phase 3 steer-first: ask the subagent before bothering the
	// operator; notify only if still stale another window later.
	// Unified proactive bucket, Asia/Taipei date (audit M6): stale,
	// queued, deadline, patrol and digest share one daily cap.
	date := ProactiveDate(now)
	capN := cfg.proactiveCap()
	for _, t := range scan.Stale {
		if cfg.StaleSteerFirst {
			progressBasis := t.ProgressAt
			if progressBasis == "" {
				progressBasis = t.StartedAt
			}
			steerKey := fmt.Sprintf("heartbeat-steer:%s:%s:%s:%s",
				t.AccountID, date, t.ID, progressBasis)
			lastSteer := m.Registry.LastProactiveActionAt(steerKey)
			switch DecideStaleAction(now, lastSteer, cfg.staleAfter()) {
			case StaleSteer:
				if m.Registry.RecordProactiveAction(t.AccountID, t.ChatID, t.ID, steerKey, "stale-steer") {
					if m.OnStaleSteer != nil {
						m.OnStaleSteer(t)
					}
					res.StaleSteered = append(res.StaleSteered, t)
				} else {
					res.StaleSuppressed++
				}
				continue
			case StaleNone:
				res.StaleSuppressed++
				continue
			case StaleNotify:
				// fall through to the capped operator notice
			}
		}
		if recorded, _ := m.Registry.TryRecordProactive(t.AccountID, t.ChatID, t.ID,
			fmt.Sprintf("heartbeat-notice:%s:%s:%s:stale", t.AccountID, date, t.ID),
			"stale", capN, date); !recorded {
			res.StaleSuppressed++
			continue
		}
		if m.OnStale != nil {
			m.OnStale(t)
		}
		res.StaleNotified = append(res.StaleNotified, t)
	}
	// Queued stuck (Phase 3): claimable but unclaimed too long —
	// concurrency saturation or a wedged claim loop. One capped
	// notice per task per day; also nudge the claim loop.
	if len(scan.QueuedStuck) > 0 {
		m.Wake()
	}
	for _, t := range scan.QueuedStuck {
		if recorded, _ := m.Registry.TryRecordProactive(t.AccountID, t.ChatID, t.ID,
			fmt.Sprintf("heartbeat-notice:%s:%s:%s:queued-stuck", t.AccountID, date, t.ID),
			"queued-stuck", capN, date); !recorded {
			continue
		}
		if m.OnQueuedStuck != nil {
			m.OnQueuedStuck(t)
		}
		res.QueuedStuckNotified = append(res.QueuedStuckNotified, t)
	}
	// Deadline near/past (Phase 3): steer running tasks, surface
	// the rest; one action per task per deadline value.
	for _, t := range scan.DeadlineSoon {
		key := fmt.Sprintf("heartbeat-deadline:%s:%s:%s:%s",
			t.AccountID, date, t.ID, t.DeadlineAt)
		// Deadline actions draw from the same unified cap (M6:
		// previously unlimited).
		if recorded, _ := m.Registry.TryRecordProactive(t.AccountID, t.ChatID, t.ID,
			key, "deadline", capN, date); !recorded {
			continue
		}
		overdue := false
		if dl, perr := time.Parse(time.RFC3339, t.DeadlineAt); perr == nil {
			overdue = now.After(dl)
		}
		if m.OnDeadlineSoon != nil {
			m.OnDeadlineSoon(t, overdue)
		}
		res.DeadlineActed = append(res.DeadlineActed, t)
	}
	// Undelivered results: policy decides; dedupe via delivered_at.
	parkedIDs := map[string]bool{}
	for _, t := range res.ParkedOverdue {
		parkedIDs[t.ID] = true
	}
	for _, t := range scan.Undelivered {
		if parkedIDs[t.ID] {
			continue // just delivered above
		}
		dec := DecideReport(t, ctxFor(t))
		switch dec.Action {
		case ReportSilent:
			if m.Registry.MarkDelivered(t.ID) {
				res.Silenced = append(res.Silenced, t)
				m.markOutboxSent(t.ID)
			}
		case ReportNow:
			m.deliver(t)
			res.Delivered = append(res.Delivered, t)
		default: // merge/defer: batcher/digest owns it until grace
			finished, perr := time.Parse(time.RFC3339, t.FinishedAt)
			if t.Status == StatusPaused || perr != nil ||
				now.Sub(finished) >= cfg.undeliveredGrace() {
				// Paused is must-report in DecideReport, so reaching
				// here with paused means policy changed; deliver.
				// Merge/defer past grace: the batcher/digest lost
				// it (crash) — deliver rather than lose the result.
				if dec.Action == ReportDefer && ctxFor(t).quiet() {
					continue // still quiet: digest will take it
				}
				m.deliver(t)
				res.Delivered = append(res.Delivered, t)
			}
		}
	}
	return res, nil
}

func (m *Manager) markOutboxSent(taskID string) {
	if pending, err := m.Registry.PendingOutbox(200); err == nil {
		for _, ob := range pending {
			if ob.TaskID == taskID {
				m.Registry.MarkOutboxSent(ob.ID)
			}
		}
	}
}
