package tool

import (
	"context"
	"errors"
	"testing"

	"github.com/qtopie/domour/ark/spi/security"
)

type gateStub struct {
	decision security.Decision
	taskID   string
	reason   string
	estimate *security.ClassificationEstimate
	authErr  error
	authReqs []security.AuthorizationRequest
	audits   []security.AuditEvent
}

func (g *gateStub) Authorize(_ context.Context, req security.AuthorizationRequest) (*security.AuthorizationResult, error) {
	g.authReqs = append(g.authReqs, req)
	if g.authErr != nil {
		return nil, g.authErr
	}
	return &security.AuthorizationResult{
		RequestID: req.RequestID,
		Decision:  g.decision,
		TaskID:    g.taskID,
		Reason:    g.reason,
		Estimate:  g.estimate,
	}, nil
}

func (g *gateStub) RequestCredential(context.Context, security.CredentialRequest) (*security.CredentialResult, error) {
	return nil, security.ErrSecurityGateUnavailable
}

func (g *gateStub) RecordAudit(_ context.Context, ev security.AuditEvent) error {
	g.audits = append(g.audits, ev)
	return nil
}

func registerGateTool(t *testing.T, tl Tool) *int {
	t.Helper()
	calls := 0
	act := tl.Act
	if act == nil {
		act = func(context.Context, map[string]interface{}) (string, error) { return "ok", nil }
	}
	tl.Act = func(ctx context.Context, in map[string]interface{}) (string, error) {
		calls++
		return act(ctx, in)
	}
	Register(tl)
	t.Cleanup(func() { Unregister(tl.Name) })
	return &calls
}

func withGate(t *testing.T, g security.SecurityGate) {
	t.Helper()
	SetSecurityGate(g)
	t.Cleanup(func() { SetSecurityGate(nil) })
}

func TestInvokeWithGate_UnknownOrNonExecutableTool(t *testing.T) {
	if _, err := InvokeWithGate(context.Background(), InvokeRequest{Name: "gate.missing"}); !errors.Is(err, ErrToolNotFound) {
		t.Fatalf("expected ErrToolNotFound for unknown tool, got %v", err)
	}
	if _, err := InvokeWithGate(context.Background(), InvokeRequest{}); !errors.Is(err, ErrToolNotFound) {
		t.Fatalf("expected ErrToolNotFound for empty name, got %v", err)
	}
	Register(Tool{Name: "gate.noact"})
	t.Cleanup(func() { Unregister("gate.noact") })
	if _, err := InvokeWithGate(context.Background(), InvokeRequest{Name: "gate.noact"}); !errors.Is(err, ErrToolNotFound) {
		t.Fatalf("expected ErrToolNotFound for tool without Act, got %v", err)
	}
}

