package supervisor_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qtopie/domour/ark/supervisor"
	"github.com/qtopie/domour/ark/supervisor/providers/antigravity"
)

func TestSpawnSession_SurvivesCancelledRequestContextAndAliasAgy(t *testing.T) {
	tmpDir := t.TempDir()
	binDir := filepath.Join(tmpDir, "bin")
	workDir := filepath.Join(tmpDir, "work")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	markerFile := filepath.Join(workDir, "spawned_done.txt")
	fakeAgy := filepath.Join(binDir, "agy")
	script := "#!/bin/sh\nsleep 0.15\necho \"$*\" > \"" + markerFile + "\"\n"
	if err := os.WriteFile(fakeAgy, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	sup, err := supervisor.New(supervisor.Config{
		SocketPath: filepath.Join(tmpDir, "sup.sock"),
	})
	if err != nil {
		t.Fatalf("supervisor.New failed: %v", err)
	}
	if err := sup.RegisterProvider(antigravity.NewProvider()); err != nil {
		t.Fatalf("RegisterProvider failed: %v", err)
	}

	reqCtx, cancel := context.WithCancel(context.Background())
	res, err := sup.SpawnSession(reqCtx, supervisor.SpawnRequest{
		Provider:  "agy", // alias must resolve to antigravity
		Prompt:    "fix pomodoro timer",
		Workspace: workDir,
		Model:     "gemini-4-hydrogen-low",
		PreferCLI: true,
	})
	// Immediately cancel the RPC/tool context after SpawnSession returns!
	cancel()

	if err != nil {
		t.Fatalf("SpawnSession failed: %v", err)
	}
	if res.Mode != "cli_spawn" || res.PID <= 0 {
		t.Fatalf("expected cli_spawn with valid PID, got %+v", res)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if raw, err := os.ReadFile(markerFile); err == nil {
			content := string(raw)
			if !strings.Contains(content, "gemini-4-hydrogen-low") {
				t.Fatalf("expected model flag in spawned args, got: %s", content)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("background agy process did not complete after request ctx cancellation (marker missing)")
}
