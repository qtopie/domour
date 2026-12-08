package antigravity

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/qtopie/domour/ark/supervisor"
)

func TestResolveSpawnedSessionID_IgnoresStaleSameWorkspace(t *testing.T) {
	brainRoot := t.TempDir()
	staleID := "44132daf-1279-4ca7-9b2d-c332f698648c"
	staleDir := filepath.Join(brainRoot, staleID)
	if err := os.MkdirAll(staleDir, 0755); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-6 * time.Hour)
	if err := os.Chtimes(staleDir, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	preExisting := snapshotBrainDirIDs([]string{brainRoot})
	spawnStart := time.Now()

	got := resolveSpawnedSessionIDWithDeps(
		context.Background(),
		12345,
		spawnStart,
		preExisting,
		nil,
		80*time.Millisecond,
		spawnResolveDeps{
			brainDirs:    []string{brainRoot},
			pollInterval: 15 * time.Millisecond,
			isDescendant: func(pid, ancestorPID int) bool { return false },
			discoverSessions: func() ([]*ActiveSessionInfo, error) {
				return []*ActiveSessionInfo{
					{
						Process: &supervisor.AgentProcess{
							ID:        staleID,
							PID:       99999,
							Workspace: "/tmp/shared-workspace",
						},
					},
				}, nil
			},
		},
	)
	if got != "" {
		t.Fatalf("expected empty session ID when only stale session exists in same workspace, got %q", got)
	}
}

func TestResolveSpawnedSessionID_PrefersDescendantPIDOverNewerOther(t *testing.T) {
	brainRoot := t.TempDir()
	preExisting := snapshotBrainDirIDs([]string{brainRoot})
	spawnStart := time.Now()

	targetID := "bbbbbbbb-0000-0000-0000-000000000002"
	otherID := "aaaaaaaa-0000-0000-0000-000000000001"
	if err := os.MkdirAll(filepath.Join(brainRoot, targetID), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(brainRoot, otherID), 0755); err != nil {
		t.Fatal(err)
	}
	newer := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(filepath.Join(brainRoot, otherID), newer, newer)

	got := resolveSpawnedSessionIDWithDeps(
		context.Background(),
		5000,
		spawnStart,
		preExisting,
		nil,
		200*time.Millisecond,
		spawnResolveDeps{
			brainDirs:    []string{brainRoot},
			pollInterval: 15 * time.Millisecond,
			isDescendant: func(pid, ancestorPID int) bool {
				return ancestorPID == 5000 && pid == 5001
			},
			discoverSessions: func() ([]*ActiveSessionInfo, error) {
				return []*ActiveSessionInfo{
					{Process: &supervisor.AgentProcess{ID: otherID, PID: 9999}},
					{Process: &supervisor.AgentProcess{ID: targetID, PID: 5001}},
				}, nil
			},
		},
	)
	if got != targetID {
		t.Fatalf("expected descendant-owned session %q, got %q", targetID, got)
	}
}

func TestResolveSpawnedSessionID_NewBrainDirAppearsLate(t *testing.T) {
	brainRoot := t.TempDir()
	staleID := "44132daf-1279-4ca7-9b2d-c332f698648c"
	staleDir := filepath.Join(brainRoot, staleID)
	if err := os.MkdirAll(staleDir, 0755); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-6 * time.Hour)
	if err := os.Chtimes(staleDir, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	preExisting := snapshotBrainDirIDs([]string{brainRoot})
	spawnStart := time.Now()
	newID := "2e18c387-7665-4059-87e5-31be258e0240"

	go func() {
		time.Sleep(50 * time.Millisecond)
		_ = os.MkdirAll(filepath.Join(brainRoot, newID), 0755)
	}()

	got := resolveSpawnedSessionIDWithDeps(
		context.Background(),
		12345,
		spawnStart,
		preExisting,
		nil,
		500*time.Millisecond,
		spawnResolveDeps{
			brainDirs:        []string{brainRoot},
			pollInterval:     15 * time.Millisecond,
			isDescendant:     func(pid, ancestorPID int) bool { return false },
			discoverSessions: func() ([]*ActiveSessionInfo, error) { return nil, nil },
		},
	)
	if got != newID {
		t.Fatalf("expected late-appearing brain dir %q, got %q", newID, got)
	}
}

func TestResolveSpawnedSessionID_ExitsEarlyWhenProcessDies(t *testing.T) {
	brainRoot := t.TempDir()
	preExisting := snapshotBrainDirIDs([]string{brainRoot})
	spawnStart := time.Now()

	doneCh := make(chan struct{})
	go func() {
		time.Sleep(30 * time.Millisecond)
		close(doneCh)
	}()

	start := time.Now()
	got := resolveSpawnedSessionIDWithDeps(
		context.Background(),
		12345,
		spawnStart,
		preExisting,
		doneCh,
		5*time.Second,
		spawnResolveDeps{
			brainDirs:        []string{brainRoot},
			pollInterval:     20 * time.Millisecond,
			isDescendant:     func(pid, ancestorPID int) bool { return false },
			discoverSessions: func() ([]*ActiveSessionInfo, error) { return nil, nil },
		},
	)
	elapsed := time.Since(start)
	if got != "" {
		t.Fatalf("expected empty session ID when process exits early, got %q", got)
	}
	if elapsed >= 1*time.Second {
		t.Fatalf("expected early exit in <1s when process dies, took %v", elapsed)
	}
}
