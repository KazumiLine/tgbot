package dispatch

import (
	"strings"
	"time"
)

// Selective reporting policy (design §7, Phase 2). Deterministic rules
// decide almost everything; the only ambiguous class (a routine patrol
// that finished with a possibly-anomalous result) is flagged
// NeedsJudgment so the caller may spend ONE merged utility call per
// batch — never a per-event fixed tax. The policy is a pure function
// of (task, clock, chat activity) so heartbeat can recompute it from
// DB state after a crash: undelivered terminal tasks are re-decided,
// never double-delivered (delivered_at claim).

// ReportAction is the reporting verdict for one task event.
type ReportAction string

const (
	// ReportNow: surface immediately (must-report or explicit notify).
	ReportNow ReportAction = "report_now"
	// ReportMerge: hold for the merge window; coalesce same-chat
	// completions into one digest notice.
	ReportMerge ReportAction = "merge"
	// ReportSilent: never surface (progress, patrol-ok, operator's
	// own cancel, delivery_mode=silent). Still in the registry.
	ReportSilent ReportAction = "silent"
	// ReportDefer: quiet hours / long inactivity — hold for the
	// morning digest or the next user interaction.
	ReportDefer ReportAction = "defer"
)

// ReportContext carries the deterministic inputs beyond the task row.
type ReportContext struct {
	Now time.Time
	// LastUserAt is the last human message time in the task's chat
	// (zero = unknown/none).
	LastUserAt time.Time
	// LocalHour is the operator-local hour 0-23 at Now; -1 = unknown
	// (quiet-hours rule disabled).
	LocalHour int
	// QuietStart/QuietEnd bound quiet hours [start,end) local.
	// Defaults 0..7 when both zero (zero-value context). To disable
	// quiet hours entirely set QuietDisabled (audit M17: the old
	// 0,0 setting could not turn quiet hours off); pipeline should
	// build these via ParseQuietWindow from raw settings.
	QuietStart    int
	QuietEnd      int
	QuietDisabled bool
	// InactiveAfter: a done report defers when the user has been
	// inactive this long OR it is quiet hours (§7, audit M21).
	// Default 6h.
	InactiveAfter time.Duration
	// ActiveChatID is the chat the user is currently active in
	// (0 = unknown). A group result for a different chat defers to
	// that chat's next interaction (§7 相關性）.
	ActiveChatID int64
}

// Report timing constants (§7).
const (
	// FreshReportWindow: finished within this long while the user
	// is recently active reports immediately.
	FreshReportWindow = 10 * time.Minute
	// DefaultInactiveAfter is the long-inactivity defer threshold.
	DefaultInactiveAfter = 6 * time.Hour
	DefaultQuietStart    = 0
	DefaultQuietEnd      = 7
)

// ParseQuietWindow converts raw dispatch_quiet_start/_end settings
// into (start, end, disabled). Empty = defaults 0..7; an explicit
// "0","0" (or any start==end) disables quiet hours; values clamp
// to 0..23. This is how an operator turns quiet hours off.
func ParseQuietWindow(startRaw, endRaw string) (int, int, bool) {
	parse := func(s string, def int) int {
		s = strings.TrimSpace(s)
		if s == "" {
			return def
		}
		n := 0
		for _, c := range s {
			if c < '0' || c > '9' {
				return def
			}
			n = n*10 + int(c-'0')
		}
		if n > 23 {
			n = 23
		}
		return n
	}
	start := parse(startRaw, DefaultQuietStart)
	end := parse(endRaw, DefaultQuietEnd)
	if strings.TrimSpace(startRaw) != "" && strings.TrimSpace(endRaw) != "" && start == end {
		return start, end, true
	}
	return start, end, false
}

// ReportDecision is one policy verdict.
type ReportDecision struct {
	Action ReportAction
	Reason string
	// MustReport marks 必報 classes (failure-needs-human, question,
	// approval, paused-needs-decision, explicit notify). Must-report
	// bypasses merge windows, quiet hours and proactive caps.
	MustReport bool
	// NeedsJudgment marks the ambiguous class a merged utility call
	// may override; Action is the deterministic fallback.
	NeedsJudgment bool
}

// anomalyHints mark a patrol result as possibly anomalous. A read-only
// routine/heartbeat task whose result carries none of these is
// 巡檢無異常 (silent); with a hint it is ambiguous (judgment), and a
// failure is always must-report.
var anomalyHints = []string{
	"異常", "錯誤", "失敗", "警告", "警報", "anomaly", "error", "failed",
	"failure", "warning", "alert", "down", "timeout", "超時", "逾時",
	"需要處理", "需注意", "attention",
}

func resultLooksAnomalous(s string) bool {
	low := strings.ToLower(s)
	for _, h := range anomalyHints {
		if strings.Contains(low, h) {
			return true
		}
	}
	return false
}

// ExplicitNotify reports whether the task was dispatched with an
// explicit 「做完告訴我」 (brief notify flag or delivery_mode=notify).
func ExplicitNotify(t *Task) bool {
	return t.Brief.Notify || t.DeliveryMode == "notify" || t.DeliveryMode == "notify_only"
}

