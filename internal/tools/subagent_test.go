package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"tgagent/internal/core"
)

func TestRunSubagentToolBoundaries(t *testing.T) {
	var gotReadOnly bool
	d := &Deps{
		HandoffDepth: 0,
		SpawnSubagent: func(ctx context.Context, tc core.ToolContext, task, expected string, readOnly bool, toolAllowlist []string) (string, error) {
			gotReadOnly = readOnly
			return `{"job_id":"sub_1","status":"running"}`, nil
		},
	}
	spec := specByName(t, "run_subagent")

	// Proactive ReadOnly run cannot invoke run_subagent (respects read-only boundary).
	roTC := core.ToolContext{AccountID: "a1", Initiator: "proactive", ReadOnly: true, RunID: "r1"}
	if _, err := Execute(context.Background(), d, roTC, spec, json.RawMessage(`{"task":"check logs"}`)); err == nil || !strings.Contains(err.Error(), "not read-only") {
		t.Fatalf("expected proactive read-only rejection, got %v", err)
	}

	// Normal run with read_only=true forwards readOnly=true to SpawnSubagent.
	opTC1 := core.ToolContext{AccountID: "a1", Initiator: "operator", FullAccess: true, RunID: "r1b"}
	out, err := Execute(context.Background(), d, opTC1, spec, json.RawMessage(`{"task":"check logs","read_only":true}`))
	if err != nil || !strings.Contains(out, "sub_1") {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if !gotReadOnly {
		t.Fatal("expected read_only=true to propagate to SpawnSubagent")
	}

	// Depth >= 3 is refused.
	dDeep := &Deps{
		HandoffDepth: 3,
		SpawnSubagent: func(ctx context.Context, tc core.ToolContext, task, expected string, readOnly bool, toolAllowlist []string) (string, error) {
			t.Fatal("should not spawn at depth 3")
			return "", nil
		},
	}
	opTC := core.ToolContext{AccountID: "a1", Initiator: "operator", FullAccess: true, RunID: "r2"}
	if _, err := Execute(context.Background(), dDeep, opTC, spec, json.RawMessage(`{"task":"nested"}`)); err == nil || !strings.Contains(err.Error(), "depth") {
		t.Fatalf("expected depth refusal, got %v", err)
	}
}
