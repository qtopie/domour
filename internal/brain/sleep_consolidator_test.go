package brain

import (
	"context"
	"testing"
	"time"

	"github.com/qtopie/domour/ark/spi/cognition"
)

func TestSleepConsolidator_RecallReflectConsolidateAndPrune(t *testing.T) {
	store := NewInMemoryDeepMemoryStore()
	reflector := &mockReflector{
		reply: `[{"kind":"lesson","scope":"global","content":"Check cosmos-star version using --version instead of version subcommand","keywords":["cosmos-star","version","--version"],"confidence":0.9}]`,
	}
	consolidator := NewSleepConsolidator(DefaultSleepConfig(), store, reflector)

	// 1. Zero-Episode No-Op guardrail: 0 pending episodes => 0 LLM calls.
	count, err := consolidator.ConsolidateOnce(context.Background())
	if err != nil {
		t.Fatalf("ConsolidateOnce empty failed: %v", err)
	}
	if count != 0 || reflector.calls != 0 {
		t.Fatalf("expected 0 consolidated and 0 LLM calls when empty, got count=%d calls=%d", count, reflector.calls)
	}

	// Seed a low-confidence stale memory to verify Prune, and 2 pending episodes.
	_ = store.UpsertMemory(context.Background(), cognition.DeepMemoryItem{
		ID:         "stale-1",
		Scope:      "global",
		Kind:       "fact",
		Content:    "stale noise",
		Confidence: 0.1,
		UpdatedAt:  time.Now().Add(-60 * 24 * time.Hour),
	})
	_ = store.SaveEpisode(context.Background(), cognition.Episode{
		ID:       "ep-1",
		Category: "tool_self_correction",
		Summary:  "cosmos-star version hung and timed out",
		Outcome:  "switched to --version",
	})
	_ = store.SaveEpisode(context.Background(), cognition.Episode{
		ID:       "ep-2",
		Category: "anomaly",
		Summary:  "orphan process cleaned",
		Outcome:  "resolved",
	})

	// 2. ConsolidateOnce batches episodes into 1 reflection call, upserts lesson, marks consolidated, prunes stale.
	count, err = consolidator.ConsolidateOnce(context.Background())
	if err != nil {
		t.Fatalf("ConsolidateOnce failed: %v", err)
	}
	if count != 2 || reflector.calls != 1 {
		t.Fatalf("expected count=2 and reflector calls=1, got count=%d calls=%d", count, reflector.calls)
	}

	pending, err := store.ListPendingEpisodes(context.Background(), 10)
	if err != nil || len(pending) != 0 {
		t.Fatalf("expected 0 pending episodes after consolidation, got %d (err=%v)", len(pending), err)
	}

	recalled, err := store.Recall(context.Background(), "cosmos-star version", "global", 3)
	if err != nil || len(recalled) != 1 {
		t.Fatalf("expected 1 recalled lesson, got %+v (err=%v)", recalled, err)
	}

	staleCheck, _ := store.Recall(context.Background(), "stale noise", "global", 3)
	if len(staleCheck) != 0 {
		t.Fatalf("expected stale low-confidence memory to be pruned, got %+v", staleCheck)
	}
}
