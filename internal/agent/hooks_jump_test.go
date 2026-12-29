package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
)

func TestSingleJumpOverCompactionEmitsWarningAndPreEvictionSave(t *testing.T) {
	// Soft jump: tokens jump straight above CompactionTokens (80%) while still < ContextWindow (100%).
	// Must emit memory-pressure warning first and defer Tier-2 summarization by 1 turn.
	t.Run("soft_jump_warns_before_eviction", func(t *testing.T) {
		mw := &loopMiddleware{modelName: "main"}
		ctx := WithRunHooks(context.Background(), &RunHooks{
			ContextTokenLimit: 1000, // warn=700, compact=800, hard=1000
		})
		// Build 12 messages totaling ~850 estimated tokens (between 800 and 1000).
		msgs := []*schema.Message{schema.SystemMessage("sys")}
		for i := 0; i < 12; i++ {
			msgs = append(msgs, schema.UserMessage(strings.Repeat("測", 136))) // ~68 tokens each -> 12*72 = 864
		}
		state := &adk.ChatModelAgentState{Messages: msgs}
		_, st, err := mw.BeforeModelRewriteState(ctx, state, nil)
		if err != nil {
			t.Fatal(err)
		}
		last := st.Messages[len(st.Messages)-1]
		if !strings.Contains(last.Content, "記憶體壓力提醒") && !strings.Contains(last.Content, "memory") && !strings.Contains(last.Content, "記憶") {
			t.Fatalf("expected memory pressure warning appended on soft jump, got: %q", last.Content)
		}
		if len(st.Messages) != len(msgs)+1 {
			t.Fatalf("expected eviction deferred by 1 turn on first soft jump, got len=%d (was %d)", len(st.Messages), len(msgs))
		}
	})

	// Hard jump: tokens jump straight above ContextWindow (100%).
	// Must invoke OnPreEvictionSave before compacting AND append warning.
	t.Run("hard_jump_runs_pre_eviction_save", func(t *testing.T) {
		mw := &loopMiddleware{modelName: "main"}
		preSaved := 0
		summarized := false
		ctx := WithRunHooks(context.Background(), &RunHooks{
			ContextTokenLimit: 500, // warn=350, compact=400, hard=500
			OnPreEvictionSave: func(_ context.Context, evicting []*schema.Message) {
				preSaved = len(evicting)
			},
			Summarize: func(_ context.Context, text string) (string, error) {
				summarized = true
				return "compacted summary", nil
			},
		})
		msgs := []*schema.Message{schema.SystemMessage("sys")}
		for i := 0; i < 12; i++ {
			msgs = append(msgs, schema.UserMessage(strings.Repeat("測", 200))) // 100+ tokens each -> >1200 > 500
		}
		state := &adk.ChatModelAgentState{Messages: msgs}
		_, st, err := mw.BeforeModelRewriteState(ctx, state, nil)
		if err != nil {
			t.Fatal(err)
		}
		if preSaved == 0 {
			t.Fatal("expected OnPreEvictionSave to be called on hard single jump")
		}
		if !summarized {
			t.Fatal("expected Summarize to be called on hard single jump")
		}
		last := st.Messages[len(st.Messages)-1]
		if !strings.Contains(last.Content, "記憶") && !strings.Contains(last.Content, "memory") {
			t.Fatalf("expected memory pressure warning appended after hard jump, got: %q", last.Content)
		}
	})
}
