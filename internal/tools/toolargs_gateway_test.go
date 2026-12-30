package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"tgagent/internal/core"
)

// Tagged arguments reaching the production gateway (direct Execute
// callers, call_tool inner calls) are normalized before the tool
// runs: string tags stripped, numeric strings coerced per schema.
func TestExecuteNormalizesTaggedArgs(t *testing.T) {
	var received string
	spec := Spec{
		Name:     "calc_test",
		Category: CatChat,
		Schema: `{"type":"object","properties":{` +
			`"a":{"type":"number"},"key":{"type":"string"}},"required":["a"]}`,
		Run: func(_ context.Context, _ *Deps, _ core.ToolContext, args json.RawMessage) (string, error) {
			received = string(args)
			return "ok", nil
		},
	}
	d := &Deps{Workspace: t.TempDir()}
	tc := core.ToolContext{AccountID: "acct1", Initiator: "operator", FullAccess: true}
	out, err := Execute(context.Background(), d, tc, spec,
		json.RawMessage(`{"a":"<3#abcd1234>","key":"<value#eacf6cf6>project:owner</value#eacf6cf6>"}`))
	if err != nil || out != "ok" {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if !strings.Contains(received, `"a":3`) || !strings.Contains(received, `"key":"project:owner"`) {
		t.Fatalf("tool received unnormalized args: %s", received)
	}

	// Well-formed arguments pass through byte-for-byte.
	received = ""
	if _, err := Execute(context.Background(), d, tc, spec,
		json.RawMessage(`{"a": 2, "key": "C# <3"}`)); err != nil {
		t.Fatal(err)
	}
	if received != `{"a": 2, "key": "C# <3"}` {
		t.Fatalf("well-formed args rewritten: %s", received)
	}
}
