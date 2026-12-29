package agent

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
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
	return strings.Contains(out, "[tool error:") || strings.HasPrefix(strings.TrimSpace(out), "InputValidationError:")
}

const bashShortCircuitMsg = "Not run: the command before it in this step failed"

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
	mw.mu.Unlock()
	if sc == nil {
		return endpoint, nil
	}
	return func(callCtx context.Context, argumentsInJSON string, opts ...tool.Option) (string, error) {
		slot := sc.waitTurn(callCtx, tCtx.CallID)
		if slot != nil {
			defer slot.finish()
		}
		if callCtx.Err() != nil {
			return "", callCtx.Err()
		}
		if tCtx.Name == "bash" && sc.bashFailed.Load() {
			return bashShortCircuitMsg, nil
		}
		out, err := endpoint(callCtx, argumentsInJSON, opts...)
		if tCtx.Name == "bash" && isToolFailureOutput(out, err) {
			sc.bashFailed.Store(true)
		}
		return out, err
	}, nil
}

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
	mw.mu.Unlock()
	if sc == nil {
		return endpoint, nil
	}
	return func(callCtx context.Context, toolArgument *schema.ToolArgument, opts ...tool.Option) (*schema.ToolResult, error) {
		slot := sc.waitTurn(callCtx, tCtx.CallID)
		if slot != nil {
			defer slot.finish()
		}
		if callCtx.Err() != nil {
			return nil, callCtx.Err()
		}
		return endpoint(callCtx, toolArgument, opts...)
	}, nil
}
