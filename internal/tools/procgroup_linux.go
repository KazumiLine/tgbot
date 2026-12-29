package tools

import (
	"os/exec"
	"syscall"
	"time"
)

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