func TestInvokeWithGate_LowRiskBypassesGate(t *testing.T) {
	gate := &gateStub{decision: security.DecisionDenied}
	withGate(t, gate)
	calls := registerGateTool(t, Tool{
		Name: "gate.readonly", Sensitivity: security.SensitivityS0, RiskLevel: security.RiskR0,
	})

	res, err := InvokeWithGate(context.Background(), InvokeRequest{Name: "gate.readonly", Actor: "api"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Decision != GateExecuted || res.Output != "ok" || *calls != 1 {
		t.Fatalf("expected direct execution, got %+v calls=%d", res, *calls)
	}
	if len(gate.authReqs) != 0 || len(gate.audits) != 0 {
		t.Fatalf("low-risk tool must not trigger Authorize/audit, got auth=%d audit=%d", len(gate.authReqs), len(gate.audits))
	}
}

func TestInvokeWithGate_DecisionsBlockExecution(t *testing.T) {
	gate := &gateStub{}
	withGate(t, gate)
	calls := registerGateTool(t, Tool{
		Name: "gate.sensitive", RiskLevel: security.RiskHigh, RequiresApproval: true, SourceID: "rw.test",
	})
	input := map[string]interface{}{"symbol": "X", "trade_password": "secret"}

	gate.decision, gate.reason = security.DecisionDenied, "user rejected"
	res, err := InvokeWithGate(context.Background(), InvokeRequest{Name: "gate.sensitive", Input: input, Actor: "agent:ext.cosmos.agents"})
	if err != nil {
		t.Fatalf("denied must be a result, not an error: %v", err)
	}
	if res.Decision != GateDenied || res.Reason != "user rejected" || *calls != 0 {
		t.Fatalf("expected denied without execution, got %+v calls=%d", res, *calls)
	}
	if got := gate.authReqs[0]; got.Actor != "agent:ext.cosmos.agents" || got.RedactedArgs["trade_password"] != "[REDACTED]" || got.SourceID != "rw.test" {
		t.Fatalf("auth request must carry actor, source and redacted args, got %+v", got)
	}

	gate.decision, gate.taskID = security.DecisionDeferred, "task-42"
	res, err = InvokeWithGate(context.Background(), InvokeRequest{Name: "gate.sensitive", Input: input})
	if err != nil || res.Decision != GateDeferred || res.TaskID != "task-42" || *calls != 0 {
		t.Fatalf("expected deferred with task id and no execution, got %+v err=%v calls=%d", res, err, *calls)
	}

	gate.decision = security.DecisionNeedsCalibration
	gate.estimate = &security.ClassificationEstimate{Sensitivity: security.SensitivityS2, RiskLevel: security.RiskR2, Rationale: "trade"}
	res, err = InvokeWithGate(context.Background(), InvokeRequest{Name: "gate.sensitive", Input: input})
	if err != nil || res.Decision != GateNeedsCalibration || res.Estimate == nil || res.Estimate.RiskLevel != security.RiskR2 || *calls != 0 {
		t.Fatalf("expected needs_calibration with estimate and no execution, got %+v err=%v calls=%d", res, err, *calls)
	}
	if len(gate.audits) != 0 {
		t.Fatalf("blocked invocations must not write success audits, got %d", len(gate.audits))
	}
}

func TestInvokeWithGate_ApprovedExecutesAndAuditsOnce(t *testing.T) {
	gate := &gateStub{decision: security.DecisionApproved}
	withGate(t, gate)
	calls := registerGateTool(t, Tool{Name: "gate.s2", Sensitivity: security.SensitivityS2, SourceID: "rw.test"})

	res, err := InvokeWithGate(context.Background(), InvokeRequest{Name: "gate.s2", Actor: "api"})
	if err != nil || res.Decision != GateExecuted || *calls != 1 {
		t.Fatalf("expected executed, got %+v err=%v calls=%d", res, err, *calls)
	}
	if len(gate.audits) != 1 || gate.audits[0].Actor != "api" || gate.audits[0].Action != "gate.s2" {
		t.Fatalf("expected exactly one audit with caller actor, got %+v", gate.audits)
	}
}

func TestInvokeWithGate_ErrorPaths(t *testing.T) {
	// Authorize failure must fail closed without executing.
	gate := &gateStub{authErr: errors.New("gate down")}
	withGate(t, gate)
	calls := registerGateTool(t, Tool{Name: "gate.fail_closed", RequiresApproval: true})
	if _, err := InvokeWithGate(context.Background(), InvokeRequest{Name: "gate.fail_closed"}); err == nil || *calls != 0 {
		t.Fatalf("expected fail-closed error without execution, err=%v calls=%d", err, *calls)
	}

	// Act failure surfaces as error and writes no audit.
	gate2 := &gateStub{decision: security.DecisionApproved}
	withGate(t, gate2)
	boom := errors.New("act failed")
	registerGateTool(t, Tool{
		Name: "gate.act_error", RequiresApproval: true,
		Act: func(context.Context, map[string]interface{}) (string, error) { return "", boom },
	})
	if _, err := InvokeWithGate(context.Background(), InvokeRequest{Name: "gate.act_error"}); !errors.Is(err, boom) {
		t.Fatalf("expected act error to propagate, got %v", err)
	}
	if len(gate2.audits) != 0 {
		t.Fatalf("failed execution must not be audited as approved, got %d", len(gate2.audits))
	}
}

func TestInvokeWithGate_NoGateInjectedPassesThrough(t *testing.T) {
	SetSecurityGate(nil)
	calls := registerGateTool(t, Tool{Name: "gate.nogate", RequiresApproval: true})
	res, err := InvokeWithGate(context.Background(), InvokeRequest{Name: "gate.nogate"})
	if err != nil || res.Decision != GateExecuted || *calls != 1 {
		t.Fatalf("without a gate the call must pass through (parity with ReAct path), got %+v err=%v", res, err)
	}
}

func TestInvokeWithGate_DefaultActorAndNilInput(t *testing.T) {
	gate := &gateStub{decision: security.DecisionApproved}
	withGate(t, gate)
	registerGateTool(t, Tool{
		Name: "gate.nilinput", RequiresApproval: true,
		Act: func(_ context.Context, in map[string]interface{}) (string, error) {
			if in == nil {
				return "", errors.New("nil input leaked to tool")
			}
			return "ok", nil
		},
	})
	if _, err := InvokeWithGate(context.Background(), InvokeRequest{Name: "gate.nilinput"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gate.authReqs[0].Actor != "agent" {
		t.Fatalf("expected default actor 'agent', got %q", gate.authReqs[0].Actor)
	}
}
