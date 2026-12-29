package agent

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
)

func TestTimeBudgetWrapUpTriggersBeforeDeadline(t *testing.T) {
	mw := &loopMiddleware{
		BaseChatModelAgentMiddleware: &adk.BaseChatModelAgentMiddleware{},
		maxIterations:                20,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ctx = WithRunHooks(ctx, &RunHooks{WrapUpReserve: 5 * time.Second})

	// iter 1 must NOT strip tools even if remaining <= WrapUpReserve.
	state1 := &adk.ChatModelAgentState{
		Messages:  []*schema.Message{schema.UserMessage("check venue")},
		ToolInfos: []*schema.ToolInfo{{Name: "bash"}},
	}
	_, out1, err := mw.BeforeModelRewriteState(ctx, state1, nil)
	if err != nil {
		t.Fatalf("iter 1 err: %v", err)
	}
	if len(out1.ToolInfos) != 1 {
		t.Fatalf("iter 1 should keep tools, got %d", len(out1.ToolInfos))
	}

	// iter 2 should strip tools and inject ask-when-not-found wrap-up reminder.
	state2 := &adk.ChatModelAgentState{
		Messages: []*schema.Message{
			schema.UserMessage("check venue"),
			schema.ToolMessage("no rows", "tc1"),
		},
		ToolInfos: []*schema.ToolInfo{{Name: "bash"}},
	}
	_, out2, err := mw.BeforeModelRewriteState(ctx, state2, nil)
	if err != nil {
		t.Fatalf("iter 2 err: %v", err)
	}
	if len(out2.ToolInfos) != 0 {
		t.Fatalf("iter 2 should strip tools on time_budget, got %d", len(out2.ToolInfos))
	}
	_, reason := mw.snapshot()
	if reason != "time_budget" {
		t.Fatalf("stopReason = %q, want time_budget", reason)
	}
	lastMsg := out2.Messages[len(out2.Messages)-1]
	if !strings.Contains(lastMsg.Content, "ask the user to clarify") {
		t.Fatalf("wrap-up reminder missing clarify guidance: %q", lastMsg.Content)
	}
}

func TestDefaultTimeBudgetDoesNotFireOnShortTestTimeout(t *testing.T) {
	mw := &loopMiddleware{
		BaseChatModelAgentMiddleware: &adk.BaseChatModelAgentMiddleware{},
		maxIterations:                20,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for iter := 1; iter <= 2; iter++ {
		st := &adk.ChatModelAgentState{
			Messages:  []*schema.Message{schema.UserMessage("hi")},
			ToolInfos: []*schema.ToolInfo{{Name: "bash"}},
		}
		_, out, err := mw.BeforeModelRewriteState(ctx, st, nil)
		if err != nil {
			t.Fatalf("iter %d err: %v", iter, err)
		}
		if len(out.ToolInfos) != 1 {
			t.Fatalf("iter %d should NOT strip tools on short test timeout", iter)
		}
	}
}
