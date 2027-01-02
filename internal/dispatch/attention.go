package dispatch

import (
	"sort"
	"time"
)

// Attention / stage derivation for the admin 調度總覽.
//
// Stage answers "who is this task waiting on" and is a pure,
// deterministic function of the task row — never of model output:
//
//	waiting_approval            -> waiting_approval （等你核准）
//	waiting_input               -> waiting_input    （等你回覆）
//	paused, budget-exhausted    -> waiting_budget   （等預算）
//	paused, any other cause     -> waiting_input    （等你回覆：需決定續作/取消）
//	running                     -> running          （執行中）
//	queued                      -> queued           （排隊）
//	done / failed / cancelled   -> finished         （已結束）
//
// Attention answers "does a human need to act, and how urgently".
// Ranks (lower = sooner):
//
//	0 waiting_approval
//	1 waiting_input
//	2 failed, result not yet delivered (failure-needs-human, §7;
//	  delivered_at is the surfaced/acked proxy, same as the digest's
//	  AlreadyReported rule — a delivered failure leaves the list)
//	3 paused on budget (needs a budget raise / resume decision)
//	4 stale or overdue (running lease expired, running without
//	  progress past DefaultStaleAfter, queued claimable past
//	  DefaultQueuedStuckAfter, non-terminal deadline within
//	  DefaultDeadlineWarn) — thresholds are heartbeat's (§8), so the
//	  page and the heartbeat never disagree about "stale"
//	5 other needs-human (paused for a non-budget cause, done but
//	  undelivered past the heartbeat delivery grace)
//
// Waiting tasks past their wake_at deadline keep rank 0/1 (they are
// already the most urgent) and carry Overdue=true. Healthy
// running/queued, delivered terminal and cancelled tasks have no
// attention entry.

// Stage is the waiting-on bucket of a task.
type Stage string

const (
	StageWaitingApproval Stage = "waiting_approval"
	StageWaitingInput    Stage = "waiting_input"
	StageWaitingBudget   Stage = "waiting_budget"
	StageRunning         Stage = "running"
	StageQueued          Stage = "queued"
	StageFinished        Stage = "finished"
	StageUnknown         Stage = "unknown"
)

// Stages lists the six known stages in display order.
var Stages = []Stage{
	StageWaitingApproval, StageWaitingInput, StageWaitingBudget,
	StageRunning, StageQueued, StageFinished,
}

// Attention is one needs-human verdict. Reason is operator-facing
// zh-TW; ReasonCode is the stable machine key. Since is when the
// task entered this state (RFC3339; for a not-yet-due deadline it is
// the deadline itself, i.e. in the future).
type Attention struct {
	Rank       int    `json:"rank"`
	ReasonCode string `json:"reason_code"`
	Reason     string `json:"reason"`
	Since      string `json:"since,omitempty"`
	Overdue    bool   `json:"overdue,omitempty"`
}

// BudgetPaused reports whether a paused task is parked on budget:
// explicit error_class, or token/iter budget already exhausted
// (the pre-iter gate would pause it again on resume).
func BudgetPaused(t *Task) bool {
	if t == nil || t.Status != StatusPaused {
		return false
	}
	if t.ErrorClass == "budget" {
		return true
	}
	if t.TokenBudget > 0 && t.TokenUsed >= t.TokenBudget {
		return true
	}
	return t.IterBudget > 0 && t.IterUsed >= t.IterBudget
}

// StageOf derives the waiting-on stage from the task row alone.
func StageOf(t *Task) Stage {
	if t == nil {
		return StageUnknown
	}
	switch t.Status {
	case StatusWaitingApproval:
		return StageWaitingApproval
	case StatusWaitingInput:
		return StageWaitingInput
	case StatusPaused:
		if BudgetPaused(t) {
			return StageWaitingBudget
		}
		// Parked for waiting-deadline / recovery / operator pause:
		// only a human resume-or-cancel decision moves it.
		return StageWaitingInput
	case StatusRunning:
		return StageRunning
	case StatusQueued:
		return StageQueued
	case StatusDone, StatusFailed, StatusCancelled:
		return StageFinished
	}
	return StageUnknown
}

func parseTS(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, s)
	return t, err == nil
}

// firstTS returns the first non-empty timestamp of the candidates.
func firstTS(candidates ...string) string {
	for _, c := range candidates {
		if c != "" {
			return c
		}
	}
	return ""
}

// waitingOverdue mirrors heartbeat's WaitingOverdue scan, including
// legacy rows with no wake_at.
func waitingOverdue(t *Task, now time.Time) bool {
	if wake, ok := parseTS(t.WakeAt); ok {
		return !wake.After(now)
	}
	if t.WakeAt == "" {
		if upd, ok := parseTS(t.UpdatedAt); ok {
			return !upd.After(now.Add(-DefaultWaitingDeadline))
		}
	}
	return false
}

// progressBasis mirrors heartbeat's stale basis (audit M1): real
// progress, else start, else creation. Lease renewals never count.
func progressBasis(t *Task) string {
	return firstTS(t.ProgressAt, t.StartedAt, t.CreatedAt)
}

