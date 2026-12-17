//go:build unix

package agent

import (
	"os/exec"
	"syscall"
)

// configureProcessGroup puts the agent CLI in its own process group so context
// cancellation terminates any child tools it spawned.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
