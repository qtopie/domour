package assistant

import (
	"context"
	"testing"

	"github.com/qtopie/domour/ark/session"
	runtimespi "github.com/qtopie/domour/ark/spi/runtime"
	db "github.com/qtopie/domour/internal/infra/db"
)

// [SPEC-SPI-009] Temporary dual-pathway splits must not overwrite Session.ActiveProvider/ActiveModel.
func TestDualPathwayTemporaryRouting_PreservesSessionStickiness(t *testing.T) {
	ctx := context.Background()
	store := db.NewMemoryStore()
	svc := NewAssistantService(nil, store)

	// Seed session "s-sticky-1" with initial stickiness
	if err := store.SaveSession(ctx, session.Session{
		ID:             "s-sticky-1",
		ActiveProvider: "deepseek",
		ActiveModel:    "deepseek-v4-flash",
	}); err != nil {
		t.Fatalf("seed session failed: %v", err)
	}

	// Verify temporary route classification
	tempCases := []runtimespi.RouteDecision{
		{FastPath: true, Mode: "simple"},
		{RequiredTags: []string{"reasoning"}, Mode: "react"},
		{Mode: "planner"},
		{Mode: "react", Meta: map[string]string{"role": "reviewer"}},
	}
	for i, dec := range tempCases {
		if !isTemporaryRouteDecision(dec) {
			t.Errorf("case %d (%+v): expected isTemporaryRouteDecision=true", i, dec)
		}
	}
	if isTemporaryRouteDecision(runtimespi.RouteDecision{TargetCore: runtimespi.CorePrimary, Mode: "react"}) {
		t.Errorf("normal react decision should not be treated as temporary route")
	}

	// Temporary route reply appends history but preserves existing stickiness
	if err := svc.AppendHistoryWithSticky(ctx, "s-sticky-1", "assistant", "fast reply", "llamacpp", "gemma-2-2b", false); err != nil {
		t.Fatalf("AppendHistoryWithSticky(false) failed: %v", err)
	}

	sess, err := store.GetSession(ctx, "s-sticky-1")
	if err != nil {
		t.Fatalf("GetSession failed: %v", err)
	}
	if len(sess.History) != 1 || sess.History[0].Provider != "llamacpp" || sess.History[0].Model != "gemma-2-2b" {
		t.Fatalf("expected appended message with llamacpp/gemma-2-2b, got %+v", sess.History)
	}
	if sess.ActiveProvider != "deepseek" || sess.ActiveModel != "deepseek-v4-flash" {
		t.Fatalf("expected session stickiness preserved as deepseek/deepseek-v4-flash, got %s/%s",
			sess.ActiveProvider, sess.ActiveModel)
	}

	// Normal turn via AppendHistoryWithMeta still updates stickiness
	if err := svc.AppendHistoryWithMeta(ctx, "s-sticky-1", "assistant", "normal reply", "openai", "gpt-5"); err != nil {
		t.Fatalf("AppendHistoryWithMeta failed: %v", err)
	}
	sess, err = store.GetSession(ctx, "s-sticky-1")
	if err != nil {
		t.Fatalf("GetSession failed: %v", err)
	}
	if sess.ActiveProvider != "openai" || sess.ActiveModel != "gpt-5" {
		t.Fatalf("expected normal turn to update stickiness to openai/gpt-5, got %s/%s",
			sess.ActiveProvider, sess.ActiveModel)
	}
}
