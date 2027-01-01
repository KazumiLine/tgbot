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
	MaxDepth           = 2
	GlobalConcurrency  = 2
	DefaultTokenBudget = 60000
	MaxTokenBudget     = 200000
	MaxTimeoutMinutes  = 60
)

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
	// (0 = unknown/unlimited). A dispatch may not reserve more than it.
	DailyRemaining int64
}

// GuardResult is the guard verdict with the normalized brief.
type GuardResult struct {
	Brief Brief
	Depth int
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
	if strings.TrimSpace(b.DoneCriteria) == "" && strings.TrimSpace(b.OutputFormat) == "" {
		return nil, fmt.Errorf("dispatch refused: brief needs done_criteria or output_format so the subagent knows what finished looks like")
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
	if in.DailyRemaining > 0 && b.TokenBudget > in.DailyRemaining {
		return nil, fmt.Errorf("dispatch refused: token_budget %d exceeds remaining daily budget %d", b.TokenBudget, in.DailyRemaining)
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
	return &GuardResult{Brief: b, Depth: depth}, nil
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
				Ack: "收到，我開背景任務處理，做完跟你說。"}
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
	"dispatch_task", "task_status", "task_cancel", "task_steer",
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
