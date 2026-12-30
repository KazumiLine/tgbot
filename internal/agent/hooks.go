package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"

	"tgagent/internal/letta"
)

// SteeringMessage is a new user message that arrived while the agent
// was actively running a turn.
type SteeringMessage struct {
	Sender string
	Text   string
}

// RunHooks carries optional per-run callbacks into Runner.Run via context
// without breaking the Agent / RunnerIface method signatures.
type RunHooks struct {
	// DrainSteering returns any new user messages buffered while this
	// turn was executing. Called right after tool results are collected
	// and before the next model invocation.
	DrainSteering func() []SteeringMessage
	// Background marks unattended/routine runs (e.g. allows up to 300s Retry-After).
	Background bool
	// CheckLoopStop returns a non-empty stop reason ("repeating", "no_progress", "cycle")
	// when the tool gateway's loop guard decides this run should gracefully wrap up.
	CheckLoopStop func() string
	// ContextTokenLimit sets the provider context window budget for tiered
	// context management (0 = default 100k).
	ContextTokenLimit int
	// Summarize optionally summarizes older dialogue turns during Tier 2
	// context compaction.
	Summarize func(ctx context.Context, text string) (string, error)
	// OnPreEvictionSave is optionally called right before Tier 2 sliding-window
	// eviction when tokens jumped straight past the compaction threshold without
	// a prior warning turn, so critical facts can be saved to memory first.
	OnPreEvictionSave func(ctx context.Context, evicting []*schema.Message)
	// OnProgressText is called (synchronously, in loop order) with the
	// assistant text emitted alongside tool calls in an intermediate
	// step, e.g. a short opening ack before a multi-step investigation.
	// Not called for background runs or for the final answer.
	OnProgressText func(ctx context.Context, text string)
	// OnModelStart / OnModelEnd report each ReAct loop model invocation for live job tracking.
	OnModelStart func(ctx context.Context, iter int, msgCount int)
	OnModelEnd   func(ctx context.Context, iter int, durationMS int64, text string, toolCalls []string, promptTokens, completionTokens int)
	// OnReasoning records inner-thoughts / reasoning content for admin debugging (Q7, never sent to Telegram).
	OnReasoning func(ctx context.Context, iter int, reasoning string)
	// WrapUpReserve, if positive, triggers a graceful tool-less wrap-up
	// ("time_budget") when ctx.Deadline() has <= WrapUpReserve remaining
	// (for iter > 1). When zero, a default 90s reserve applies once the
	// run has been active for at least 60s so short test timeouts are
	// unaffected.
	WrapUpReserve time.Duration
	// Delegate, when set and Available, guards Cursor delegation for
	// code-change requests (round-1 / round-4 reminders, and keeping
	// cursor_task available for one final call at wrap-up).
	Delegate *DelegateGuard
	// PlanExec enables optional plan-execute-replan orchestration around
	// per-step ReAct loops. When nil or !Enabled, Runner.Run runs a
	// single ReAct loop.
	PlanExec *PlanExecConfig
}

// PlanExecConfig configures the hybrid plan-execute-replan + ReAct loop.
type PlanExecConfig struct {
	Enabled bool
	// UserQuery is the raw user text for this turn, shown to the
	// replanner so volatile tail context messages are not misread.
	UserQuery string
	// PlannerProfile optionally overrides the model used for replanning
	// and final synthesis; nil reuses the main run profile. Whether to
	// plan is decided by the main model inside the initial ReAct pass.
	PlannerProfile *Profile
	// MaxSteps caps the number of steps in one plan (default 6).
	MaxSteps int
	// StepMaxIterations caps ReAct iterations per step (default 8).
	StepMaxIterations int
	// MaxReplans caps how many times the replanner may revise remaining
	// steps (default 3).
	MaxReplans int
	// HasCursorOutcome, if set, is checked after each step so a step
	// that handed work to cursor_task exits the plan loop immediately.
	HasCursorOutcome func() bool
	// OnPlanEvent reports plan lifecycle events (plan_skip, plan_created,
	// plan_step_start, plan_step_end, plan_replan, plan_finish) for logs
	// and the job monitor.
	OnPlanEvent func(ctx context.Context, kind, detail string)
}

type runHooksKey struct{}

