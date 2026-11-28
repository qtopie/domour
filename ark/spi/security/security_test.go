package security

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/qtopie/domour/ark/spi/cognition"
)

type mockGate struct {
	res *AuthorizationResult
	err error
	req AuthorizationRequest
}

func (m *mockGate) Authorize(_ context.Context, req AuthorizationRequest) (*AuthorizationResult, error) {
	m.req = req
	return m.res, m.err
}

func (m *mockGate) RequestCredential(_ context.Context, _ CredentialRequest) (*CredentialResult, error) {
	return nil, ErrSecurityGateUnavailable
}

func (m *mockGate) RecordAudit(_ context.Context, _ AuditEvent) error {
	return nil
}

func TestCredentialResult_NeverSerializesSecret(t *testing.T) {
	res := CredentialResult{
		RequestID: "req-1",
		Secret:    "super-secret-trade-password",
	}
	data, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if strings.Contains(string(data), "super-secret-trade-password") {
		t.Fatalf("CredentialResult serialized secret into JSON: %s", string(data))
	}
}

func TestRedactArgs_MasksSensitiveKeys(t *testing.T) {
	redacted := RedactArgs(map[string]interface{}{
		"symbol":         "BILI",
		"trade_password": "123456",
		"api_token":      "tok-xyz",
		"price":          12.36,
	})
	if redacted["symbol"] != "BILI" {
		t.Fatalf("expected symbol BILI, got %q", redacted["symbol"])
	}
	if redacted["trade_password"] != "[REDACTED]" {
		t.Fatalf("expected trade_password redacted, got %q", redacted["trade_password"])
	}
	if redacted["api_token"] != "[REDACTED]" {
		t.Fatalf("expected api_token redacted, got %q", redacted["api_token"])
	}
}

func TestApprovalGateAdapter_DelegatesToSecurityGate(t *testing.T) {
	mg := &mockGate{
		res: &AuthorizationResult{
			RequestID: "cog-1",
			Decision:  DecisionDeferred,
			TaskID:    "patrol-task-99",
		},
	}
	adapter := NewApprovalGateAdapter(mg)
	taskID, err := adapter.RequestApproval(context.Background(), cognition.RemediationProposal{
		IncidentID:  "inc-1",
		Title:       "Restart FutuOpenD",
		Description: "Gateway unreachable",
		Action:      "cosmos.service_repair",
		Params:      map[string]interface{}{"service": "futu-opend", "token": "abc"},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if taskID != "patrol-task-99" {
		t.Fatalf("expected patrol-task-99, got %q", taskID)
	}
	if mg.req.RiskLevel != RiskHigh || mg.req.RedactedArgs["token"] != "[REDACTED]" {
		t.Fatalf("unexpected forwarded request: %+v", mg.req)
	}
}

func TestRiskLevelCodeAndSensitivityLevels(t *testing.T) {
	if RiskR0.Code() != "R0" || RiskR1.Code() != "R1" || RiskR2.Code() != "R2" || RiskR3.Code() != "R3" {
		t.Fatalf("unexpected R-codes: %q %q %q %q", RiskR0.Code(), RiskR1.Code(), RiskR2.Code(), RiskR3.Code())
	}
	if SensitivityS0 != "S0" || SensitivityS3 != "S3" {
		t.Fatalf("unexpected S-levels")
	}
}
