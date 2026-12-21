package agent

import (
	"context"
	"fmt"
	"strings"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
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

// loopMiddleware integrates mid-turn steering (and later P1 features)
// into Eino's ChatModelAgent lifecycle.
type loopMiddleware struct {
	*adk.BaseChatModelAgentMiddleware
	runner *Runner
}

func (mw *loopMiddleware) BeforeModelRewriteState(
	ctx context.Context,
	state *adk.ChatModelAgentState,
	mc *adk.ModelContext,
) (context.Context, *adk.ChatModelAgentState, error) {
	if state == nil || len(state.Messages) == 0 {
		return ctx, state, nil
	}
	// Inject mid-turn steering right after tool results are collected
	// and before the next model call.
	last := state.Messages[len(state.Messages)-1]
	if last != nil && last.Role == schema.Tool {
		if hooks := runHooksFromContext(ctx); hooks != nil && hooks.DrainSteering != nil {
			if steered := hooks.DrainSteering(); len(steered) > 0 {
				reminder := FormatSteeringReminder(steered)
				state.Messages = append(state.Messages, schema.UserMessage(reminder))
				if mw.runner != nil {
					mw.runner.emit(accountIDFromContext(ctx), "mid_turn_steering", fmt.Sprintf("count=%d", len(steered)))
				}
			}
		}
	}
	return ctx, state, nil
}