// WithRunHooks attaches per-run hooks to ctx.
func WithRunHooks(ctx context.Context, hooks *RunHooks) context.Context {
	if hooks == nil {
		return ctx
	}
	return context.WithValue(ctx, runHooksKey{}, hooks)
}

// RunHooksFromContext returns the RunHooks attached to ctx, if any.
func RunHooksFromContext(ctx context.Context) *RunHooks {
	return runHooksFromContext(ctx)
}

func runHooksFromContext(ctx context.Context) *RunHooks {
	if ctx == nil {
		return nil
	}
	h, _ := ctx.Value(runHooksKey{}).(*RunHooks)
	return h
}

// FormatSteeringReminder formats mid-turn user messages for injection
// into the model context.
func FormatSteeringReminder(msgs []SteeringMessage) string {
	var sb strings.Builder
	sb.WriteString("<system-reminder>The user sent a new message while you were working:\n")
	for _, m := range msgs {
		sender := strings.TrimSpace(m.Sender)
		if sender == "" {
			sender = "user"
		}
		fmt.Fprintf(&sb, "%s: %s\n", sender, strings.TrimSpace(m.Text))
	}
	sb.WriteString("Address the message above as you continue this turn.</system-reminder>")
	return sb.String()
}

// loopMiddleware integrates mid-turn steering, graceful wrap-up on
// max iterations / loop guard stops, and tiered context management
// into Eino's ChatModelAgent lifecycle.
type loopMiddleware struct {
	*adk.BaseChatModelAgentMiddleware
	runner        *Runner
	modelName     string
	maxIterations int
	readOnlyMap   map[string]bool
	knownTools    map[string]bool
	toolsByName   map[string]tool.BaseTool
	// toolSchemas caches each tool's parameter JSON schema, used to
	// normalize argument types before execution (toolrecovery.go).
	toolSchemas map[string]string
	// ledger is the per-run tool call ledger for G3 degradation
	// (tooldegrade.go): failed-action records, identical-repeat and
	// duplicate side-effect guards. Lazily created via toolLedger().
	ledger *toolCallLedger

	mu                   sync.Mutex
	iteration            int
	stopReason           string
	lastMessages         []*schema.Message
	lastPromptTokens     int
	lastMsgCountAtReport int
	summaryCache         tier2SummaryCache
	memoryPressureWarned bool
	delegateReminded     bool
	delegateWrapKept     bool
	currentStep          *stepCoordinator
	modelStartAt         time.Time
	runStartAt           time.Time
}

const (
	defaultWrapUpReserve    = 90 * time.Second
	defaultWrapUpMinElapsed = 60 * time.Second
)

func (mw *loopMiddleware) snapshot() (msgs []*schema.Message, stopReason string) {
	mw.mu.Lock()
	defer mw.mu.Unlock()
	cp := make([]*schema.Message, len(mw.lastMessages))
	copy(cp, mw.lastMessages)
	return cp, mw.stopReason
}

// AfterAgent records the final state, which includes tool results produced
// after the last model call (for example when a ReturnDirectly tool such as
// submit_plan ends the loop). Without it the snapshot would stop at the
// assistant message that requested those tools.
func (mw *loopMiddleware) AfterAgent(ctx context.Context, state *adk.ChatModelAgentState) (context.Context, error) {
	if state == nil || len(state.Messages) == 0 {
		return ctx, nil
	}
	mw.mu.Lock()
	mw.lastMessages = make([]*schema.Message, len(state.Messages))
	copy(mw.lastMessages, state.Messages)
	mw.mu.Unlock()
	return ctx, nil
}

