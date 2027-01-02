package dispatch

import (
	"fmt"
	"regexp"
	"strings"
)

// Dispatch guard limits (§6.1/§9): depth ≤2, per-task token budget cap,
// brief completeness, tool-permission checks. Global concurrency (2) is
// enforced at claim time by queueing, never by rejecting a dispatch.
const (
	MaxDepth          = 2
	GlobalConcurrency = 2
	// MaxConcurrencyCap is the hard ceiling for any configured
	// concurrency override (audit M14): settings may raise the
	// default 2 for research tasks but never past this.
	MaxConcurrencyCap  = 8
	DefaultTokenBudget = 60000
	MaxTokenBudget     = 200000
	MaxTimeoutMinutes  = 60
	// Iter budget (audit M13): default matches the agent loop's
	// 20-iter ceiling; configured values clamp to MaxIterBudget.
	DefaultIterBudget = 20
	MaxIterBudget     = 100
	// Daily budget governance (§6.2): when no daily budget is
	// configured, assume the free-relay scale (~500k/day) so the
	// 20% foreground reserve still means something instead of
	// 0=unlimited disabling it (audit M13).
	DefaultDailyTokenBudget = 500000
	ForegroundReservePct    = 20
	SplitMinToolCalls       = 10 // split only when estimate exceeds this
)

// ClampConcurrency hard-clamps a configured concurrency cap:
// non-positive means the default, anything above the hard ceiling
// clamps down (never unlimited).
func ClampConcurrency(n int) int {
	if n <= 0 {
		return GlobalConcurrency
	}
	if n > MaxConcurrencyCap {
		return MaxConcurrencyCap
	}
	return n
}

// ClampProactiveCap hard-clamps a proactive daily cap: negative
// values clamp to 0 (no proactive notices), never to unlimited
// patrol (audit M17).
func ClampProactiveCap(n int) int {
	if n < 0 {
		return 0
	}
	return n
}

// ForegroundReserveTokens is the slice of the daily budget reserved
// for foreground direct work; background dispatch may not reserve
// into it. dailyBudget<=0 (unconfigured) uses the safe default.
func ForegroundReserveTokens(dailyBudget int64) int64 {
	if dailyBudget <= 0 {
		dailyBudget = DefaultDailyTokenBudget
	}
	return dailyBudget * ForegroundReservePct / 100
}

// DailyBackgroundRemaining is what background tasks may still spend
// today: daily budget minus foreground reserve minus already-used.
// dailyBudget<=0 uses DefaultDailyTokenBudget (never unlimited).
func DailyBackgroundRemaining(dailyBudget, usedToday int64) int64 {
	if dailyBudget <= 0 {
		dailyBudget = DefaultDailyTokenBudget
	}
	rem := dailyBudget - ForegroundReserveTokens(dailyBudget) - usedToday
	if rem < 0 {
		return 0
	}
	return rem
}

// SplitInput feeds the split-into-multiple-subagents decision (§6.1).
type SplitInput struct {
	SubtaskCount       int
	Independent        bool // subtasks do not depend on each other
	Parallelizable     bool // they can actually run concurrently
	EstimatedToolCalls int  // per-subtask estimate
}

// ShouldSplitSubagents is the programmatic split criterion (audit
// M14): split only when the work is truly independent, parallelizable
// and each piece is estimated at >10 tool calls. Default: single
// dispatch (free-quota discipline).
func ShouldSplitSubagents(in SplitInput) (bool, string) {
	switch {
	case in.SubtaskCount < 2:
		return false, "single subtask: dispatch once"
	case !in.Independent:
		return false, "subtasks are dependent: dispatch once, sequence inside"
	case !in.Parallelizable:
		return false, "subtasks cannot run in parallel: dispatch once"
	case in.EstimatedToolCalls <= SplitMinToolCalls:
		return false, "estimated tool calls <=10 per subtask: dispatch once"
	}
	return true, "independent, parallelizable, >10 estimated tool calls each: split allowed"
}

