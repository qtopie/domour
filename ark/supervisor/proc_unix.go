//go:build !windows

package supervisor

import (
	"os/exec"
	"syscall"
)

// DetachProcessGroup places the child process in its own process group so
// backgrounded CLI spawns survive parent request cancellation.
func DetachProcessGroup(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
