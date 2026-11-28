package brain

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/qtopie/domour/ark/spi/cognition"
	runtimespi "github.com/qtopie/domour/ark/spi/runtime"
)

type failingDeepMemoryStore struct {
	InMemoryDeepMemoryStore
}

func (f *failingDeepMemoryStore) Recall(ctx context.Context, query string, scope string, topK int) ([]cognition.DeepMemoryItem, error) {
	return nil, errors.New("storage unavailable")
}

func TestDeepMemoryPreTurnHook_RecallAndFailSafe(t *testing.T) {
	store := NewInMemoryDeepMemoryStore()
	_ = store.UpsertMemory(context.Background(), cognition.DeepMemoryItem{
		ID:         "mem-1",
		Scope:      "global",
		Kind:       "lesson",
		Content:    "Always use cosmos-star --version instead of cosmos-star version",
		Keywords:   []string{"cosmos-star", "version"},
		Confidence: 0.9,
		UpdatedAt:  time.Now(),
	})
	_ = store.UpsertMemory(context.Background(), cognition.DeepMemoryItem{
		ID:         "mem-low",
		Scope:      "global",
		Kind:       "lesson",
		Content:    "low confidence noise cosmos-star version",
		Confidence: 0.3,
		UpdatedAt:  time.Now(),
	})

	hook := NewDeepMemoryPreTurnHook(store, 3, 0.6, 450)

	// 1. Relevant query injects high-confidence lesson and excludes low-confidence item.
	tc := &runtimespi.TurnContext{SessionID: "s1", UserQuery: "check cosmos-star version"}
	if err := hook.BeforeTurn(context.Background(), tc); err != nil {
		t.Fatalf("BeforeTurn failed: %v", err)
	}
	injected := tc.Meta["recalled_memory"]
	if !strings.Contains(injected, "--version") || strings.Contains(injected, "low confidence noise") {
		t.Fatalf("unexpected recalled_memory: %q", injected)
	}

	// 2. Unrelated query injects 0 chars (0 token overhead).
	tcUnrelated := &runtimespi.TurnContext{SessionID: "s1", UserQuery: "hello weather today"}
	if err := hook.BeforeTurn(context.Background(), tcUnrelated); err != nil {
		t.Fatalf("BeforeTurn unrelated failed: %v", err)
	}
	if _, exists := tcUnrelated.Meta["recalled_memory"]; exists {
		t.Fatalf("expected 0 injection on unrelated query, got %q", tcUnrelated.Meta["recalled_memory"])
	}

	// 3. Store error fails safe without blocking foreground turn.
	failHook := NewDeepMemoryPreTurnHook(&failingDeepMemoryStore{}, 3, 0.6, 450)
	tcFail := &runtimespi.TurnContext{SessionID: "s1", UserQuery: "check cosmos-star version"}
	if err := failHook.BeforeTurn(context.Background(), tcFail); err != nil {
		t.Fatalf("expected fail-safe nil error on store failure, got: %v", err)
	}
}
