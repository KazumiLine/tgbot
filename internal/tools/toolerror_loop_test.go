package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"

	"tgagent/internal/agent"
	"tgagent/internal/core"
	"tgagent/internal/store"
)

func writeToolCall(w http.ResponseWriter, id, name, args string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": "1", "object": "chat.completion", "created": 1, "model": "fake",
		"choices": []any{map[string]any{"index": 0, "finish_reason": "tool_calls",
			"message": map[string]any{"role": "assistant", "content": "",
				"tool_calls": []any{map[string]any{"id": id, "type": "function",
					"function": map[string]any{"name": name, "arguments": args}}}}}},
		"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
	})
}

func writeFinal(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": "2", "object": "chat.completion", "created": 1, "model": "fake",
		"choices": []any{map[string]any{"index": 0, "finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": text}}},
		"usage": map[string]any{"prompt_tokens": 20, "completion_tokens": 5, "total_tokens": 25},
	})
}

func findInvokable(t *testing.T, tools []tool.BaseTool, name string) tool.InvokableTool {
	for _, bt := range tools {
		info, err := bt.Info(context.Background())
		if err == nil && info.Name == name {
			it, ok := bt.(tool.InvokableTool)
			if !ok {
				t.Fatalf("%s is not invokable", name)
			}
			return it
		}
	}
	t.Fatalf("tool %s not loaded", name)
	return nil
}

