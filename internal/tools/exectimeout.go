package tools

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Per-tool execution caps. A single stuck tool must return a clear timeout
// error to the model instead of eating the whole job time budget.
const (
	// defaultToolExecTimeout bounds ordinary tools.
	defaultToolExecTimeout = 90 * time.Second
	// bashToolExecTimeout matches bash's own default timeout (120s) and is
	// the hard cap even when the model passes a huge timeout_seconds.
	bashToolExecTimeout = 120 * time.Second
	// cursorTaskExecTimeout matches cursor_task's own 30 minute limit.
	cursorTaskExecTimeout = 30 * time.Minute
	// askPersonExecTimeout covers ask_person's maximum wait (1800s) plus slack.
	askPersonExecTimeout = 1830 * time.Second
)

// toolExecTimeout returns the execution cap for a tool. A zero duration
// means no extra cap (dispatchers whose inner calls are capped instead).
// defaultToolExecTimeoutForTest, when non-zero, overrides the default cap in tests.
var defaultToolExecTimeoutForTest time.Duration

func toolExecTimeout(name string) time.Duration {
	switch name {
	case "bash":
		return bashToolExecTimeout
	case "cursor_task":
		return cursorTaskExecTimeout
	case "ask_person":
		return askPersonExecTimeout
	case "call_tool":
		return 0
	}
	if strings.HasPrefix(name, "mcp_") {
		return bashToolExecTimeout
	}
	if defaultToolExecTimeoutForTest > 0 {
		return defaultToolExecTimeoutForTest
	}
	return defaultToolExecTimeout
}

type toolExecResult struct {
	out string
	err error
}

// runWithToolTimeout runs fn under the per-tool cap. If the cap expires
// while the parent run context is still alive, it returns a model-readable
// timeout error (never a context error, so the agent run continues). If the
// tool ignores cancellation, the call returns anyway and the orphaned
// goroutine is abandoned.
func runWithToolTimeout(ctx context.Context, name string, fn func(context.Context) (string, error)) (string, error) {
	limit := toolExecTimeout(name)
	if limit <= 0 {
		return fn(ctx)
	}
	tctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	ch := make(chan toolExecResult, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				ch <- toolExecResult{err: fmt.Errorf("tool %s panicked: %v", name, p)}
			}
		}()
		out, err := fn(tctx)
		ch <- toolExecResult{out: out, err: err}
	}()
	select {
	case r := <-ch:
		if r.err != nil && tctx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
			return toolTimeoutMessage(name, limit, r.out), nil
		}
		return r.out, r.err
	case <-tctx.Done():
		if ctx.Err() != nil {
			// Parent run canceled or expired: keep existing abort semantics.
			select {
			case r := <-ch:
				return r.out, r.err
			case <-time.After(2 * time.Second):
				return "", ctx.Err()
			}
		}
		return toolTimeoutMessage(name, limit, ""), nil
	}
}

func toolTimeoutMessage(name string, limit time.Duration, partial string) string {
	msg := fmt.Sprintf("[tool error: %s timed out after %s and was stopped. Do not retry the same call unchanged; use a narrower or faster approach, or answer from what you already have.]",
		name, limit.Round(time.Second))
	if strings.TrimSpace(partial) != "" {
		return strings.TrimRight(partial, "\n") + "\n" + msg
	}
	return msg
}
