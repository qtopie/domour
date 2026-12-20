package brain

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qtopie/domour/ark/spi/cognition"
)

type mockProbe struct {
	name      string
	anomalies []cognition.SensoryAnomaly
}

func (p *mockProbe) Name() string { return p.name }
func (p *mockProbe) Probe(ctx context.Context) ([]cognition.SensoryAnomaly, error) {
	return append([]cognition.SensoryAnomaly(nil), p.anomalies...), nil
}

type mockReflex struct {
	name     string
	can      func(cognition.SensoryAnomaly) bool
	resolved bool
	calls    int
}

func (r *mockReflex) Name() string                              { return r.name }
func (r *mockReflex) CanHandle(a cognition.SensoryAnomaly) bool { return r.can(a) }
func (r *mockReflex) Handle(ctx context.Context, a cognition.SensoryAnomaly) (*cognition.ReflexOutcome, error) {
	r.calls++
	return &cognition.ReflexOutcome{
		Handled:     true,
		Resolved:    r.resolved,
		ActionTaken: "reflex-action",
	}, nil
}

type mockReflector struct {
	mu       sync.Mutex
	calls    int
	sessions []string
	reply    string
}

func (r *mockReflector) Reflect(ctx context.Context, sessionID string, prompt string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	r.sessions = append(r.sessions, sessionID)
	return r.reply, nil
}

type mockSink struct {
	mu     sync.Mutex
	events []cognition.NotificationEvent
}

func (s *mockSink) Notify(ctx context.Context, ev cognition.NotificationEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
	return nil
}

type mockGate struct {
	proposals []cognition.RemediationProposal
}

func (g *mockGate) RequestApproval(ctx context.Context, p cognition.RemediationProposal) (string, error) {
	g.proposals = append(g.proposals, p)
	return "task-approval-1", nil
}

func TestConsciousness_EdgeTriggerReflexAndBrainEscalation(t *testing.T) {
	cfg := ConsciousnessConfig{
		Enabled:           true,
		PatrolInterval:    time.Second,
		FailureThreshold:  2,
		Cooldown:          10 * time.Minute,
		ReflectionTimeout: 5 * time.Second,
	}
	daemon := NewConsciousnessDaemon(cfg)
	mem := NewInMemoryDeepMemoryStore()
	sink := &mockSink{}
	gate := &mockGate{}
	reflector := &mockReflector{
		reply: `根因分析：服务无响应。{"proposal":{"title":"Restart service","description":"restart","action":"restart_service"}}`,
	}

	probe := &mockProbe{
		name: "test-probe",
		anomalies: []cognition.SensoryAnomaly{
			{ID: "orphan:123", Source: "sensor", Severity: cognition.SeverityDegraded, Summary: "orphan proc"},
			{ID: "surreal:down", Source: "sensor", Severity: cognition.SeverityCritical, Summary: "surreal down"},
		},
	}

	orphanReflex := &mockReflex{
		name:     "orphan-reflex",
		can:      func(a cognition.SensoryAnomaly) bool { return strings.HasPrefix(a.ID, "orphan:") },
		resolved: true,
	}
	failingReflex := &mockReflex{
		name:     "surreal-reflex",
		can:      func(a cognition.SensoryAnomaly) bool { return strings.HasPrefix(a.ID, "surreal:") },
		resolved: false,
	}

	daemon.AddProbe(probe)
	daemon.AddReflexHandler(orphanReflex)
	daemon.AddReflexHandler(failingReflex)
	daemon.SetNotificationSink(sink)
	daemon.SetApprovalGate(gate)
	daemon.SetReflector(reflector)
	daemon.SetMemoryStore(mem)

	// 1st patrol: below FailureThreshold=2 -> no reflex, no reflection, no notification.
	daemon.PatrolOnce(context.Background())
	if orphanReflex.calls != 0 || reflector.calls != 0 || len(sink.events) != 0 {
		t.Fatalf("expected 0 actions on 1st failure, got reflex=%d refl=%d events=%d", orphanReflex.calls, reflector.calls, len(sink.events))
	}

	// 2nd patrol: reaches threshold -> orphan resolved by reflex, surreal escalated to brain + approval gate.
	daemon.PatrolOnce(context.Background())
	if orphanReflex.calls != 1 {
		t.Fatalf("expected orphanReflex calls=1, got %d", orphanReflex.calls)
	}
	if reflector.calls != 1 {
		t.Fatalf("expected reflector calls=1, got %d", reflector.calls)
	}
	if !strings.HasPrefix(reflector.sessions[0], "domour-introspect-") {
		t.Fatalf("expected isolated introspect session, got %q", reflector.sessions[0])
	}
	if len(gate.proposals) != 1 || gate.proposals[0].Action != "restart_service" {
		t.Fatalf("expected 1 approval proposal, got %+v", gate.proposals)
	}
	if len(sink.events) != 2 {
		t.Fatalf("expected 2 notification events, got %d", len(sink.events))
	}

	// 3rd patrol within Cooldown: must NOT repeat reflex, reflection, or alerts.
	daemon.PatrolOnce(context.Background())
	if orphanReflex.calls != 1 || reflector.calls != 1 || len(sink.events) != 2 {
		t.Fatalf("expected cooldown suppression, got reflex=%d refl=%d events=%d", orphanReflex.calls, reflector.calls, len(sink.events))
	}

	// Episodes should be saved for later sleep consolidation.
	eps, err := mem.ListPendingEpisodes(context.Background(), 10)
	if err != nil || len(eps) != 2 {
		t.Fatalf("expected 2 saved episodes, got %d (err=%v)", len(eps), err)
	}
}
