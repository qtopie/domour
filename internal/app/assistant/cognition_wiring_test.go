package assistant

import (
	"context"
	"testing"

	"github.com/qtopie/domour/internal/config"
)

func TestNewApp_DefaultCognitionStandalone(t *testing.T) {
	t.Setenv("DOMOUR_STORE", "memory")
	app, err := NewApp(&config.DomourConfig{})
	if err != nil {
		t.Fatalf("NewApp failed: %v", err)
	}
	if app.DeepMemoryStore() == nil {
		t.Fatal("expected non-nil default DeepMemoryStore in standalone mode")
	}
	if app.Consciousness() == nil {
		t.Fatal("expected non-nil default ConsciousnessDaemon")
	}
	if app.SleepConsolidator() == nil {
		t.Fatal("expected non-nil default SleepConsolidator")
	}

	svc, err := app.NewService()
	if err != nil {
		t.Fatalf("NewService failed: %v", err)
	}
	if svc == nil {
		t.Fatal("expected non-nil AssistantService")
	}

	// Verify daemon & sleep consolidator start/stop cleanly with zero external deps.
	ctx, cancel := context.WithCancel(context.Background())
	app.startCognitionDaemons(ctx)
	app.Consciousness().PatrolOnce(ctx)
	if _, err := app.SleepConsolidator().ConsolidateOnce(ctx); err != nil {
		t.Fatalf("ConsolidateOnce failed: %v", err)
	}
	cancel()
	app.stopCognitionDaemons()
}
