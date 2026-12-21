package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"tgagent/internal/core"
	"tgagent/internal/store"
)

func TestValidateToolArgs(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	d := &Deps{Store: st}
	tc := core.ToolContext{AccountID: "acct1", Initiator: "operator", FullAccess: true, RunID: "run-val"}

	spec := Spec{
		Name:     "demo_tool",
		Category: CatChat,
		ReadOnly: true,
		Schema:   objSchema(`"query":`+strProp("q")+`,"limit":`+intProp("l"), "query"),
		Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
			return "ran:" + argStr(args, "query"), nil
		},
	}

	// 1. Truncated / malformed JSON
	if _, err := Execute(context.Background(), d, tc, spec, json.RawMessage(`{"query": "abc`)); err == nil || !strings.Contains(err.Error(), "InputValidationError:") {
		t.Fatalf("expected InputValidationError for truncated JSON, got %v", err)
	}

	// 2. Non-object JSON (array, string, null)
	for _, bad := range []string{`[1,2]`, `"hello"`, `null`, `123`} {
		if _, err := Execute(context.Background(), d, tc, spec, json.RawMessage(bad)); err == nil || !strings.Contains(err.Error(), "InputValidationError:") {
			t.Fatalf("expected InputValidationError for %s, got %v", bad, err)
		}
	}

	// 3. Missing required parameter + accepted parameter list hint
	if _, err := Execute(context.Background(), d, tc, spec, json.RawMessage(`{"limit":5}`)); err == nil ||
		!strings.Contains(err.Error(), "InputValidationError:") ||
		!strings.Contains(err.Error(), "query") ||
		!strings.Contains(err.Error(), "Accepted parameters: limit, query") {
		t.Fatalf("expected missing required param error with hint, got %v", err)
	}

	// 4. InvokableRun returns InputValidationError with nil Go error so LLM can retry
	et := &einoTool{spec: spec, d: d, tc: tc}
	out, err := et.InvokableRun(context.Background(), `{"query":`)
	if err != nil {
		t.Fatalf("InvokableRun should return nil Go error on validation failure, got %v", err)
	}
	if !strings.Contains(out, "InputValidationError:") || !strings.Contains(out, "Accepted parameters: limit, query") {
		t.Fatalf("unexpected InvokableRun output: %q", out)
	}

	// 5. Valid JSON succeeds
	out, err = et.InvokableRun(context.Background(), `{"query":"ok"}`)
	if err != nil || out != "ran:ok" {
		t.Fatalf("expected ran:ok, got out=%q err=%v", out, err)
	}

	// 6. Zero-required-param tool accepts empty args ""
	noReq := Spec{
		Name:     "list_stuff",
		Category: CatChat,
		ReadOnly: true,
		Schema:   objSchema(`"limit":`+intProp("l")),
		Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
			return "listed", nil
		},
	}
	if out, err := Execute(context.Background(), d, tc, noReq, nil); err != nil || out != "listed" {
		t.Fatalf("empty args on no-required-params tool failed: out=%q err=%v", out, err)
	}
}
