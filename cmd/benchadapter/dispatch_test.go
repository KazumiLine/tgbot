package main

// Audit M20/M2: dispatch bench mode end-to-end with a fake model —
// foreground dispatch_task -> background subagent completes ->
// handoff relayed, registry drained, per-path measures recorded.
// No real API is touched.

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/tool"

	"tgagent/internal/agent"
)

// dispatchFakeRunner plays three roles by deterministic markers:
// foreground (dispatches once, acks), subagent (context pack,
// answers), report (handoff notice, relays).
type dispatchFakeRunner struct {
	dispatched bool
}

func (f *dispatchFakeRunner) Run(ctx context.Context, _ string, _ agent.Profile,
	instruction string, history []*agent.Message, toolList []agent.Tool,
	_ int) (*agent.Result, error) {
	var hist strings.Builder
	for _, m := range history {
		hist.WriteString(m.Content)
		hist.WriteByte('\n')
	}
	h := hist.String()
	switch {
	case strings.Contains(h, "[Background subagent"):
		return &agent.Result{Text: "背景查完了：P-101 keyboard 1290 元", Usage: agent.Usage{Prompt: 100, Completion: 10}}, nil
	case strings.Contains(h, "任務簡報"):
		return &agent.Result{Text: "P-101 keyboard，價格 1290，庫存 14", Usage: agent.Usage{Prompt: 200, Completion: 20}}, nil
	default:
		if !f.dispatched {
			f.dispatched = true
			for _, tl := range toolList {
				info, err := tl.Info(ctx)
				if err != nil || info.Name != "dispatch_task" {
					continue
				}
				inv, ok := tl.(tool.InvokableTool)
				if !ok {
					return &agent.Result{Text: "dispatch_task not invokable"}, nil
				}
				out, err := inv.InvokableRun(ctx, `{"goal":"查 P-101 的價格與庫存","done_criteria":"回報價格與庫存數字","output_format":"一句話摘要","read_only":true}`)
				if err != nil {
					return &agent.Result{Text: "dispatch failed: " + err.Error()}, nil
				}
				if !strings.Contains(out, "task_id") {
					return &agent.Result{Text: "dispatch ack missing task_id: " + out}, nil
				}
				return &agent.Result{Text: "收到，我開背景任務查，做完跟你說。", Usage: agent.Usage{Prompt: 300, Completion: 15}}, nil
			}
			return &agent.Result{Text: "dispatch_task tool not offered"}, nil
		}
		return &agent.Result{Text: "直接回答", Usage: agent.Usage{Prompt: 50, Completion: 5}}, nil
	}
}

func (f *dispatchFakeRunner) Generate(context.Context, string, agent.Profile, string, string) (string, error) {
	return "{}", nil
}

func TestBenchDispatchModeDrainsAndMeasures(t *testing.T) {
	b, err := newBench(benchConfig{
		BaseURL: "http://localhost.invalid/v1", APIKey: "test-key",
		Model: "test-model", Temperature: 0, MaxTokens: 1024,
		DataDir: t.TempDir(), Dispatch: true,
	}, &dispatchFakeRunner{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.cleanup()

	resp := b.handlePrompt(context.Background(), "背景查 P-101 的價格與庫存，做完告訴我")
	if resp.Error != "" {
		t.Fatalf("error: %s", resp.Error)
	}
	// Ack AND handoff relay: scoring measures completion, not ack.
	if !strings.Contains(resp.Text, "開背景任務") {
		t.Errorf("ack missing: %q", resp.Text)
	}
	if !strings.Contains(resp.Text, "背景查完了") {
		t.Errorf("handoff relay missing (drain failed?): %q bubbles=%v", resp.Text, resp.Bubbles)
	}
	if resp.DispatchDrained == nil || !*resp.DispatchDrained {
		t.Fatalf("dispatch not drained: %+v", resp.DispatchTasks)
	}
	if len(resp.DispatchTasks) != 1 {
		t.Fatalf("dispatch_tasks=%+v want 1", resp.DispatchTasks)
	}
	task := resp.DispatchTasks[0]
	if task.Status != "done" || !task.Delivered {
		t.Fatalf("task status=%s delivered=%v want done/true", task.Status, task.Delivered)
	}
	if !strings.Contains(task.ResultSummary, "1290") {
		t.Errorf("result summary missing price: %q", task.ResultSummary)
	}
	// tool_log shows the dispatch call.
	foundDispatch := false
	for _, e := range resp.ToolLog {
		if e.Tool == "dispatch_task" {
			foundDispatch = true
		}
	}
	if !foundDispatch {
		t.Errorf("tool_log missing dispatch_task: %+v", resp.ToolLog)
	}
	// Per-path measures: subagent + report + heartbeat_idle(0).
	if resp.PathMeasures == nil {
		t.Fatal("path_measures missing in dispatch mode")
	}
	sub := resp.PathMeasures["subagent"]
	if sub == nil || sub.Calls != 1 || sub.FirstEstInputTokens <= 0 {
		t.Fatalf("subagent measure=%+v", sub)
	}
	rep := resp.PathMeasures["report"]
	if rep == nil || rep.Calls != 1 {
		t.Fatalf("report measure=%+v", rep)
	}
	hb := resp.PathMeasures["heartbeat_idle"]
	if hb == nil || hb.Calls != 0 {
		t.Fatalf("heartbeat_idle measure=%+v want calls=0", hb)
	}
	t.Logf("measures: foreground/direct=%+v subagent first_est=%d report est=%d",
		resp.PathMeasures["foreground_dispatch"], sub.FirstEstInputTokens, rep.EstInputTokens)
}

// Default mode unchanged: no dispatch fields, no measures unless
// BENCH_MEASURE.
func TestBenchDefaultModeUnchangedFields(t *testing.T) {
	b, err := newBench(benchConfig{
		BaseURL: "http://localhost.invalid/v1", APIKey: "test-key",
		Model: "test-model", Temperature: 0, MaxTokens: 1024,
		DataDir: t.TempDir(),
	}, &fakeRunner{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.cleanup()
	resp := b.handlePrompt(context.Background(), "你好")
	if resp.DispatchTasks != nil || resp.DispatchDrained != nil || resp.PathMeasures != nil {
		t.Fatalf("default mode gained dispatch/measure fields: %+v", resp)
	}
}