func (mw *loopMiddleware) BeforeModelRewriteState(
	ctx context.Context,
	state *adk.ChatModelAgentState,
	mc *adk.ModelContext,
) (context.Context, *adk.ChatModelAgentState, error) {
	if state == nil || len(state.Messages) == 0 {
		return ctx, state, nil
	}
	hooks := runHooksFromContext(ctx)
	acctID := accountIDFromContext(ctx)

	mw.mu.Lock()
	mw.iteration++
	iter := mw.iteration
	now := time.Now()
	mw.modelStartAt = now
	if mw.runStartAt.IsZero() {
		mw.runStartAt = now
	}
	runStartAt := mw.runStartAt
	lastReportedPrompt := mw.lastPromptTokens
	lastReportedCount := mw.lastMsgCountAtReport
	mw.mu.Unlock()
	if hooks != nil && hooks.OnModelStart != nil {
		hooks.OnModelStart(ctx, iter, len(state.Messages))
	}

	// 1. Mid-turn steering: inject new user messages right after tool results.
	last := state.Messages[len(state.Messages)-1]
	if last != nil && last.Role == schema.Tool && hooks != nil && hooks.DrainSteering != nil {
		if steered := hooks.DrainSteering(); len(steered) > 0 {
			reminder := FormatSteeringReminder(steered)
			state.Messages = append(state.Messages, schema.UserMessage(reminder))
			if mw.runner != nil {
				mw.runner.emit(acctID, "mid_turn_steering", fmt.Sprintf("count=%d", len(steered)))
			}
		}
	}

	// 2. Letta sliding-window context management with MemGPT memory-pressure warning (Q4 B).
	limit := 0
	if hooks != nil && hooks.ContextTokenLimit > 0 {
		limit = hooks.ContextTokenLimit
	}
	th := letta.ModelThresholdFor(mw.modelName, limit)
	threshold := th.CompactionTokens()
	warnThreshold := th.WarnTokens()
	currentTokens := 0
	if lastReportedPrompt > 0 {
		currentTokens = lastReportedPrompt
		if len(state.Messages) > lastReportedCount {
			currentTokens += estimateMessagesTokens(state.Messages[lastReportedCount:])
		}
	} else {
		currentTokens = estimateMessagesTokens(state.Messages)
	}
	justWarned := false
	if currentTokens >= warnThreshold {
		mw.mu.Lock()
		alreadyWarned := mw.memoryPressureWarned
		if !alreadyWarned {
			mw.memoryPressureWarned = true
			justWarned = true
		}
		mw.mu.Unlock()
		if justWarned {
			if mw.runner != nil {
				mw.runner.emit(acctID, "letta_memory_pressure_warn", fmt.Sprintf("tokens=%d limit=%d", currentTokens, th.ContextWindow))
			}
			if currentTokens <= threshold {
				state.Messages = append(state.Messages, schema.UserMessage(letta.MemoryPressureWarning(currentTokens, th.ContextWindow)))
			}
		}
	}
	if currentTokens > threshold {
		evicted, saved := evictOlderToolResults(state.Messages, keepRecentToolMessages)
		if evicted > 0 {
			currentTokens -= saved
			if mw.runner != nil {
				mw.runner.emit(acctID, "context_tier1_evict", fmt.Sprintf("evicted=%d saved_est=%d", evicted, saved))
			}
		}
		if currentTokens > threshold {
			if justWarned && currentTokens < th.ContextWindow {
				state.Messages = append(state.Messages, schema.UserMessage(letta.MemoryPressureWarning(currentTokens, th.ContextWindow)))
			} else {
				if justWarned && hooks != nil && hooks.OnPreEvictionSave != nil {
					sliding := make([]letta.SlidingMsg, len(state.Messages))
					for i, m := range state.Messages {
						if m == nil {
							continue
						}
						sliding[i] = letta.SlidingMsg{Role: string(m.Role), HasToolCalls: len(m.ToolCalls) > 0, Tokens: len([]rune(m.Content)) / 2}
					}
					if sIdx, eIdx := letta.SelectEvictionCutoff(sliding, th.KeepFraction, 6); eIdx > sIdx {
						hooks.OnPreEvictionSave(ctx, state.Messages[sIdx:eIdx])
					}
				}
				var summarizeFn func(context.Context, string) (string, error)
				if hooks != nil {
					summarizeFn = hooks.Summarize
				}
				mw.mu.Lock()
				compacted, ok := summarizeOlderDialogue(ctx, state.Messages, &mw.summaryCache, summarizeFn)
				mw.mu.Unlock()
				if ok {
					state.Messages = compacted
					if mw.runner != nil {
						mw.runner.emit(acctID, "context_tier2_summarize", fmt.Sprintf("messages=%d", len(compacted)))
					}
				}
				if justWarned {
					state.Messages = append(state.Messages, schema.UserMessage(letta.MemoryPressureWarning(currentTokens, th.ContextWindow)))
				}
			}
		}
	}

	// 2b. Cursor delegation guard.
	dg := (*DelegateGuard)(nil)
	if hooks != nil {
		dg = hooks.Delegate
	}
	if dg != nil && dg.Available && hasToolInfo(state.ToolInfos, "cursor_task") && !cursorCalledIn(state.Messages) {
		mw.mu.Lock()
		reminded := mw.delegateReminded
		mw.mu.Unlock()
		switch {
		case iter == 1 && dg.Immediate:
			state.Messages = append(state.Messages, schema.UserMessage(delegateNowReminder))
			if mw.runner != nil {
				mw.runner.emit(acctID, "cursor_delegate_reminder", "round=1 immediate=true")
			}
		case iter >= DelegateRemindRound && !reminded && (dg.Immediate || dg.Candidate || modelSaidDelegateIn(state.Messages)):
			state.Messages = append(state.Messages, schema.UserMessage(delegateDueReminder))
			mw.mu.Lock()
			mw.delegateReminded = true
			mw.mu.Unlock()
			if mw.runner != nil {
				mw.runner.emit(acctID, "cursor_delegate_reminder", fmt.Sprintf("round=%d", iter))
			}
		}
	}

	// 3. Graceful wrap-up: before hitting maxIterations OR when the loop guard
	//    flags repeating / no_progress / cycle, strip tools and force one final answer.
	wrapReason := ""
	if hooks != nil && hooks.CheckLoopStop != nil {
		if r := hooks.CheckLoopStop(); r != "" {
			wrapReason = r
		}
	}
	if wrapReason == "" && iter > 1 && len(state.ToolInfos) > 0 {
		if dl, ok := ctx.Deadline(); ok {
			remaining := time.Until(dl)
			if hooks != nil && hooks.WrapUpReserve > 0 {
				if remaining <= hooks.WrapUpReserve {
					wrapReason = "time_budget"
				}
			} else if !runStartAt.IsZero() && time.Since(runStartAt) >= defaultWrapUpMinElapsed && remaining <= defaultWrapUpReserve {
				wrapReason = "time_budget"
			}
		}
	}
	if wrapReason == "" && mw.maxIterations > 1 && iter >= mw.maxIterations && len(state.ToolInfos) > 0 {
		wrapReason = "step_limit"
	}
	toolsBeforeWrap := append([]*schema.ToolInfo(nil), state.ToolInfos...)
	if wrapReason != "" {
		if wrapReason == "browser_retry_limit" {
			// Keep browser_handoff available so the model can hand the
			// browser to the human instead of only reporting that it stopped.
			var keep []*schema.ToolInfo
			for _, ti := range state.ToolInfos {
				if ti != nil && ti.Name == "browser_handoff" {
					keep = append(keep, ti)
				}
			}
			state.ToolInfos = keep
		} else {
			state.ToolInfos = nil
		}
		keepCursor := false
		if dg != nil && dg.Available && wrapReason != "browser_retry_limit" &&
			(dg.Immediate || dg.Candidate || modelSaidDelegateIn(state.Messages)) && !cursorCalledIn(state.Messages) {
			mw.mu.Lock()
			kept := mw.delegateWrapKept
			mw.delegateWrapKept = true
			mw.mu.Unlock()
			if !kept {
				for _, ti := range toolsBeforeWrap {
					if ti != nil && ti.Name == "cursor_task" {
						keepCursor = true
						state.ToolInfos = []*schema.ToolInfo{ti}
					}
				}
			}
		}
		reminder := fmt.Sprintf("<system-reminder>Stop calling tools (reason: %s). "+
			"Do NOT request any more tool calls. Summarize what you have already found and answer the user directly. "+
			"If a venue, table, operator, or entity name could not be matched in the database or logs, "+
			"clearly state what you checked and ask the user to clarify which venue/table/target they mean.</system-reminder>", wrapReason)
		if wrapReason == "browser_retry_limit" {
			reminder = "<system-reminder>Stop retrying browser actions (reason: browser_retry_limit). " +
				"The same browser step / CAPTCHA made no progress after repeated attempts. " +
				"If browser_handoff is available and you have not called it yet in this run, call browser_handoff NOW " +
				"(reason: captcha or verification) so the user gets the remote browser button in this chat and can take over; " +
				"then reply with one casual sentence saying what is blocked and asking them to tap the button and tell you when done. " +
				"Do not tell the user to open the website themselves. Only if browser_handoff is unavailable, reply with what you tried and what blocked you.</system-reminder>"
		} else if wrapReason == "same_tool_failures" {
			reminder = fmt.Sprintf("<system-reminder>Stop calling tools (reason: %s). "+
				"Do NOT request any more tool calls. The same tool kept failing after repeated attempts. Reply to the user now: say clearly what you tried, "+
				"what blocked you, what you already found, and the next options.</system-reminder>", wrapReason)
		}
		if keepCursor {
			reminder = fmt.Sprintf(delegateWrapUpReminder, wrapReason)
		}
		state.Messages = append(state.Messages, schema.UserMessage(reminder))
		mw.mu.Lock()
		mw.stopReason = wrapReason
		mw.mu.Unlock()
		if mw.runner != nil {
			mw.runner.emit(acctID, "graceful_wrapup", fmt.Sprintf("reason=%s iter=%d", wrapReason, iter))
		}
	}

	mw.mu.Lock()
	mw.lastMessages = make([]*schema.Message, len(state.Messages))
	copy(mw.lastMessages, state.Messages)
	mw.mu.Unlock()

	return ctx, state, nil
}