// GuardInput is everything the deterministic dispatch guard needs. Tool
// catalog facts are passed in so dispatch stays decoupled from tools.
type GuardInput struct {
	Brief            Brief
	ParentDepth      int // depth of the dispatching run (0 = foreground)
	ParentFullAccess bool
	ParentReadOnly   bool
	// KnownTools / ReadOnlyTools / FullAccessTools describe the catalog:
	// full-access tools need a full-access parent; read-only tasks may
	// only allowlist read-only tools. Nil maps skip that check.
	KnownTools      map[string]bool
	ReadOnlyTools   map[string]bool
	FullAccessTools map[string]bool
	// DailyRemaining is the account's remaining daily token budget
	// for background work. 0 no longer means unlimited: when unset
	// the guard derives it from DailyBudget (or the safe default)
	// minus the foreground reserve minus DailyUsedToday.
	DailyRemaining int64
	// DailyBudget is the configured account daily budget (0 =
	// unconfigured, safe default applies). DailyUsedToday is the
	// ledger sum for today (Registry.AccountDailyTokenUsed).
	DailyBudget    int64
	DailyUsedToday int64
	// Split, when set, asks for the split recommendation.
	Split *SplitInput
	// Admission, when set, applies the authorization table
	// (authz.go): ignore strength refuses the dispatch, inferred
	// strength refuses full_access briefs and cursor kind. Nil
	// keeps pre-authz behavior for callers that cannot yet supply
	// admission facts (accepted-list/addressing live in pipeline).
	Admission *AdmissionInput
	// TaskKind is the dispatch kind (subagent/cursor/...); only
	// consulted together with Admission (cursor needs explicit).
	TaskKind Kind
}

// GuardResult is the guard verdict with the normalized brief.
type GuardResult struct {
	Brief Brief
	Depth int
	// DailyRemainingEffective / ForegroundReserve expose the
	// budget math the guard applied (auditability).
	DailyRemainingEffective int64
	ForegroundReserve       int64
	// SplitRecommended is advisory (ShouldSplitSubagents verdict).
	SplitRecommended bool
	SplitReason      string
}

