package agent

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"

	"tgagent/internal/core"
)

// ReadOnlyTool may be implemented by tool.BaseTool wrappers to indicate
// whether the tool has no side effects and is safe for concurrent execution
// within a single model step.
type ReadOnlyTool interface {
	IsReadOnly() bool
}

// buildReadOnlyMap inspects the bound tools and returns a map of
// toolName -> isReadOnly.
func buildReadOnlyMap(tools []tool.BaseTool) map[string]bool {
	m := make(map[string]bool, len(tools))
	ctx := context.Background()
	for _, t := range tools {
		if t == nil {
			continue
		}
		info, err := t.Info(ctx)
		if err != nil || info == nil {
			continue
		}
		if ro, ok := t.(ReadOnlyTool); ok {
			m[info.Name] = ro.IsReadOnly()
		}
	}
	return m
}

type stepCallSlot struct {
	index    int
	name     string
	readOnly bool
	waitFor  []chan struct{}
	done     chan struct{}
	closeOne sync.Once
	// claimed is set when an unknown-tool call (which bypasses the
	// middleware wrapper) takes ownership of this slot.
	claimed bool
}

func (s *stepCallSlot) finish() {
	s.closeOne.Do(func() { close(s.done) })
}

// stepCoordinator enforces per-step tool execution ordering inside Eino's
// parallel ToolsNode:
//   - Contiguous read-only tools execute concurrently.
//   - Mutating/side-effect tools execute sequentially in the model's order,
//     waiting for all preceding calls in the step to finish first.
//   - If an earlier "bash" call in the same step fails, subsequent "bash"
//     calls in that step are short-circuited without executing.
type stepCoordinator struct {
	slots      map[string]*stepCallSlot
	bashFailed atomic.Bool
	claimMu    sync.Mutex
}

// newStepCoordinator builds the ordering slots for one model step. known
// (when non-nil) lists the tool names that pass through the middleware
// wrapper; calls to any other name are handled by Eino's
// UnknownToolsHandler, which bypasses the wrapper. Such slots are
// released immediately unless the name is a tool alias that the unknown
// handler executes itself (those release their slot when done), so a
// hallucinated tool name can never block later calls in the same step.
func newStepCoordinator(calls []schema.ToolCall, readOnlyMap map[string]bool, known map[string]bool) *stepCoordinator {
	sc := &stepCoordinator{
		slots: make(map[string]*stepCallSlot, len(calls)),
	}
	dones := make([]chan struct{}, len(calls))
	for i := range calls {
		dones[i] = make(chan struct{})
	}
	lastMutIdx := -1
	for i, tc := range calls {
		ro := readOnlyMap[tc.Function.Name]
		var waits []chan struct{}
		if ro {
			if lastMutIdx >= 0 {
				waits = []chan struct{}{dones[lastMutIdx]}
			}
		} else {
			if i > 0 {
				waits = append(waits, dones[:i]...)
			}
			lastMutIdx = i
		}
		slot := &stepCallSlot{
			index:    i,
			name:     tc.Function.Name,
			readOnly: ro,
			waitFor:  waits,
			done:     dones[i],
		}
		sc.slots[tc.ID] = slot
		if known != nil && !known[tc.Function.Name] && !aliasHandledByUnknownHandler(tc.Function.Name, known) {
			slot.finish()
		}
	}
	return sc
}

// claimUnknownSlot finds the slot of an unknown-tool call by tool name
// (the unknown handler receives no call ID). Returns nil when the call has
// no slot.
func (sc *stepCoordinator) claimUnknownSlot(name string) *stepCallSlot {
	if sc == nil {
		return nil
	}
	sc.claimMu.Lock()
	defer sc.claimMu.Unlock()
	var best *stepCallSlot
	for _, slot := range sc.slots {
		if slot.name != name || slot.claimed {
			continue
		}
		if best == nil || slot.index < best.index {
			best = slot
		}
	}
	if best != nil {
		best.claimed = true
	}
	return best
}

// waitSlot waits until slot's turn in the step ordering.
func (sc *stepCoordinator) waitSlot(ctx context.Context, slot *stepCallSlot) {
	if slot == nil {
		return
	}
	for _, ch := range slot.waitFor {
		select {
		case <-ch:
		case <-ctx.Done():
			return
		}
	}
}

func (sc *stepCoordinator) waitTurn(ctx context.Context, callID string) *stepCallSlot {
	if sc == nil {
		return nil
	}
	slot, ok := sc.slots[callID]
	if !ok {
		return nil
	}
	for _, ch := range slot.waitFor {
		select {
		case <-ch:
		case <-ctx.Done():
			return slot
		}
	}
	return slot
}

func isToolFailureOutput(out string, err error) bool {
	if err != nil {
		return true
	}
	return strings.Contains(out, "[tool error") || strings.Contains(out, "[failed-action]") ||
		strings.HasPrefix(strings.TrimSpace(out), "InputValidationError:")
}

const bashShortCircuitMsg = "Not run: the command before it in this step failed"

// toolLedger returns the per-run G3 ledger, creating it on first
// use (middleware built outside newAgent in tests).
func (mw *loopMiddleware) toolLedger() *toolCallLedger {
	mw.mu.Lock()
	defer mw.mu.Unlock()
	if mw.ledger == nil {
		mw.ledger = newToolCallLedger()
	}
	return mw.ledger
}