// A failing bash (psql: column created_at does not exist, exit 1) must be
// fed back to the LLM as a tool result so the agent loop continues and
// answers, while audit_logs still records the failure as status='error'.
func TestAgentLoopContinuesAfterToolFailure(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	d := &Deps{Store: st, Workspace: t.TempDir(), ToolThreshold: 100000}
	tc := core.ToolContext{AccountID: "acct1", Initiator: "operator", FullAccess: true, RunID: "run1"}
	toolList := BuildToolsForQuery(d, tc, "bash")

	var mu sync.Mutex
	var bodies []string
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		mu.Lock()
		calls++
		n := calls
		bodies = append(bodies, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch n {
		case 1:
			writeToolCall(w, "call1", "bash", `{"command":"echo 'ERROR:  column created_at does not exist' >&2; exit 1"}`)
		case 2:
			writeToolCall(w, "call2", "bash", `{"command":"echo fixed-ok"}`)
		default:
			writeFinal(w, "查好了，最近的局數正常")
		}
	}))
	defer srv.Close()

	runner := &agent.Runner{}
	res, err := runner.Run(context.Background(), "acct1",
		agent.Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "test"},
		"you are helpful", []*schema.Message{schema.UserMessage("查一下 game_rounds")}, toolList, 10)
	if err != nil {
		t.Fatalf("agent run aborted on tool failure: %v", err)
	}
	if !strings.Contains(res.Text, "查好了") {
		t.Fatalf("final text=%q calls=%d", res.Text, calls)
	}
	if calls != 3 {
		t.Fatalf("expected 3 model calls, got %d", calls)
	}
	second := bodies[1]
	if !strings.Contains(second, "column created_at does not exist") || !strings.Contains(second, "[tool error: exit: exit status 1]") {
		t.Fatalf("second model call did not receive tool output + error: %s", second)
	}
	if !strings.Contains(bodies[2], "fixed-ok") {
		t.Fatalf("third model call missing retry result: %s", bodies[2])
	}

	rows, err := st.DB().Query(`SELECT status, result, error FROM audit_logs WHERE tool='bash' ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var statuses, errs, results []string
	for rows.Next() {
		var s, r, e string
		if err := rows.Scan(&s, &r, &e); err != nil {
			t.Fatal(err)
		}
		statuses = append(statuses, s)
		results = append(results, r)
		errs = append(errs, e)
	}
	if len(statuses) != 2 || statuses[0] != "error" || statuses[1] != "done" {
		t.Fatalf("audit statuses=%v", statuses)
	}
	if !strings.Contains(errs[0], "exit status 1") || !strings.Contains(results[0], "column created_at does not exist") {
		t.Fatalf("audit error=%q result=%q", errs[0], results[0])
	}

	// Direct gateway callers still observe the Go error.
	var spec Spec
	for _, s := range Catalog() {
		if s.Name == "bash" {
			spec = s
		}
	}
	if _, err := Execute(context.Background(), d, tc, spec, json.RawMessage(`{"command":"exit 3"}`)); err == nil {
		t.Fatal("Execute should still return the tool error to direct callers")
	}
}

func TestToolErrorConversionAndCancellation(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	d := &Deps{Store: st, Workspace: t.TempDir(), ToolThreshold: 100000}
	tc := core.ToolContext{AccountID: "acct1", Initiator: "operator", FullAccess: true, RunID: "run2"}
	bash := findInvokable(t, BuildToolsForQuery(d, tc, "bash"), "bash")

	out, err := bash.InvokableRun(context.Background(), `{"command":"echo boom >&2; exit 1"}`)
	if err != nil {
		t.Fatalf("recoverable error leaked to Eino: %v", err)
	}
	if !strings.Contains(out, "boom") || !strings.Contains(out, "[tool error: exit: exit status 1]") {
		t.Fatalf("out=%q", out)
	}

	// Permission rejection is also fed back instead of aborting.
	// bash is not even offered to non-full-access members, so invoke the
	// gateway wrapper directly with a member context.
	memberTC := core.ToolContext{AccountID: "acct1", Initiator: "member", FullAccess: false, RunID: "run3"}
	var bashSpec Spec
	for _, sp := range Catalog() {
		if sp.Name == "bash" {
			bashSpec = sp
		}
	}
	bashMember := tool.InvokableTool(&einoTool{spec: bashSpec, d: d, tc: memberTC})
	if out, err := bashMember.InvokableRun(context.Background(), `{"command":"echo hi"}`); err != nil || !strings.Contains(out, "[tool error:") {
		t.Fatalf("permission error: out=%q err=%v", out, err)
	}

	// Cancelled context still propagates the Go error.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := bash.InvokableRun(cctx, `{"command":"sleep 5"}`); err == nil {
		t.Fatal("cancelled context should still return an error")
	}
	// Tool's own internal timeout/cancel while parent ctx is alive must NOT abort the whole run.
	if toolErrorAbortsRun(context.Background(), fmt.Errorf("wrap: %w", context.DeadlineExceeded)) {
		t.Fatal("tool-internal deadline exceeded must not abort run when parent ctx is alive")
	}
	if toolErrorAbortsRun(context.Background(), fmt.Errorf("wrap: %w", context.Canceled)) {
		t.Fatal("tool-internal cancel must not abort run when parent ctx is alive")
	}
	if out, err := toolResultForModel(context.Background(), "", context.DeadlineExceeded); err != nil || !strings.Contains(out, "context deadline exceeded") {
		t.Fatalf("toolResultForModel on internal timeout: out=%q err=%v", out, err)
	}
	if res, err := toolMultiResultForModel(context.Background(), nil, context.DeadlineExceeded); err != nil || res == nil || !strings.Contains(summarizeToolResult(res), "context deadline exceeded") {
		t.Fatalf("toolMultiResultForModel on internal timeout: res=%v err=%v", res, err)
	}
	// Parent context deadline exceeded MUST abort the run.
	dctx, dcancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer dcancel()
	if !toolErrorAbortsRun(dctx, context.DeadlineExceeded) {
		t.Fatal("parent deadline exceeded must abort run")
	}
	if toolErrorAbortsRun(context.Background(), errors.New("exit status 1")) {
		t.Fatal("plain tool error must not abort")
	}
}

// End-to-end: cancelling the run while a tool executes aborts the run.
func TestAgentLoopAbortsOnContextCancel(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	d := &Deps{Store: st, Workspace: t.TempDir(), ToolThreshold: 100000}
	tc := core.ToolContext{AccountID: "acct1", Initiator: "operator", FullAccess: true, RunID: "run4"}
	toolList := BuildToolsForQuery(d, tc, "bash")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeToolCall(w, "call1", "bash", `{"command":"sleep 5"}`)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	runner := &agent.Runner{}
	res, err := runner.Run(ctx, "acct1",
		agent.Profile{Provider: "openai", BaseURL: srv.URL + "/v1", Model: "fake", APIKey: "test"},
		"you are helpful", []*schema.Message{schema.UserMessage("sleep")}, toolList, 10)
	if err == nil {
		t.Fatalf("cancelled run should abort, got result %+v", res)
	}
}
