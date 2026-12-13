//go:build !windows

package copilot

import (
	"os/exec"
	"syscall"
)

func configureCopilotProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
