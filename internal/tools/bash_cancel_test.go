package tools

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"tgagent/internal/core"
)

func bashSpec(t *testing.T) Spec {
	t.Helper()
	for _, s := range Catalog() {
		if s.Name == "bash" {
			return s
		}
	}
	t.Fatal("bash spec not found")
	return Spec{}
}

func TestBashCancelKillsPipelineQuickly(t *testing.T) {
	spec := bashSpec(t)
	tc := core.ToolContext{AccountID: "a", Initiator: "operator", FullAccess: true, RunID: "cancel-test"}
	for _, cmd := range []string{"sleep 20 | cat", "sleep 20", "sleep 20 | cat | cat"} {
		ctx, cancel := context.WithCancel(context.Background())
		go func() { time.Sleep(300 * time.Millisecond); cancel() }()
		args, _ := json.Marshal(map[string]any{"command": cmd})
		start := time.Now()
		_, _ = Execute(ctx, &Deps{}, tc, spec, json.RawMessage(args))
		if el := time.Since(start); el > 2*time.Second {
			t.Fatalf("%q: cancel took %v, want < 2s", cmd, el)
		}
		cancel()
	}
}
