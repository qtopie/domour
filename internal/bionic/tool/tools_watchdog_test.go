//go:build !windows

package tool

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCLITool_IdleProgressResetAndGroupKill(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process-group test")
	}

	tmpDir := t.TempDir()
	pidFile := filepath.Join(tmpDir, "grandchild.pid")

	// 1. Verify active output resets ToolIdleTimeout so a long-running streaming command completes
	// even when total duration > ToolIdleTimeout.
	shellSpec := NewShellTool("sh_test", "shell test")
	rt, err := shellSpec.Load(context.Background())
	if err != nil {
		t.Fatalf("load shell tool: %v", err)
	}
	defer rt.Close(context.Background())

	activeCtx := WithCLIWatchdogTimeouts(context.Background(), 200*time.Millisecond, 3*time.Second)
	res, err := rt.Invoke(activeCtx, Command{
		ID:     "active-1",
		Action: "sh_test",
		Input: map[string]interface{}{
			"command": "echo tick1; sleep 0.1; echo tick2; sleep 0.1; echo tick3; sleep 0.1; echo done",
		},
	})
	if err != nil {
		t.Fatalf("expected streaming command to succeed without idle kill, got: %v", err)
	}
	if !strings.Contains(res.Observation, "done") {
		t.Fatalf("expected observation to contain done, got: %q", res.Observation)
	}

	// 2. Verify silent stall triggers idle_timeout, captures partial output, and kills grandchild process group.
	stallCtx := WithCLIWatchdogTimeouts(context.Background(), 220*time.Millisecond, 5*time.Second)
	script := fmt.Sprintf("sleep 30 & echo $! > %s; echo partial-line; wait", pidFile)
	_, err = rt.Invoke(stallCtx, Command{
		ID:     "stall-1",
		Action: "sh_test",
		Input: map[string]interface{}{
			"command": script,
		},
	})
	if err == nil {
		t.Fatal("expected idle timeout error for stalled command")
	}

	var wErr *WatchdogTimeoutError
	if !errors.As(err, &wErr) {
		t.Fatalf("expected WatchdogTimeoutError, got %T: %v", err, err)
	}
	if wErr.Reason != "idle_timeout" {
		t.Fatalf("expected reason idle_timeout, got %q", wErr.Reason)
	}
	if !strings.Contains(wErr.PartialOutput, "partial-line") {
		t.Fatalf("expected partial output to contain 'partial-line', got %q", wErr.PartialOutput)
	}

	// Confirm the grandchild process was terminated with the process group.
	pidBytes, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatalf("read grandchild pid file: %v", readErr)
	}
	grandPID, convErr := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if convErr != nil || grandPID <= 0 {
		t.Fatalf("invalid grandchild pid %q: %v", string(pidBytes), convErr)
	}

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if sigErr := syscall.Kill(grandPID, 0); sigErr != nil {
			return // grandchild is gone
		}
		time.Sleep(25 * time.Millisecond)
	}
	_ = syscall.Kill(grandPID, syscall.SIGKILL)
	t.Fatalf("grandchild pid %d survived process group kill", grandPID)
}

func TestAgenticCLI_ReusesWatchdog(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process-group test")
	}

	tmpDir := t.TempDir()
	fakeBin := filepath.Join(tmpDir, "fake-cli.sh")
	script := "#!/bin/sh\necho cli-start\nsleep 10\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0755); err != nil {
		t.Fatalf("write fake cli: %v", err)
	}

	rt := cliToolRuntime{
		builder: func(context.Context, Command) (CLIInvocation, error) {
			return CLIInvocation{
				Command: fakeBin,
				Dir:     tmpDir,
			}, nil
		},
	}

	ctx := WithCLIWatchdogTimeouts(context.Background(), 150*time.Millisecond, 2*time.Second)
	_, err := rt.Invoke(ctx, Command{
		ID:     "agentic-stall",
		Action: "run_agentic_cli",
	})
	var wErr *WatchdogTimeoutError
	if !errors.As(err, &wErr) {
		t.Fatalf("expected WatchdogTimeoutError, got %T: %v", err, err)
	}
	if !strings.Contains(wErr.PartialOutput, "cli-start") {
		t.Fatalf("expected partial output to contain 'cli-start', got %q", wErr.PartialOutput)
	}
}
