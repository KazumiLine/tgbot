package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
)

func dgTools() []*schema.ToolInfo {
	return []*schema.ToolInfo{{Name: "bash"}, {Name: "code_lookup"}, {Name: "cursor_task"}}
}

func lastContent(st *adk.ChatModelAgentState) string {
	return st.Messages[len(st.Messages)-1].Content
}

func step(t *testing.T, mw *loopMiddleware, ctx context.Context, msgs []*schema.Message) *adk.ChatModelAgentState {
	t.Helper()
	st := &adk.ChatModelAgentState{Messages: msgs, ToolInfos: dgTools()}
	_, out, err := mw.BeforeModelRewriteState(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDelegateGuardImmediateRemindsRound1AndRound4(t *testing.T) {
	mw := &loopMiddleware{BaseChatModelAgentMiddleware: &adk.BaseChatModelAgentMiddleware{}, maxIterations: 20}
	ctx := WithRunHooks(context.Background(), &RunHooks{Delegate: &DelegateGuard{Available: true, Immediate: true}})
	base := []*schema.Message{schema.UserMessage("你給cursor修")}
	out := step(t, mw, ctx, base)
	if !strings.Contains(lastContent(out), "Call cursor_task NOW in this round") {
		t.Fatalf("round 1 reminder missing: %q", lastContent(out))
	}
	for i := 2; i <= 3; i++ {
		out = step(t, mw, ctx, base)
		if strings.Contains(lastContent(out), "delegation is due") {
			t.Fatalf("round %d should not get the due reminder yet", i)
		}
	}
	out = step(t, mw, ctx, base)
	if !strings.Contains(lastContent(out), "delegation is due") {
		t.Fatalf("round 4 due reminder missing: %q", lastContent(out))
	}
}

func TestDelegateGuardRound4ForFixRequestAndModelPromise(t *testing.T) {
	for name, tc := range map[string]struct {
		g    *DelegateGuard
		msgs []*schema.Message
	}{
		"fix":     {&DelegateGuard{Available: true, Candidate: true}, []*schema.Message{schema.UserMessage("幫我修這個 bug")}},
		"promise": {&DelegateGuard{Available: true}, []*schema.Message{schema.UserMessage("看一下"), schema.AssistantMessage("我等等交給 Cursor", nil)}},
	} {
		mw := &loopMiddleware{BaseChatModelAgentMiddleware: &adk.BaseChatModelAgentMiddleware{}, maxIterations: 20}
		ctx := WithRunHooks(context.Background(), &RunHooks{Delegate: tc.g})
		var out *adk.ChatModelAgentState
		for i := 1; i <= 4; i++ {
			out = step(t, mw, ctx, tc.msgs)
			if i == 1 && strings.Contains(lastContent(out), "NOW in this round") {
				t.Fatalf("%s: non-immediate request must not get round-1 reminder", name)
			}
		}
		if !strings.Contains(lastContent(out), "delegation is due") {
			t.Fatalf("%s: round 4 due reminder missing", name)
		}
	}
	// Not a delegation request: no reminder.
	mw := &loopMiddleware{BaseChatModelAgentMiddleware: &adk.BaseChatModelAgentMiddleware{}, maxIterations: 20}
	ctx := WithRunHooks(context.Background(), &RunHooks{Delegate: &DelegateGuard{Available: true}})
	var out *adk.ChatModelAgentState
	for i := 1; i <= 5; i++ {
		out = step(t, mw, ctx, []*schema.Message{schema.UserMessage("服務狀態如何")})
	}
	if strings.Contains(lastContent(out), "delegation") {
		t.Fatal("status question must not be pushed to Cursor")
	}
}

func TestDelegateGuardNoReminderAfterCursorCalled(t *testing.T) {
	mw := &loopMiddleware{BaseChatModelAgentMiddleware: &adk.BaseChatModelAgentMiddleware{}, maxIterations: 20}
	ctx := WithRunHooks(context.Background(), &RunHooks{Delegate: &DelegateGuard{Available: true, Immediate: true}})
	msgs := []*schema.Message{schema.UserMessage("給cursor修"),
		{Role: schema.Assistant, ToolCalls: []schema.ToolCall{{ID: "c1", Function: schema.FunctionCall{Name: "cursor_task"}}}},
		schema.ToolMessage("cursor done", "c1")}
	for i := 1; i <= 5; i++ {
		out := step(t, mw, ctx, msgs)
		if strings.Contains(lastContent(out), "cursor_task NOW") {
			t.Fatalf("round %d reminded although cursor_task already ran", i)
		}
	}
}

func TestWrapUpKeepsCursorTaskOnceForDelegation(t *testing.T) {
	mw := &loopMiddleware{BaseChatModelAgentMiddleware: &adk.BaseChatModelAgentMiddleware{}, maxIterations: 3}
	ctx := WithRunHooks(context.Background(), &RunHooks{Delegate: &DelegateGuard{Available: true, Candidate: true}})
	msgs := []*schema.Message{schema.UserMessage("幫我修")}
	step(t, mw, ctx, msgs)
	step(t, mw, ctx, msgs)
	out := step(t, mw, ctx, msgs) // iter 3 == maxIterations -> step_limit
	if len(out.ToolInfos) != 1 || out.ToolInfos[0].Name != "cursor_task" {
		t.Fatalf("wrap-up should keep only cursor_task, got %+v", out.ToolInfos)
	}
	if !strings.Contains(lastContent(out), "one final call") {
		t.Fatalf("wrap-up reminder missing: %q", lastContent(out))
	}
	_, reason := mw.snapshot()
	if reason != "step_limit" {
		t.Fatalf("stopReason=%q", reason)
	}
	// Second wrap-up: the one final call is used up, tools are stripped.
	out = step(t, mw, ctx, msgs)
	if len(out.ToolInfos) != 0 {
		t.Fatalf("second wrap-up should strip tools, got %d", len(out.ToolInfos))
	}
}

func TestWrapUpStripsToolsWhenNotDelegating(t *testing.T) {
	mw := &loopMiddleware{BaseChatModelAgentMiddleware: &adk.BaseChatModelAgentMiddleware{}, maxIterations: 2}
	ctx := WithRunHooks(context.Background(), &RunHooks{Delegate: &DelegateGuard{Available: true}})
	msgs := []*schema.Message{schema.UserMessage("狀態")}
	step(t, mw, ctx, msgs)
	out := step(t, mw, ctx, msgs)
	if len(out.ToolInfos) != 0 {
		t.Fatalf("non-delegation wrap-up should strip tools, got %d", len(out.ToolInfos))
	}
}
