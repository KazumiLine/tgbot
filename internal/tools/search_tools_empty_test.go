package tools

import (
	"context"
	"encoding/json"

	"strings"
	"testing"
	"tgagent/internal/core"
)

func TestSearchToolsEmptyResultIsExplicit(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	// Full access, narrowed: bash is loaded as a full-access core tool.
	d := &Deps{Store: st, ToolThreshold: 12}
	names := toolNames(t, d, operatorTC, "hello")
	if !names["bash"] {
		t.Fatalf("bash should be loaded for full access: %v", names)
	}
	out, err := Execute(ctx, d, operatorTC, specByName(t, "search_tools"), json.RawMessage(`{"query":"bash"}`))
	if err != nil || !strings.Contains(out, "Already loaded") || !strings.Contains(out, "bash") {
		t.Fatalf("loaded-tool hint = %q %v", out, err)
	}
	// Member without full access: bash is not visible at all.
	member := core.ToolContext{AccountID: "acct1", Initiator: "member"}
	dm := &Deps{Store: st}
	toolNames(t, dm, member, "")
	out, err = Execute(ctx, dm, member, specByName(t, "search_tools"), json.RawMessage(`{"query":"cursor_task"}`))
	if err != nil || !strings.Contains(out, "NOT available in this run") {
		t.Fatalf("unavailable hint = %q %v", out, err)
	}
	if strings.Contains(out, "already available directly") {
		t.Fatalf("old misleading message still returned: %q", out)
	}
}