// IsPatrol reports whether the task is a read-only inspection run
// （巡檢）: routine/heartbeat-initiated and read-only.
func IsPatrol(t *Task) bool {
	return t.ReadOnly && (t.Initiator == "routine" || t.Initiator == "heartbeat")
}

func (c ReportContext) quiet() bool {
	if c.QuietDisabled || c.LocalHour < 0 {
		return false
	}
	start, end := c.QuietStart, c.QuietEnd
	if start == 0 && end == 0 {
		end = DefaultQuietEnd // zero-value context default window
	}
	if start == end {
		return false // empty window = disabled
	}
	if start < end {
		return c.LocalHour >= start && c.LocalHour < end
	}
	return c.LocalHour >= start || c.LocalHour < end
}

func (c ReportContext) inactiveLong() bool {
	if c.LastUserAt.IsZero() {
		return false // unknown activity is not proof of inactivity
	}
	after := c.InactiveAfter
	if after <= 0 {
		after = DefaultInactiveAfter
	}
	return c.Now.Sub(c.LastUserAt) > after
}

// freshAndActive: finished within FreshReportWindow and the user
// messaged within the same window (§7 時效：即時）.
func (c ReportContext) freshAndActive(t *Task) bool {
	if c.LastUserAt.IsZero() || c.Now.Sub(c.LastUserAt) > FreshReportWindow {
		return false
	}
	finished, err := time.Parse(time.RFC3339, t.FinishedAt)
	if err != nil {
		return false
	}
	return c.Now.Sub(finished) <= FreshReportWindow
}

// DecideReport applies the §7 table to one task in its current state.
// Progress/queued/running are always silent (registry only; the
// foreground answers when asked).
func DecideReport(t *Task, ctx ReportContext) ReportDecision {
	switch t.Status {
	case StatusWaitingInput:
		return ReportDecision{Action: ReportNow, Reason: "question-needs-answer", MustReport: true}
	case StatusWaitingApproval:
		return ReportDecision{Action: ReportNow, Reason: "approval-needs-operator", MustReport: true}
	case StatusFailed:
		// Terminal failure needs a human decision (resume/abandon).
		// Transient failures that auto-retry never reach terminal.
		return ReportDecision{Action: ReportNow, Reason: "failure-needs-human", MustReport: true}
	case StatusPaused:
		return ReportDecision{Action: ReportNow, Reason: "paused-needs-decision", MustReport: true}
	case StatusCancelled:
		if ExplicitNotify(t) {
			return ReportDecision{Action: ReportNow, Reason: "explicit-notify-cancelled", MustReport: true}
		}
		return ReportDecision{Action: ReportSilent, Reason: "cancelled-by-requester"}
	case StatusDone:
		// fall through
	default: // queued/running: progress is silent by default
		return ReportDecision{Action: ReportSilent, Reason: "progress-silent"}
	}
	// Done.
	if t.DeliveryMode == "silent" && !ExplicitNotify(t) {
		return ReportDecision{Action: ReportSilent, Reason: "delivery-mode-silent"}
	}
	if ExplicitNotify(t) {
		return ReportDecision{Action: ReportNow, Reason: "explicit-notify", MustReport: true}
	}
	if IsPatrol(t) {
		if resultLooksAnomalous(t.ResultSummary) {
			// Ambiguous: patrol found something. Deterministic
			// fallback is merge-report; a merged utility call may
			// downgrade to silent for the whole batch.
			return ReportDecision{Action: ReportMerge, Reason: "patrol-anomaly-hint", NeedsJudgment: true}
		}
		return ReportDecision{Action: ReportSilent, Reason: "patrol-ok"}
	}
	// Relevance (§7): a group result surfaces in its own chat; when
	// the user is active in a different chat it defers to that
	// chat's next interaction / digest. Private (operator) tasks
	// always surface.
	if ctx.ActiveChatID != 0 && t.ChatID != ctx.ActiveChatID && t.ChatType != "private" {
		return ReportDecision{Action: ReportDefer, Reason: "other-chat-inactive"}
	}
	// Timeliness (§7): fresh completion + recently active user
	// reports immediately, even inside quiet hours.
	if ctx.freshAndActive(t) {
		return ReportDecision{Action: ReportNow, Reason: "fresh-active"}
	}
	// Defer is OR (§7, audit M21): quiet hours OR long inactivity
	// holds the report for the digest / next interaction. (Phase 2
	// shipped AND; that narrowed the design and is reverted here.)
	if ctx.quiet() || ctx.inactiveLong() {
		reason := "inactive-long"
		if ctx.quiet() {
			reason = "quiet-hours"
		}
		return ReportDecision{Action: ReportDefer, Reason: reason}
	}
	return ReportDecision{Action: ReportMerge, Reason: "done-merge-window"}
}

// MergeWindow is the default same-chat completion coalescing window (§7).
const MergeWindow = 60 * time.Second

// ProgressThrottle is the minimum interval between progress events for
// one task (§5.2: ≥60s or stage completion).
const ProgressThrottle = 60 * time.Second