// degradeEmitter returns the observability callback for G3 events:
// one runner event per classification/retry/block, carrying only
// tool/class/action/attempts (never argument values). The CTRB
// benchadapter turns these into its side log.
func (mw *loopMiddleware) degradeEmitter(ctx context.Context, toolName string) func(string, toolErrorClass, int) {
	if mw.runner == nil {
		return nil
	}
	acct := accountIDFromContext(ctx)
	return func(action string, class toolErrorClass, attempts int) {
		mw.runner.emit(acct, "tool_degrade",
			"tool="+toolName+" action="+action+" class="+string(class)+
				" attempts="+itoa(attempts))
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

// currentIteration is the model-step index used by the ledger's
// same-step duplicate-mutation allowance.
func (mw *loopMiddleware) currentIteration() int {
	mw.mu.Lock()
	defer mw.mu.Unlock()
	return mw.iteration
}

// WrapInvokableToolCall wraps every tool execution in the run:
// step ordering, argument normalization (provider value-tag
// stripping + schema type coercion, see core.NormalizeToolArgsJSON),
// and conversion of tool execution errors into model-readable tool
// results so one failed call never aborts the whole run — the model
// sees the error and can fix its arguments and retry.
func (mw *loopMiddleware) WrapInvokableToolCall(
	ctx context.Context,
	endpoint adk.InvokableToolCallEndpoint,
	tCtx *adk.ToolContext,
) (adk.InvokableToolCallEndpoint, error) {
	if tCtx == nil {
		return endpoint, nil
	}
	mw.mu.Lock()
	sc := mw.currentStep
	schemaJSON := mw.toolSchemas[tCtx.Name]
	mw.mu.Unlock()
	return func(callCtx context.Context, argumentsInJSON string, opts ...tool.Option) (string, error) {
		if sc != nil {
			slot := sc.waitTurn(callCtx, tCtx.CallID)
			if slot != nil {
				defer slot.finish()
			}
		}
		if callCtx.Err() != nil {
			return "", callCtx.Err()
		}
		if tCtx.Name == "bash" && sc != nil && sc.bashFailed.Load() {
			return bashShortCircuitMsg, nil
		}
		argumentsInJSON = core.NormalizeToolArgsJSON(argumentsInJSON, schemaJSON)
		// G3 degradation: classification, bounded transient retry
		// (read-only only), structured failed-action results,
		// identical-repeat and duplicate side-effect guards.
		out, err := executeWithDegradation(callCtx, mw.toolLedger(),
			tCtx.Name, argumentsInJSON, schemaJSON,
			mw.readOnlyMap[tCtx.Name], mw.currentIteration(),
			mw.degradeEmitter(callCtx, tCtx.Name),
			func(c context.Context, args string) (string, error) {
				return endpoint(c, args, opts...)
			})
		if tCtx.Name == "bash" && sc != nil && isToolFailureOutput(out, err) {
			sc.bashFailed.Store(true)
		}
		return out, err
	}, nil
}

// WrapEnhancedInvokableToolCall is WrapInvokableToolCall for
// multimodal (enhanced) tools.
func (mw *loopMiddleware) WrapEnhancedInvokableToolCall(
	ctx context.Context,
	endpoint adk.EnhancedInvokableToolCallEndpoint,
	tCtx *adk.ToolContext,
) (adk.EnhancedInvokableToolCallEndpoint, error) {
	if tCtx == nil {
		return endpoint, nil
	}
	mw.mu.Lock()
	sc := mw.currentStep
	schemaJSON := mw.toolSchemas[tCtx.Name]
	mw.mu.Unlock()
	return func(callCtx context.Context, toolArgument *schema.ToolArgument, opts ...tool.Option) (*schema.ToolResult, error) {
		if sc != nil {
			slot := sc.waitTurn(callCtx, tCtx.CallID)
			if slot != nil {
				defer slot.finish()
			}
		}
		if callCtx.Err() != nil {
			return nil, callCtx.Err()
		}
		if toolArgument != nil && toolArgument.Text != "" {
			normalized := core.NormalizeToolArgsJSON(toolArgument.Text, schemaJSON)
			if normalized != toolArgument.Text {
				cp := *toolArgument
				cp.Text = normalized
				toolArgument = &cp
			}
		}
		res, err := endpoint(callCtx, toolArgument, opts...)
		if err == nil || callCtx.Err() != nil {
			return res, err
		}
		// G3: classify + structured failed-action record (enhanced
		// tools get no auto-retry: results are multimodal and the
		// side-effect profile is unknown here).
		class, detail, _ := detectToolFailure("", err)
		argsText := ""
		if toolArgument != nil {
			argsText = toolArgument.Text
		}
		mw.toolLedger().recordFailure(tCtx.Name, argsText, !mw.readOnlyMap[tCtx.Name], class, detail, 1)
		if emit := mw.degradeEmitter(callCtx, tCtx.Name); emit != nil {
			emit("classified", class, 1)
		}
		text := structuredToolFailure(tCtx.Name, argsText, class, 1, detail, !mw.readOnlyMap[tCtx.Name])
		parts := []schema.ToolOutputPart{}
		if res != nil {
			parts = append(parts, res.Parts...)
		}
		parts = append(parts, schema.ToolOutputPart{Type: schema.ToolPartTypeText, Text: text})
		return &schema.ToolResult{Parts: parts}, nil
	}, nil
}
