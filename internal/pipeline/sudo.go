package pipeline

import (
	"context"
	"os/exec"
	"time"
)

func runApprovedSudo(ctx context.Context, cmd string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(cctx, "bash", "-lc", cmd).CombinedOutput()
	text := string(out)
	if len(text) > 8000 {
		text = text[:8000]
	}
	if text == "" {
		text = "(no output)"
	}
	return text, err
}
