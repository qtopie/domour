//go:build windows

package supervisor

import "os/exec"

// DetachProcessGroup is a no-op on Windows.
func DetachProcessGroup(cmd *exec.Cmd) {}
