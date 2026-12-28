package pipeline

import (
	"context"
	"testing"
	"time"
)

func TestApprovedSudoCancelKillsPipelineQuickly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	start := time.Now()
	_, _ = runApprovedSudo(ctx, "sleep 20 | cat")
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("cancel took %v, want < 2s", el)
	}
}
