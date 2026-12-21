package tool

import (
	"context"
	"testing"

	"github.com/qtopie/domour/ark/spi/security"
)

type captureGate struct {
	authReq security.AuthorizationRequest
	auditEv security.AuditEvent
}

func (g *captureGate) Authorize(_ context.Context, req security.AuthorizationRequest) (*security.AuthorizationResult, error) {
	g.authReq = req
	return &security.AuthorizationResult{RequestID: req.RequestID, Decision: security.DecisionApproved}, nil
}

func (g *captureGate) RequestCredential(_ context.Context, req security.CredentialRequest) (*security.CredentialResult, error) {
	return &security.CredentialResult{RequestID: req.RequestID}, nil
}

func (g *captureGate) RecordAudit(_ context.Context, ev security.AuditEvent) error {
	g.auditEv = ev
	return nil
}

func TestInvokeWithGate_PropagatesIdentityAndActor(t *testing.T) {
	const toolName = "test.mt.gated_echo"
	Register(Tool{
		Name:        toolName,
		Description: "test gated tool",
		RiskLevel:   security.RiskHigh,
		Act: func(ctx context.Context, input map[string]interface{}) (string, error) {
			return "ok", nil
		},
	})

	gate := &captureGate{}
	prevGate := GetSecurityGate()
	SetSecurityGate(gate)
	defer SetSecurityGate(prevGate)

	ctx := security.WithIdentity(context.Background(), security.Identity{
		UserID:   "bob",
		FamilyID: "fam-home",
	})
	res, err := InvokeWithGate(ctx, InvokeRequest{Name: toolName})
	if err != nil {
		t.Fatalf("InvokeWithGate: %v", err)
	}
	if res.Decision != GateExecuted {
		t.Fatalf("expected GateExecuted, got %v", res.Decision)
	}
	if gate.authReq.Actor != "bob" || gate.authReq.UserID != "bob" || gate.authReq.FamilyID != "fam-home" {
		t.Fatalf("unexpected authReq identity: %+v", gate.authReq)
	}
	if gate.auditEv.Actor != "bob" || gate.auditEv.UserID != "bob" || gate.auditEv.FamilyID != "fam-home" {
		t.Fatalf("unexpected auditEv identity: %+v", gate.auditEv)
	}
}