// AssessAttention returns the stage and, when a human must act, the
// attention verdict as of now. Pure function of (task, now).
func AssessAttention(t *Task, now time.Time) (Stage, *Attention) {
	stage := StageOf(t)
	if t == nil {
		return stage, nil
	}
	switch t.Status {
	case StatusWaitingApproval:
		overdue := waitingOverdue(t, now)
		reason := "等你核准後才能繼續"
		if overdue {
			reason = "等你核准，且已超過等待期限"
		}
		return stage, &Attention{Rank: 0, ReasonCode: "waiting_approval",
			Reason: reason, Since: firstTS(t.UpdatedAt, t.CreatedAt), Overdue: overdue}
	case StatusWaitingInput:
		overdue := waitingOverdue(t, now)
		reason := "等你回覆後才能繼續"
		if overdue {
			reason = "等你回覆，且已超過等待期限"
		}
		return stage, &Attention{Rank: 1, ReasonCode: "waiting_input",
			Reason: reason, Since: firstTS(t.UpdatedAt, t.CreatedAt), Overdue: overdue}
	case StatusFailed:
		if t.DeliveredAt != "" {
			return stage, nil // already surfaced; digest rule (L6)
		}
		return stage, &Attention{Rank: 2, ReasonCode: "failure_needs_human",
			Reason: "失敗且結果尚未送達，需決定續作或放棄",
			Since:  firstTS(t.FinishedAt, t.UpdatedAt, t.CreatedAt)}
	case StatusPaused:
		if BudgetPaused(t) {
			return stage, &Attention{Rank: 3, ReasonCode: "paused_budget",
				Reason: "預算耗盡已暫停，需加預算續作或取消",
				Since:  firstTS(t.UpdatedAt, t.CreatedAt)}
		}
		return stage, &Attention{Rank: 5, ReasonCode: "paused_needs_decision",
			Reason: "已暫停，需決定續作或取消",
			Since:  firstTS(t.UpdatedAt, t.CreatedAt)}
	case StatusRunning:
		if lease, ok := parseTS(t.LeaseUntil); ok && !lease.After(now) {
			return stage, &Attention{Rank: 4, ReasonCode: "lease_expired",
				Reason: "執行 lease 已過期，等待回收重跑",
				Since:  t.LeaseUntil, Overdue: true}
		}
		if basis, ok := parseTS(progressBasis(t)); ok &&
			!basis.After(now.Add(-DefaultStaleAfter)) {
			return stage, &Attention{Rank: 4, ReasonCode: "stale_running",
				Reason: "執行中但長時間沒有進度（stale）",
				Since:  progressBasis(t), Overdue: true}
		}
		if att := deadlineAttention(t, now); att != nil {
			return stage, att
		}
	case StatusQueued:
		deadline, hasDeadline := parseTS(t.DeadlineAt)
		if hasDeadline && !deadline.After(now) {
			return stage, &Attention{Rank: 4, ReasonCode: "deadline_overdue",
				Reason: "已超過任務期限仍在排隊",
				Since:  t.DeadlineAt, Overdue: true}
		}
		claimable := true
		if wake, ok := parseTS(t.WakeAt); ok && wake.After(now) {
			claimable = false // retry backoff / scheduled: not stuck
		}
		if created, ok := parseTS(t.CreatedAt); claimable && ok &&
			!created.After(now.Add(-DefaultQueuedStuckAfter)) {
			return stage, &Attention{Rank: 4, ReasonCode: "queued_stuck",
				Reason: "排隊已久仍未被領取執行",
				Since:  t.CreatedAt, Overdue: true}
		}
		if att := deadlineAttention(t, now); att != nil {
			return stage, att
		}
	case StatusDone:
		// Undelivered past the heartbeat grace (merge window + 2m):
		// the batcher/digest lost it. Cancelled is silent by policy
		// (§7) and never appears here.
		if t.DeliveredAt == "" {
			if finished, ok := parseTS(t.FinishedAt); ok &&
				!finished.After(now.Add(-(MergeWindow + 2*time.Minute))) {
				return stage, &Attention{Rank: 5, ReasonCode: "undelivered_result",
					Reason: "已完成但結果尚未送達",
					Since:  t.FinishedAt, Overdue: true}
			}
		}
	}
	return stage, nil
}

// deadlineAttention flags a non-terminal task whose deadline is
// within heartbeat's warn window (or already past).
func deadlineAttention(t *Task, now time.Time) *Attention {
	deadline, ok := parseTS(t.DeadlineAt)
	if !ok || deadline.After(now.Add(DefaultDeadlineWarn)) {
		return nil
	}
	if !deadline.After(now) {
		return &Attention{Rank: 4, ReasonCode: "deadline_overdue",
			Reason: "已超過任務期限", Since: t.DeadlineAt, Overdue: true}
	}
	return &Attention{Rank: 4, ReasonCode: "deadline_soon",
		Reason: "任務期限將至", Since: t.DeadlineAt}
}

// AttentionItem pairs a task with its verdict for sorting.
type AttentionItem struct {
	Task      *Task
	Stage     Stage
	Attention *Attention
}

// SortAttention orders by rank, then longest-waiting first (Since
// ascending; a future deadline sorts by that deadline), then
// creation, then id — fully deterministic for equal inputs.
func SortAttention(items []AttentionItem) {
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.Attention.Rank != b.Attention.Rank {
			return a.Attention.Rank < b.Attention.Rank
		}
		if a.Attention.Since != b.Attention.Since {
			// Empty Since (no timestamp on the row) sorts last.
			if a.Attention.Since == "" {
				return false
			}
			if b.Attention.Since == "" {
				return true
			}
			return a.Attention.Since < b.Attention.Since
		}
		if a.Task.CreatedAt != b.Task.CreatedAt {
			return a.Task.CreatedAt < b.Task.CreatedAt
		}
		return a.Task.ID < b.Task.ID
	})
}
