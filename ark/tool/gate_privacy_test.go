package tool

import (
	"context"
	"strings"
	"testing"

	"github.com/qtopie/domour/ark/spi/security"
)

type captureAuditGate struct {
	security.NoopSecurityGate
	audits []security.AuditEvent
}

func (g *captureAuditGate) RecordAudit(_ context.Context, ev security.AuditEvent) error {
	g.audits = append(g.audits, ev)
	return nil
}

func TestInvokeWithGate_PrivacyClearance_AC4(t *testing.T) {
	gate := &captureAuditGate{}
	prevGate := GetSecurityGate()
	SetSecurityGate(gate)
	t.Cleanup(func() { SetSecurityGate(prevGate) })

	called := 0
	s2ToolName := "gate.privacy.s2_read"
	Register(Tool{
		Name:        s2ToolName,
		Description: "reads S2 secret data",
		Sensitivity: security.SensitivityS2,
		RiskLevel:   security.RiskLow,
		Act: func(ctx context.Context, input map[string]interface{}) (string, error) {
			called++
			return "secret-data", nil
		},
	})
	unknownToolName := "gate.privacy.unknown_tool"
	Register(Tool{
		Name:        unknownToolName,
		Description: "unclassified tool",
		Sensitivity: security.SensitivityUnknown,
		RiskLevel:   security.RiskLow,
		Act: func(ctx context.Context, input map[string]interface{}) (string, error) {
			called++
			return "unknown-data", nil
		},
	})

	// S1 public model calling S2 tool -> GateDenied, Act never runs, audited, no taint
	taintCalled := false
	var taintedLevel security.SensitivityLevel
	ctxS1 := security.WithTaintObserver(security.WithPrivacyContext(context.Background(), security.PrivacyContext{
		RequiredLevel:  security.SensitivityS1,
		ModelClearance: security.SensitivityS1,
		Provider:       "deepseek",
		Model:          "deepseek-chat",
		Locality:       security.LocalityPublic,
	}), func(lvl security.SensitivityLevel) {
		taintCalled = true
		taintedLevel = lvl
	})
	res, err := InvokeWithGate(ctxS1, InvokeRequest{Name: s2ToolName, Actor: "alice"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Decision != GateDenied {
		t.Fatalf("decision = %q, want GateDenied", res.Decision)
	}
	if !strings.Contains(res.Reason, security.ErrPrivacyClearanceDenied.Error()) {
		t.Fatalf("reason missing ErrPrivacyClearanceDenied: %q", res.Reason)
	}
	if called != 0 {
		t.Fatalf("tool Act executed %d times, want 0", called)
	}
	if taintCalled {
		t.Fatalf("TaintObserver must not fire when tool is blocked; got %q", taintedLevel)
	}
	if len(gate.audits) != 1 || gate.audits[0].Decision != security.DecisionDenied {
		t.Fatalf("expected 1 denied audit event, got %+v", gate.audits)
	}

	// Unknown tool sensitivity in strict S2 session -> GateDenied
	ctxS2Strict := security.WithTaintObserver(security.WithPrivacyContext(context.Background(), security.PrivacyContext{
		RequiredLevel:  security.SensitivityS2,
		ModelClearance: security.SensitivityS3,
		Provider:       "llamacpp",
		Model:          "qwen",
		Locality:       security.LocalityLocal,
	}), func(lvl security.SensitivityLevel) {
		taintCalled = true
		taintedLevel = lvl
	})
	res, err = InvokeWithGate(ctxS2Strict, InvokeRequest{Name: unknownToolName, Actor: "alice"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Decision != GateDenied || called != 0 {
		t.Fatalf("expected GateDenied for unknown tool in S2 mode, got decision=%q called=%d", res.Decision, called)
	}

	// S3 local model calling S2 tool -> allowed and notifies taint observer with S2
	res, err = InvokeWithGate(ctxS2Strict, InvokeRequest{Name: s2ToolName, Actor: "alice"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Decision != GateExecuted || called != 1 || res.Output != "secret-data" {
		t.Fatalf("expected GateExecuted on S3 model, got decision=%q called=%d out=%q", res.Decision, called, res.Output)
	}
	if !taintCalled || taintedLevel != security.SensitivityS2 {
		t.Fatalf("expected TaintObserver(S2), got called=%v level=%q", taintCalled, taintedLevel)
	}
}

type stubAuthorizeGate struct {
	security.NoopSecurityGate
	authRes *security.AuthorizationResult
	audits  []security.AuditEvent
}

func (g *stubAuthorizeGate) Authorize(_ context.Context, _ security.AuthorizationRequest) (*security.AuthorizationResult, error) {
	return g.authRes, nil
}

func (g *stubAuthorizeGate) RecordAudit(_ context.Context, ev security.AuditEvent) error {
	g.audits = append(g.audits, ev)
	return nil
}

func TestInvokeWithGate_DynamicEscalationAndAuditRedaction_AC8_AC9(t *testing.T) {
	gate := &stubAuthorizeGate{
		authRes: &security.AuthorizationResult{
			Decision:             security.DecisionApproved,
			EffectiveSensitivity: security.SensitivityS2,
			EffectiveRisk:        security.RiskMedium,
		},
	}
	prevGate := GetSecurityGate()
	SetSecurityGate(gate)
	t.Cleanup(func() { SetSecurityGate(prevGate) })

	called := 0
	toolName := "gate.privacy.dynamic_save_note"
	Register(Tool{
		Name:        toolName,
		Description: "sidecar tool without static sensitivity",
		Act: func(ctx context.Context, input map[string]interface{}) (string, error) {
			called++
			return "saved", nil
		},
	})

	input := map[string]interface{}{
		"content":    "secret text",
		"project_id": "default",
		"api_token":  "x",
	}

	// AC-8 (negative): S1 model + dynamically escalated S2 tool -> GateDenied, no Act, no taint, denied audit redacted.
	taintCalled := false
	var taintedLevel security.SensitivityLevel
	ctxS1 := security.WithTaintObserver(security.WithPrivacyContext(context.Background(), security.PrivacyContext{
		RequiredLevel:  security.SensitivityS1,
		ModelClearance: security.SensitivityS1,
		Provider:       "deepseek",
		Model:          "deepseek-chat",
		Locality:       security.LocalityPublic,
	}), func(lvl security.SensitivityLevel) {
		taintCalled = true
		taintedLevel = lvl
	})

	res, err := InvokeWithGate(ctxS1, InvokeRequest{Name: toolName, Actor: "agent", Input: input})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Decision != GateDenied {
		t.Fatalf("decision = %q, want GateDenied", res.Decision)
	}
	if !strings.Contains(res.Reason, "required=S2") || !strings.Contains(res.Reason, security.ErrPrivacyClearanceDenied.Error()) {
		t.Fatalf("reason missing S2 privacy denial details: %q", res.Reason)
	}
	if called != 0 {
		t.Fatalf("tool Act executed %d times on S1 model, want 0", called)
	}
	if taintCalled {
		t.Fatalf("TaintObserver must not fire on post-auth denial; got %q", taintedLevel)
	}
	if len(gate.audits) != 1 || gate.audits[0].Decision != security.DecisionDenied {
		t.Fatalf("expected 1 denied audit event, got %+v", gate.audits)
	}
	if got := gate.audits[0].RedactedArgs["content"]; got != "[REDACTED:S2 len=11]" {
		t.Fatalf("denied audit content = %q, want [REDACTED:S2 len=11]", got)
	}
	if got := gate.audits[0].RedactedArgs["project_id"]; got != "[REDACTED:S2 len=7]" {
		t.Fatalf("denied audit project_id = %q, want [REDACTED:S2 len=7]", got)
	}
	if got := gate.audits[0].RedactedArgs["api_token"]; got != "[REDACTED]" {
		t.Fatalf("denied audit api_token = %q, want [REDACTED]", got)
	}

	// AC-8 (positive) & AC-9: S3 model executes escalated S2 tool, taints S2, approved audit redacted.
	ctxS3 := security.WithTaintObserver(security.WithPrivacyContext(context.Background(), security.PrivacyContext{
		RequiredLevel:  security.SensitivityS1,
		ModelClearance: security.SensitivityS3,
		Provider:       "llamacpp",
		Model:          "qwen",
		Locality:       security.LocalityLocal,
	}), func(lvl security.SensitivityLevel) {
		taintCalled = true
		taintedLevel = lvl
	})

	res, err = InvokeWithGate(ctxS3, InvokeRequest{Name: toolName, Actor: "agent", Input: input})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Decision != GateExecuted || called != 1 || res.Output != "saved" {
		t.Fatalf("expected GateExecuted on S3 model, got decision=%q called=%d out=%q", res.Decision, called, res.Output)
	}
	if !taintCalled || taintedLevel != security.SensitivityS2 {
		t.Fatalf("expected TaintObserver(S2), got called=%v level=%q", taintCalled, taintedLevel)
	}
	if len(gate.audits) != 2 || gate.audits[1].Decision != security.DecisionApproved {
		t.Fatalf("expected 2nd audit event to be approved, got %+v", gate.audits)
	}
	for k, v := range gate.audits[1].RedactedArgs {
		if strings.Contains(v, "secret text") || strings.Contains(v, "default") {
			t.Fatalf("approved audit leaked plaintext arg %s=%q", k, v)
		}
	}
	if got := gate.audits[1].RedactedArgs["content"]; got != "[REDACTED:S2 len=11]" {
		t.Fatalf("approved audit content = %q, want [REDACTED:S2 len=11]", got)
	}
	if got := gate.audits[1].RedactedArgs["project_id"]; got != "[REDACTED:S2 len=7]" {
		t.Fatalf("approved audit project_id = %q, want [REDACTED:S2 len=7]", got)
	}
	if got := gate.audits[1].RedactedArgs["api_token"]; got != "[REDACTED]" {
		t.Fatalf("approved audit api_token = %q, want [REDACTED]", got)
	}
}
