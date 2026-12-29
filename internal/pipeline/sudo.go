package pipeline

import (
	"context"
	"os/exec"
	"syscall"
	"time"
)

func runApprovedSudo(ctx context.Context, cmd string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	c := exec.CommandContext(cctx, "bash", "-lc", cmd)
	killProcessGroupOnCancel(c)
	out, err := c.CombinedOutput()
	text := string(out)
	if len(text) > 8000 {
		text = text[:8000]
	}
	if text == "" {
		text = "(no output)"
	}
	return text, err
}

// killProcessGroupOnCancel makes context cancellation (admin "中止任務",
// run timeout) kill the whole process group, not just the direct bash
// child. With a pipeline such as "grep ... | head", bash's children keep
// the output pipe open after bash dies, so CombinedOutput would block
// until they exit on their own. WaitDelay bounds the wait if anything
// still holds the pipe.
func killProcessGroupOnCancel(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	cmd.WaitDelay = 2 * time.Second
}
