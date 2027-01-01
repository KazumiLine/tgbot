package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"tgagent/internal/core"
)

const maxSubagentDepth = 2 // dispatcher guard: depth ≤2 (§6.1)

func subagentSpecs() []Spec {
	return []Spec{
		{
			Name:     "run_subagent",
			Category: CatChat,
			Desc:     "Spawn a non-blocking background subagent to investigate or execute a scoped task concurrently. Returns a job_id immediately; completed results are automatically injected back into this chat.",
			Schema: objSchema(
				`"task":`+strProp("Clear, self-contained task description for the background subagent")+
					`,"expected":`+strProp("Expected output format or deliverable")+
					`,"read_only":`+boolProp("If true, restrict subagent to read-only tools (always true when parent run is read-only)")+
					`,"tool_allowlist":{"type":"array","items":{"type":"string"},"description":"optional explicit tool allowlist; without it the subagent gets a default minimal set (no wallet/browser/cursor/tg_send), even when inheriting full access"}`,
				"task",
			),
			Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
				if d.SpawnSubagent == nil {
					return "", fmt.Errorf("run_subagent unavailable in this runtime")
				}
				if d.HandoffDepth >= maxSubagentDepth {
					return "", fmt.Errorf("run_subagent refused: maximum nesting depth (%d) reached", maxSubagentDepth)
				}
				task := strings.TrimSpace(argStr(args, "task"))
				if task == "" {
					return "", fmt.Errorf("InputValidationError: tool \"run_subagent\" requires non-empty \"task\"")
				}
				expected := strings.TrimSpace(argStr(args, "expected"))
				readOnly := argBool(args, "read_only") || tc.ReadOnly
				return d.SpawnSubagent(ctx, tc, task, expected, readOnly, argStrSlice(args, "tool_allowlist"))
			},
		},
	}
}
