package brain

import (
	"context"
	"testing"
	"time"

	"github.com/qtopie/domour/ark/spi/cognition"
)

// [SPEC-DOMOUR-COG-010] Recall excludes rejected and expired entries, boosts verified items,
// and Prune removes rejected and expired items regardless of HitCount.
func TestDeepMemoryStore_StatusFilterAndTTLPrune(t *testing.T) {
	ctx := context.Background()
	store := NewInMemoryDeepMemoryStore()
	now := time.Now()

	items := []cognition.DeepMemoryItem{
		{
			ID:         "mem-unverified",
			Scope:      "global",
			Kind:       "lesson",
			Content:    "always check disk quota before build",
			Keywords:   []string{"disk", "quota", "build"},
			Confidence: 0.8,
			// Empty Status -> backward-compatible unverified; zero ExpiresAt -> never expires
			HitCount:  1,
			UpdatedAt: now.Add(-1 * time.Minute),
		},
		{
			ID:         "mem-verified",
			Scope:      "global",
			Kind:       "lesson",
			Content:    "always check disk quota before build",
			Keywords:   []string{"disk", "quota", "build"},
			Confidence: 0.8,
			Status:     cognition.MemoryStatusVerified,
			ExpiresAt:  now.Add(1 * time.Hour),
			UpdatedAt:  now.Add(-2 * time.Minute),
		},
		{
			ID:         "mem-rejected",
			Scope:      "global",
			Kind:       "lesson",
			Content:    "always check disk quota before build",
			Keywords:   []string{"disk", "quota", "build"},
			Confidence: 0.95,
			Status:     cognition.MemoryStatusRejected,
			HitCount:   5,
			UpdatedAt:  now,
		},
		{
			ID:         "mem-expired",
			Scope:      "global",
			Kind:       "lesson",
			Content:    "always check disk quota before build",
			Keywords:   []string{"disk", "quota", "build"},
			Confidence: 0.95,
			Status:     cognition.MemoryStatusVerified,
			ExpiresAt:  now.Add(-1 * time.Second),
			HitCount:   5,
			UpdatedAt:  now,
		},
	}

	// Upsert with unique scopes or distinct content to avoid deduplication collapsing IDs.
	items[0].Content = "unverified: check disk quota before build"
	items[1].Content = "verified: check disk quota before build"
	items[2].Content = "rejected: check disk quota before build"
	items[3].Content = "expired: check disk quota before build"

	for _, it := range items {
		if err := store.UpsertMemory(ctx, it); err != nil {
			t.Fatalf("UpsertMemory(%s) failed: %v", it.ID, err)
		}
	}

	recalled, err := store.Recall(ctx, "disk quota build", "global", 10)
	if err != nil {
		t.Fatalf("Recall failed: %v", err)
	}
	if len(recalled) != 2 {
		t.Fatalf("expected 2 recalled items (verified + unverified), got %d: %+v", len(recalled), recalled)
	}
	if recalled[0].ID != "mem-verified" || recalled[1].ID != "mem-unverified" {
		t.Fatalf("expected mem-verified ranked first then mem-unverified, got %s then %s", recalled[0].ID, recalled[1].ID)
	}

	pruned, err := store.Prune(ctx, 0.1, 0)
	if err != nil {
		t.Fatalf("Prune failed: %v", err)
	}
	if pruned != 2 {
		t.Fatalf("expected 2 pruned items (rejected + expired), got %d", pruned)
	}

	recalledAfter, err := store.Recall(ctx, "disk quota build", "global", 10)
	if err != nil {
		t.Fatalf("Recall after Prune failed: %v", err)
	}
	if len(recalledAfter) != 2 {
		t.Fatalf("expected 2 surviving items after Prune, got %d", len(recalledAfter))
	}
}
