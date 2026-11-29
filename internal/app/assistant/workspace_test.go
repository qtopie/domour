package assistant

import (
	"context"
	"testing"

	"github.com/qtopie/domour/ark/session"
	db "github.com/qtopie/domour/internal/infra/db"
)

func TestSessionWorkspacePersistenceAndInheritance(t *testing.T) {
	t.Setenv("DOMOUR_TEST_CLI_ROOTS", t.TempDir())
	ctx := context.Background()
	store := db.NewMemoryStore()
	svc := NewAssistantService(nil, store)

	// 1. SetSessionWorkspace persists workspace onto session.Session
	if err := svc.SetSessionWorkspace(ctx, "s-ws-1", "  /tmp/proj-alpha  "); err != nil {
		t.Fatalf("SetSessionWorkspace failed: %v", err)
	}

	got, err := svc.GetSessionWorkspace(ctx, "s-ws-1")
	if err != nil {
		t.Fatalf("GetSessionWorkspace failed: %v", err)
	}
	if got != "/tmp/proj-alpha" {
		t.Fatalf("expected persisted workspace %q, got %q", "/tmp/proj-alpha", got)
	}

	// 2. Empty request inherits persisted Session.Workspace
	sess, err := svc.GetSession(ctx, "s-ws-1")
	if err != nil {
		t.Fatalf("GetSession failed: %v", err)
	}
	inherited := svc.resolveSessionWorkspace(ctx, "s-ws-1", &sess, "")
	if inherited != "/tmp/proj-alpha" {
		t.Fatalf("expected inherited workspace %q, got %q", "/tmp/proj-alpha", inherited)
	}

	// 3. Explicit new workspace overrides and persists onto SessionStore
	updated := svc.resolveSessionWorkspace(ctx, "s-ws-1", &sess, "/tmp/proj-beta")
	if updated != "/tmp/proj-beta" {
		t.Fatalf("expected updated workspace %q, got %q", "/tmp/proj-beta", updated)
	}
	stored, err := store.GetSession(ctx, "s-ws-1")
	if err != nil {
		t.Fatalf("store.GetSession failed: %v", err)
	}
	if stored.Workspace != "/tmp/proj-beta" {
		t.Fatalf("expected store session.Workspace %q, got %q", "/tmp/proj-beta", stored.Workspace)
	}

	// 4. ensureSessionContext updates RequestMetadata.Workspace cleanly
	wsCtx := ensureSessionContext(ctx, "s-ws-1", "")
	sessObj := session.Session{ID: "s-ws-1", Workspace: "/tmp/proj-beta"}
	resolved := svc.resolveSessionWorkspace(wsCtx, "s-ws-1", &sessObj, "")
	if resolved != "/tmp/proj-beta" {
		t.Fatalf("expected resolved workspace %q, got %q", "/tmp/proj-beta", resolved)
	}
}
