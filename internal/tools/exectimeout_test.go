package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestToolExecTimeoutCaps(t *testing.T) {
	if got := toolExecTimeout("web_fetch"); got != 90*time.Second {
		t.Fatalf("default cap = %s", got)
	}
	if got := toolExecTimeout("bash"); got != 120*time.Second {
		t.Fatalf("bash cap = %s", got)
	}
	if got := toolExecTimeout("cursor_task"); got < 30*time.Minute {
		t.Fatalf("cursor_task cap too small: %s", got)
	}
	if got := toolExecTimeout("ask_person"); got < 1800*time.Second {
		t.Fatalf("ask_person cap too small: %s", got)
	}
	if got := toolExecTimeout("call_tool"); got != 0 {
		t.Fatalf("call_tool should not be capped itself: %s", got)
	}
}

func TestToolTimeoutReturnsModelReadableError(t *testing.T) {
	old := defaultToolExecTimeoutForTest
	defaultToolExecTimeoutForTest = 100 * time.Millisecond
	defer func() { defaultToolExecTimeoutForTest = old }()
	start := time.Now()
	out, err := runWithToolTimeout(context.Background(), "web_fetch", func(ctx context.Context) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	})
	if err != nil {
		t.Fatalf("timeout must be a tool result, got err %v", err)
	}
	if !strings.Contains(out, "timed out") {
		t.Fatalf("missing timeout message: %q", out)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("timeout not enforced promptly")
	}

	// A tool that ignores cancellation still returns at the cap.
	release := make(chan struct{})
	defer close(release)
	start = time.Now()
	out, err = runWithToolTimeout(context.Background(), "web_fetch", func(context.Context) (string, error) {
		<-release
		return "late", nil
	})
	if err != nil || !strings.Contains(out, "timed out") || time.Since(start) > 2*time.Second {
		t.Fatalf("stuck tool: out=%q err=%v elapsed=%s", out, err, time.Since(start))
	}

	// Parent cancellation keeps abort semantics.
	pctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = runWithToolTimeout(pctx, "web_fetch", func(ctx context.Context) (string, error) {
		return "", ctx.Err()
	})
	if err == nil {
		t.Fatalf("parent cancellation should propagate")
	}
}

func TestBashTimeoutSecondsHardCapped(t *testing.T) {
	if bashToolExecTimeout != 120*time.Second {
		t.Fatalf("bash cap = %s", bashToolExecTimeout)
	}
	_ = json.RawMessage(nil)
}
