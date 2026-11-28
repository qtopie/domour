package tool

import (
	"context"
	"strings"
	"testing"

	"github.com/qtopie/domour/ark/spi/security"
	publictool "github.com/qtopie/domour/ark/tool"
)

type stubSecurityGate struct {
	decision security.Decision
	taskID   string
	reason   string
	estimate *security.ClassificationEstimate
	audits   []security.AuditEvent
	authReqs []security.AuthorizationRequest
}

func (s *stubSecurityGate) Authorize(_ context.Context, req security.AuthorizationRequest) (*security.AuthorizationResult, error) {
	s.authReqs = append(s.authReqs, req)
	return &security.AuthorizationResult{
		RequestID: req.RequestID,
		Decision:  s.decision,
		TaskID:    s.taskID,
		Reason:    s.reason,
		Estimate:  s.estimate,
	}, nil
}

func (s *stubSecurityGate) RequestCredential(_ context.Context, _ security.CredentialRequest) (*security.CredentialResult, error) {
	return nil, security.ErrSecurityGateUnavailable
}

func (s *stubSecurityGate) RecordAudit(_ context.Context, ev security.AuditEvent) error {
	s.audits = append(s.audits, ev)
	return nil
}

func TestSecurityGate_PublicToolDecisions(t *testing.T) {
	const toolName = "test.sensitive_order"
	defer publictool.Unregister(toolName)
	defer publictool.SetSecurityGate(nil)

	executed := 0
	publictool.Register(publictool.Tool{
		Name:             toolName,
		Description:      "Sensitive order execution",
		RiskLevel:        security.RiskHigh,
		RequiresApproval: true,
		SourceID:         "rw.qtopie.cosmos.laicai",
		Act: func(_ context.Context, _ map[string]interface{}) (string, error) {
			executed++
			return "order_ok", nil
		},
	})

	mgr := NewManager()
	mgr.SyncPublicTools()

	// 1. Denied -> blocks execution
	gate := &stubSecurityGate{decision: security.DecisionDenied, reason: "user rejected"}
	publictool.SetSecurityGate(gate)
	_, err := mgr.Execute(context.Background(), Command{
		Action: toolName,
		Input:  map[string]interface{}{"symbol": "BILI", "trade_password": "secret"},
	})
	if err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("expected denied error, got %v", err)
	}
	if executed != 0 {
		t.Fatalf("expected tool not to execute on denial")
	}
	if gate.authReqs[0].RedactedArgs["trade_password"] != "[REDACTED]" {
		t.Fatalf("expected password redacted in auth request")
	}

	// 2. Deferred -> returns pending task ID without execution
	gate.decision = security.DecisionDeferred
	gate.taskID = "task-deferred-42"
	res, err := mgr.Execute(context.Background(), Command{
		Action: toolName,
		Input:  map[string]interface{}{"symbol": "BILI"},
	})
	if err != nil {
		t.Fatalf("unexpected error on deferred: %v", err)
	}
	if !strings.Contains(res.Observation, "task-deferred-42") || executed != 0 {
		t.Fatalf("expected deferred task observation without execution, got %+v (executed=%d)", res, executed)
	}

	// 3. Approved -> executes tool and records audit
	gate.decision = security.DecisionApproved
	res, err = mgr.Execute(context.Background(), Command{
		Action: toolName,
		Input:  map[string]interface{}{"symbol": "BILI"},
	})
	if err != nil {
		t.Fatalf("unexpected error on approved: %v", err)
	}
	if res.Observation != "order_ok" || executed != 1 || len(gate.audits) != 1 {
		t.Fatalf("expected execution and 1 audit event, got obs=%q executed=%d audits=%d", res.Observation, executed, len(gate.audits))
	}

	// 4. NeedsCalibration -> returns predicted levels and skips execution
	gate.decision = security.DecisionNeedsCalibration
	gate.estimate = &security.ClassificationEstimate{
		Sensitivity: security.SensitivityS2,
		RiskLevel:   security.RiskR2,
		Confidence:  0.82,
		Rationale:   "involves financial trade",
	}
	res, err = mgr.Execute(context.Background(), Command{
		Action: toolName,
		Input:  map[string]interface{}{"symbol": "BILI"},
	})
	if err != nil {
		t.Fatalf("unexpected error on needs_calibration: %v", err)
	}
	if !strings.Contains(res.Observation, "S2") || !strings.Contains(res.Observation, "R2") || executed != 1 {
		t.Fatalf("expected calibration prompt with S2/R2 without executing tool, got %+v (executed=%d)", res, executed)
	}
}
