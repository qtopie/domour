package brain

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/qtopie/domour/ark/spi/cognition"
	runtimespi "github.com/qtopie/domour/ark/spi/runtime"
	"github.com/qtopie/domour/ark/spi/security"
)

type privacyMemoryStore struct {
	episodes []cognition.Episode
	memories []cognition.DeepMemoryItem
	upserted []cognition.DeepMemoryItem
}

func (s *privacyMemoryStore) SaveEpisode(_ context.Context, ep cognition.Episode) error {
	s.episodes = append(s.episodes, ep)
	return nil
}
func (s *privacyMemoryStore) ListPendingEpisodes(_ context.Context, _ int) ([]cognition.Episode, error) {
	return s.episodes, nil
}
func (s *privacyMemoryStore) MarkEpisodesConsolidated(_ context.Context, _ []string) error {
	return nil
}
func (s *privacyMemoryStore) UpsertMemory(_ context.Context, item cognition.DeepMemoryItem) error {
	s.upserted = append(s.upserted, item)
	return nil
}
func (s *privacyMemoryStore) Recall(_ context.Context, _ string, _ string, _ int) ([]cognition.DeepMemoryItem, error) {
	return s.memories, nil
}
func (s *privacyMemoryStore) Prune(_ context.Context, _ float64, _ time.Duration) (int, error) {
	return 0, nil
}

type capturingReflector struct {
	gotLevel security.SensitivityLevel
}

func (r *capturingReflector) Reflect(ctx context.Context, _, _ string) (string, error) {
	if pc, ok := security.PrivacyContextFromContext(ctx); ok {
		r.gotLevel = pc.RequiredLevel
	}
	return `[{"kind":"lesson","scope":"global","content":"keep private notes local","confidence":0.9}]`, nil
}

func TestDeepMemoryPreTurnHook_PrivacyFilter_AC6(t *testing.T) {
	store := &privacyMemoryStore{
		memories: []cognition.DeepMemoryItem{
			{ID: "m1", Sensitivity: "S1", Content: "general internal tip", Confidence: 0.9},
			{ID: "m2", Sensitivity: "S2", Content: "private financial lesson", Confidence: 0.95},
		},
	}
	hook := NewDeepMemoryPreTurnHook(store, 5, 0.5, 500)

	// S1 model: only S1 memory recalled
	ctxS1 := security.WithPrivacyContext(context.Background(), security.PrivacyContext{
		ModelClearance: security.SensitivityS1,
	})
	tc1 := &runtimespi.TurnContext{SessionID: "s1", UserQuery: "tip"}
	if err := hook.BeforeTurn(ctxS1, tc1); err != nil {
		t.Fatalf("BeforeTurn S1 failed: %v", err)
	}
	got1 := tc1.Meta["recalled_memory"]
	if !strings.Contains(got1, "general internal tip") || strings.Contains(got1, "private financial lesson") {
		t.Fatalf("S1 recall leaked or missed item: %q", got1)
	}

	// S3 local model: both S1 and S2 recalled
	ctxS3 := security.WithPrivacyContext(context.Background(), security.PrivacyContext{
		ModelClearance: security.SensitivityS3,
	})
	tc3 := &runtimespi.TurnContext{SessionID: "s1", UserQuery: "tip"}
	if err := hook.BeforeTurn(ctxS3, tc3); err != nil {
		t.Fatalf("BeforeTurn S3 failed: %v", err)
	}
	got3 := tc3.Meta["recalled_memory"]
	if !strings.Contains(got3, "general internal tip") || !strings.Contains(got3, "private financial lesson") {
		t.Fatalf("S3 recall expected both memories, got: %q", got3)
	}
}

func TestSleepConsolidator_PropagatesMaxEpisodeSensitivity(t *testing.T) {
	store := &privacyMemoryStore{
		episodes: []cognition.Episode{
			{ID: "e1", Category: "anomaly", Sensitivity: "S1", Summary: "s1 ep"},
			{ID: "e2", Category: "anomaly", Sensitivity: "S2", Summary: "s2 ep"},
		},
	}
	refl := &capturingReflector{}
	sc := NewSleepConsolidator(SleepConfig{ReflectionTimeout: 2 * time.Second}, store, refl)

	count, err := sc.ConsolidateOnce(context.Background())
	if err != nil {
		t.Fatalf("ConsolidateOnce failed: %v", err)
	}
	if count != 2 {
		t.Fatalf("consolidated count = %d, want 2", count)
	}
	if refl.gotLevel != security.SensitivityS2 {
		t.Fatalf("reflector received required_level = %q, want S2", refl.gotLevel)
	}
	if len(store.upserted) != 1 || store.upserted[0].Sensitivity != "S2" {
		t.Fatalf("expected consolidated item stamped with S2, got %+v", store.upserted)
	}
}