// GuardDispatch validates and normalizes one dispatch. It returns a
// descriptive error the foreground model can act on (補簡報/降權限).
func GuardDispatch(in GuardInput) (*GuardResult, error) {
	b := in.Brief
	b.Goal = strings.TrimSpace(b.Goal)
	b.Title = strings.TrimSpace(b.Title)
	if b.Goal == "" {
		return nil, fmt.Errorf("dispatch refused: brief.goal is required (self-contained task description)")
	}
	// Brief completeness is AND (audit M14, §6.1): goal, done
	// criteria AND output format are all required; missing any one
	// sends the brief back to the foreground to complete.
	if strings.TrimSpace(b.DoneCriteria) == "" {
		return nil, fmt.Errorf("dispatch refused: brief.done_criteria is required (what finished looks like)")
	}
	if strings.TrimSpace(b.OutputFormat) == "" {
		return nil, fmt.Errorf("dispatch refused: brief.output_format is required (handoff shape)")
	}
	if in.Admission != nil {
		adm := EvaluateAdmission(*in.Admission)
		if adm.Strength == StrengthIgnore {
			return nil, fmt.Errorf("dispatch refused: admission ignore (%s)", adm.Reason)
		}
		if b.FullAccess {
			if ok, reason := AuthorizeScope(adm.Strength, ScopeFullAccess, in.Admission.FullAccess); !ok {
				return nil, fmt.Errorf("dispatch refused: %s", reason)
			}
		}
		if in.TaskKind == KindCursor {
			if ok, reason := AuthorizeScope(adm.Strength, ScopeCursor, in.Admission.FullAccess); !ok {
				return nil, fmt.Errorf("dispatch refused: cursor dispatch requires explicit authorization: %s", reason)
			}
		}
	}
	depth := in.ParentDepth + 1
	if depth > MaxDepth {
		return nil, fmt.Errorf("dispatch refused: maximum nesting depth (%d) reached", MaxDepth)
	}
	if in.ParentReadOnly {
		b.ReadOnly = true
	}
	if b.FullAccess && !in.ParentFullAccess {
		return nil, fmt.Errorf("dispatch refused: full_access task requires a full-access parent chat")
	}
	if b.ReadOnly {
		b.FullAccess = false
	}
	if b.TokenBudget <= 0 {
		b.TokenBudget = DefaultTokenBudget
	}
	if b.TokenBudget > MaxTokenBudget {
		return nil, fmt.Errorf("dispatch refused: token_budget %d exceeds per-task cap %d", b.TokenBudget, MaxTokenBudget)
	}
	if b.IterBudget <= 0 {
		b.IterBudget = DefaultIterBudget
	}
	if b.IterBudget > MaxIterBudget {
		b.IterBudget = MaxIterBudget
	}
	dailyRemaining := in.DailyRemaining
	if dailyRemaining <= 0 {
		dailyRemaining = DailyBackgroundRemaining(in.DailyBudget, in.DailyUsedToday)
	}
	if b.TokenBudget > dailyRemaining {
		return nil, fmt.Errorf("dispatch refused: token_budget %d exceeds remaining daily background budget %d (foreground reserve %d protected)",
			b.TokenBudget, dailyRemaining, ForegroundReserveTokens(in.DailyBudget))
	}
	if b.TimeoutMinutes < 0 || b.TimeoutMinutes > MaxTimeoutMinutes {
		return nil, fmt.Errorf("dispatch refused: timeout_minutes must be 0..%d", MaxTimeoutMinutes)
	}
	for _, name := range b.ToolAllowlist {
		if in.KnownTools != nil && !in.KnownTools[name] {
			return nil, fmt.Errorf("dispatch refused: unknown tool %q in allowlist", name)
		}
		if b.ReadOnly && in.ReadOnlyTools != nil && !in.ReadOnlyTools[name] {
			return nil, fmt.Errorf("dispatch refused: tool %q is not read-only but the task is read_only", name)
		}
		if !b.FullAccess && in.FullAccessTools != nil && in.FullAccessTools[name] {
			return nil, fmt.Errorf("dispatch refused: tool %q requires full_access", name)
		}
		if (name == "dispatch_task" || name == "run_subagent") && depth >= MaxDepth {
			return nil, fmt.Errorf("dispatch refused: depth %d task may not dispatch further", depth)
		}
	}
	if b.Title == "" {
		b.Title = TruncateRunes(b.Goal, 80)
	}
	res := &GuardResult{Brief: b, Depth: depth,
		DailyRemainingEffective: dailyRemaining,
		ForegroundReserve:       ForegroundReserveTokens(in.DailyBudget)}
	if in.Split != nil {
		res.SplitRecommended, res.SplitReason = ShouldSplitSubagents(*in.Split)
	}
	return res, nil
}

// RouteMode is the deterministic pre-routing verdict (§3.2 規則層).
type RouteMode string

const (
	RouteDirect   RouteMode = "direct"   // foreground answers itself (full direct path)
	RouteDispatch RouteMode = "dispatch" // foreground restricted run: dispatch + ack
	RouteStatus   RouteMode = "status"   // deterministic task-status answer, no model call
	RouteCancel   RouteMode = "cancel"   // deterministic cancel, no model call
	RouteSteer    RouteMode = "steer"    // deterministic steer of a named task
)

// Route is one pre-routing decision.
type Route struct {
	Mode   RouteMode
	Reason string
	TaskID string // for status/cancel/steer of a named task
	Steer  string // steer payload text
	Ack    string // suggested ack wording for dispatch
}

var taskIDRe = regexp.MustCompile(`\b(?:task|sub|cur)_[0-9a-f]{12,}\b`)