func (mw *loopMiddleware) AfterModelRewriteState(
	ctx context.Context,
	state *adk.ChatModelAgentState,
	mc *adk.ModelContext,
) (context.Context, *adk.ChatModelAgentState, error) {
	if state == nil || len(state.Messages) == 0 {
		return ctx, state, nil
	}
	last := state.Messages[len(state.Messages)-1]
	mw.mu.Lock()
	if last != nil && last.ResponseMeta != nil && last.ResponseMeta.Usage != nil && last.ResponseMeta.Usage.PromptTokens > 0 {
		mw.lastPromptTokens = last.ResponseMeta.Usage.PromptTokens
		mw.lastMsgCountAtReport = len(state.Messages)
	}
	mw.lastMessages = make([]*schema.Message, len(state.Messages))
	copy(mw.lastMessages, state.Messages)
	if last != nil && len(last.ToolCalls) > 0 {
		mw.currentStep = newStepCoordinator(last.ToolCalls, mw.readOnlyMap, mw.knownTools)
	} else {
		mw.currentStep = nil
	}
	iter := mw.iteration
	startedAt := mw.modelStartAt
	mw.mu.Unlock()
	if last != nil && last.Role == schema.Assistant {
		if extra := reasoningFromExtra(last); extra != "" && strings.TrimSpace(last.ReasoningContent) == "" {
			cp := *last
			cp.ReasoningContent = extra
			state.Messages[len(state.Messages)-1] = &cp
			last = &cp
		}
		if reasoning, cleaned := extractInnerThoughts(last); reasoning != "" || cleaned != last.Content || last.ReasoningContent != "" {
			if cleaned != last.Content || last.ReasoningContent != "" {
				cp := *last
				cp.Content = cleaned
				cp.ReasoningContent = ""
				state.Messages[len(state.Messages)-1] = &cp
				last = &cp
			}
			if reasoning != "" {
				if hooks := runHooksFromContext(ctx); hooks != nil && hooks.OnReasoning != nil {
					hooks.OnReasoning(ctx, iter, reasoning)
				}
			}
		}
	}
	if hooks := runHooksFromContext(ctx); hooks != nil && hooks.OnModelEnd != nil && last != nil {
		var durMS int64
		if !startedAt.IsZero() {
			durMS = time.Since(startedAt).Milliseconds()
		}
		var tcNames []string
		for _, tc := range last.ToolCalls {
			if tc.Function.Name != "" {
				tcNames = append(tcNames, tc.Function.Name)
			}
		}
		pt, ct := 0, 0
		if last.ResponseMeta != nil && last.ResponseMeta.Usage != nil {
			pt = last.ResponseMeta.Usage.PromptTokens
			ct = last.ResponseMeta.Usage.CompletionTokens
		}
		hooks.OnModelEnd(ctx, iter, durMS, last.Content, tcNames, pt, ct)
	}
	return ctx, state, nil
}

// reasoningFromExtra recovers provider reasoning stored in message Extra
// under common keys when ReasoningContent was not populated.
func reasoningFromExtra(msg *schema.Message) string {
	if msg == nil || len(msg.Extra) == 0 {
		return ""
	}
	for _, k := range []string{"reasoning_content", "reasoning", "thinking", "reasoning_text"} {
		if v, ok := msg.Extra[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}
