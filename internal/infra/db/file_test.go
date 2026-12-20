package db

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/qtopie/domour/ark/session"
)

func TestFileStore_CRUDAndPersistence(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ctx := context.Background()

	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore error = %v", err)
	}

	const sessID = "../weird:session/id"
	if err := store.AppendHistory(ctx, sessID, session.Message{Role: "user", Content: "hello"}); err != nil {
		t.Fatalf("AppendHistory error = %v", err)
	}
	if err := store.AppendHistory(ctx, sessID, session.Message{Role: "assistant", Content: "world"}); err != nil {
		t.Fatalf("AppendHistory error = %v", err)
	}

	// Re-open from disk to verify persistence across restarts.
	reopened, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("reopen NewFileStore error = %v", err)
	}
	history, err := reopened.GetHistory(ctx, sessID)
	if err != nil {
		t.Fatalf("GetHistory error = %v", err)
	}
	if len(history) != 2 || history[0].Seq != 1 || history[1].Seq != 2 {
		t.Fatalf("unexpected history: %+v", history)
	}

	list, err := reopened.ListSessions(ctx)
	if err != nil {
		t.Fatalf("ListSessions error = %v", err)
	}
	if len(list) != 1 || list[0].ID != sessID {
		t.Fatalf("unexpected sessions list: %+v", list)
	}
}

func TestFileStore_TTLExpirationAndCorruptSkipped(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ctx := context.Background()

	// Write a corrupt JSON file that ListSessions must ignore.
	if err := os.WriteFile(filepath.Join(dir, "corrupt.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}

	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore error = %v", err)
	}
	store.ttl = 25 * time.Millisecond

	if err := store.SaveSession(ctx, session.Session{ID: "expiring"}); err != nil {
		t.Fatalf("SaveSession error = %v", err)
	}
	time.Sleep(40 * time.Millisecond)

	sess, err := store.GetSession(ctx, "expiring")
	if err != nil {
		t.Fatalf("GetSession error = %v", err)
	}
	if len(sess.History) != 0 {
		t.Fatalf("expected expired session to return empty, got %+v", sess)
	}

	list, err := store.ListSessions(ctx)
	if err != nil {
		t.Fatalf("ListSessions error = %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("expected 0 sessions after expiry and corrupt skip, got %+v", list)
	}
}

func TestFileStore_ConcurrentAppendHistory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ctx := context.Background()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore error = %v", err)
	}

	const workers = 8
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			if err := store.AppendHistory(ctx, "shared", session.Message{Role: "user", Content: "msg"}); err != nil {
				t.Errorf("worker %d AppendHistory error = %v", idx, err)
			}
		}(i)
	}
	wg.Wait()

	history, err := store.GetHistory(ctx, "shared")
	if err != nil {
		t.Fatalf("GetHistory error = %v", err)
	}
	if len(history) != workers {
		t.Fatalf("len(history) = %d, want %d", len(history), workers)
	}
}
