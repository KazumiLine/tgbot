package main

import (
	"context"
	"strings"
	"testing"

	"tgagent/internal/agent"
)

// fakeRunner records what the pipeline offered it and replies with
// a two-paragraph text (=> two bubbles).
type fakeRunner struct {
	histories    [][]*agent.Message
	toolCounts   []int
	instructions []string
	profiles     []agent.Profile
}

func (f *fakeRunner) Run(_ context.Context, _ string, p agent.Profile,
	instruction string, history []*agent.Message, toolList []agent.Tool,
	_ int) (*agent.Result, error) {
	f.histories = append(f.histories, history)
	f.toolCounts = append(f.toolCounts, len(toolList))
	f.instructions = append(f.instructions, instruction)
	f.profiles = append(f.profiles, p)
	return &agent.Result{
		Text:  "第一段\n第二段",
		Usage: agent.Usage{Prompt: 10, Completion: 5},
	}, nil
}

func (f *fakeRunner) Generate(context.Context, string, agent.Profile, string, string) (string, error) {
	return "{}", nil
}

func TestBenchAdapterPipeline(t *testing.T) {
	fake := &fakeRunner{}
	b, err := newBench(benchConfig{
		BaseURL: "http://localhost.invalid/v1", APIKey: "test-key",
		Model: "test-model", Temperature: 0, MaxTokens: 1024,
		DataDir: t.TempDir(),
	}, fake)
	if err != nil {
		t.Fatal(err)
	}
	defer b.cleanup()

	resp := b.handlePrompt(context.Background(), "你好")
	if resp.Error != "" {
		t.Fatalf("error: %s", resp.Error)
	}
	if len(resp.Bubbles) != 2 || resp.Text != "第一段\n第二段" {
		t.Fatalf("bubbles not captured/merged: %+v", resp)
	}
	if resp.PromptTokens != 10 || resp.CompletionTokens != 5 || resp.Calls != 1 {
		t.Fatalf("usage/calls not attributed: %+v", resp)
	}
	if len(fake.toolCounts) != 1 || fake.toolCounts[0] != 0 {
		t.Fatalf("tools must be disabled, got %v", fake.toolCounts)
	}
	if fake.profiles[0].Model != "test-model" || fake.profiles[0].Temperature != 0 {
		t.Fatalf("profile not seeded as configured: %+v", fake.profiles[0])
	}
	if !strings.Contains(fake.instructions[0], "指令優先序與衝突裁決") {
		t.Fatalf("default persona instruction missing: %q", fake.instructions[0])
	}

	// Second prompt: same session, history carries turn 1.
	resp2 := b.handlePrompt(context.Background(), "第二題")
	if resp2.Error != "" {
		t.Fatalf("error: %s", resp2.Error)
	}
	if len(fake.histories) != 2 {
		t.Fatalf("expected 2 runs, got %d", len(fake.histories))
	}
	var histText strings.Builder
	for _, m := range fake.histories[1] {
		histText.WriteString(m.Content)
		histText.WriteString("\n")
	}
	if !strings.Contains(histText.String(), "你好") ||
		!strings.Contains(histText.String(), "第二題") {
		t.Fatalf("history does not carry prior turn: %q", histText.String())
	}
}