var (
	cancelWords = []string{"取消", "停掉", "停止", "cancel", "stop"}
	statusWords = []string{"狀態", "進度", "做到哪", "好了沒", "status"}
	steerWords  = []string{"補充", "改需求", "改成", "另外", "steer"}
	longSignals = []string{
		"背景做", "背景跑", "背景查", "背景處理", "派工", "開一個任務", "開個任務",
		"開背景任務", "做完告訴我", "做完再告訴我", "之後告訴我", "慢慢查", "慢慢做",
		"平行查", "平行處理", "同時查", "同時處理", "丟背景", "放背景",
	}
	greetings = []string{"你好", "早安", "晚安", "謝謝", "在嗎", "哈囉", "hi", "hello"}
)

// PreRoute deterministically classifies an incoming message before any
// model call. It is deliberately narrow: only explicit background/task
// language routes away from the direct path, so ordinary chat and coding
// requests keep their existing behavior byte-for-byte.
func PreRoute(text string) Route {
	t := strings.TrimSpace(text)
	// Synthetic handoff notices are foreground input, never user commands:
	// "[Background subagent sub_x completed (status=ok)]" must not parse
	// as a status query for sub_x.
	if strings.HasPrefix(t, "[Background ") {
		return Route{Mode: RouteDirect, Reason: "handoff-notice"}
	}
	low := strings.ToLower(t)
	taskID := taskIDRe.FindString(t)
	if taskID != "" {
		for _, w := range cancelWords {
			if strings.Contains(low, w) {
				return Route{Mode: RouteCancel, Reason: "named-task-cancel", TaskID: taskID}
			}
		}
		for _, w := range statusWords {
			if strings.Contains(low, w) {
				return Route{Mode: RouteStatus, Reason: "named-task-status", TaskID: taskID}
			}
		}
		for _, w := range steerWords {
			if strings.Contains(low, w) {
				return Route{Mode: RouteSteer, Reason: "named-task-steer", TaskID: taskID, Steer: t}
			}
		}
	}
	if (strings.Contains(t, "背景任務") || strings.Contains(t, "派工任務") || strings.Contains(low, "subagent")) &&
		containsAny(low, statusWords) {
		return Route{Mode: RouteStatus, Reason: "task-list-status"}
	}
	if strings.HasPrefix(t, "任務狀態") || strings.Contains(t, "有哪些任務在跑") || strings.Contains(t, "任務清單") {
		return Route{Mode: RouteStatus, Reason: "task-list-status"}
	}
	for _, g := range greetings {
		if low == g || strings.HasPrefix(low, g+" ") || strings.HasPrefix(low, g+"，") {
			return Route{Mode: RouteDirect, Reason: "greeting"}
		}
	}
	for _, sig := range longSignals {
		if strings.Contains(t, sig) {
			return Route{Mode: RouteDispatch, Reason: "explicit-background:" + sig,
				Ack: TruncateAck("收到，我開背景任務處理，做完跟你說。")}
		}
	}
	return Route{Mode: RouteDirect, Reason: "default-direct"}
}

func containsAny(s string, words []string) bool {
	for _, w := range words {
		if strings.Contains(s, w) {
			return true
		}
	}
	return false
}

// ForegroundTools is the restricted foreground allowlist (§3.2): dispatch
// tools plus read-only lookup. No bash/browser/wallet/cursor direct tools —
// work goes through dispatch_task so it is durable and backgrounded.
var ForegroundTools = []string{
	"dispatch_task", "task_status", "task_cancel", "task_steer", "task_resume",
	"memory_search", "history_search", "archival_memory_search",
	"tg_history", "tg_search", "web_search", "web_fetch",
	"person_get", "person_list", "code_lookup",
}

// IsForegroundTool reports whether a tool is in the foreground allowlist.
func IsForegroundTool(name string) bool {
	for _, n := range ForegroundTools {
		if n == name {
			return true
		}
	}
	return false
}
