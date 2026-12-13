//go:build windows

package tool

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestWindowsCommand_HideWindowAndCreateNoWindow(t *testing.T) {
	cmd := exec.Command("cmd", "/C", "echo ok")
	configureCommandProcessGroup(cmd)
	if cmd.SysProcAttr == nil {
		t.Fatal("expected SysProcAttr to be configured on Windows")
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Fatal("expected HideWindow=true on Windows")
	}
	if cmd.SysProcAttr.CreationFlags&createNoWindow == 0 {
		t.Fatalf("expected CREATE_NO_WINDOW (0x%x) in CreationFlags, got 0x%x", createNoWindow, cmd.SysProcAttr.CreationFlags)
	}
}

func TestWindowsCLITool_RunAndWatchdogTimeout(t *testing.T) {
	manager := NewManager(WithCleanupInterval(0))
	defer manager.Close()

	if err := manager.Register(NewShellTool("run_command", "shell")); err != nil {
		t.Fatalf("register run_command: %v", err)
	}

	// 1. Basic command + stdin via cmd /C / more or findstr
	res, err := manager.Execute(context.Background(), Command{
		Action: "run_command",
		Input: map[string]interface{}{
			"command": "echo win-cli-ok",
			"timeout": 5,
		},
	})
	if err != nil {
		t.Fatalf("run_command failed: %v", err)
	}
	if !strings.Contains(res.Observation, "win-cli-ok") {
		t.Fatalf("expected 'win-cli-ok', got %q", res.Observation)
	}

	// 2. Stalled command triggers idle_timeout and kills process tree
	shellSpec := NewShellTool("sh_win_test", "shell test")
	rt, err := shellSpec.Load(context.Background())
	if err != nil {
		t.Fatalf("load shell tool: %v", err)
	}
	defer rt.Close(context.Background())

	stallCtx := WithCLIWatchdogTimeouts(context.Background(), 300*time.Millisecond, 5*time.Second)
	_, err = rt.Invoke(stallCtx, Command{
		ID:     "win-stall-1",
		Action: "sh_win_test",
		Input: map[string]interface{}{
			"command": "echo win-partial & ping -n 10 127.0.0.1 >nul",
		},
	})
	var wErr *WatchdogTimeoutError
	if !errors.As(err, &wErr) {
		t.Fatalf("expected WatchdogTimeoutError, got %T: %v", err, err)
	}
	if wErr.Reason != "idle_timeout" {
		t.Fatalf("expected idle_timeout, got %q", wErr.Reason)
	}
	if !strings.Contains(wErr.PartialOutput, "win-partial") {
		t.Fatalf("expected partial output to contain 'win-partial', got %q", wErr.PartialOutput)
	}
}
