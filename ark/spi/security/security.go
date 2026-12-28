package security

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/qtopie/domour/ark/spi/cognition"
)

// ErrSecurityGateUnavailable is returned when a credential is requested without an active SecurityGate.
var ErrSecurityGateUnavailable = errors.New("security gate unavailable for credential request")

// SensitivityLevel classifies data sensitivity across S0..S3.
type SensitivityLevel string

const (
	SensitivityUnknown SensitivityLevel = ""
	SensitivityS0      SensitivityLevel = "S0" // Public
	SensitivityS1      SensitivityLevel = "S1" // Internal
	SensitivityS2      SensitivityLevel = "S2" // Confidential / Privacy / Financial
	SensitivityS3      SensitivityLevel = "S3" // Restricted Secrets & Credentials
)

// RiskLevel classifies the security sensitivity of an agent or plugin action.
type RiskLevel string

const (
	RiskUnknown  RiskLevel = ""
	RiskLow      RiskLevel = "low"
	RiskMedium   RiskLevel = "medium"
	RiskHigh     RiskLevel = "high"
	RiskCritical RiskLevel = "critical"

	RiskR0 = RiskLow
	RiskR1 = RiskMedium
	RiskR2 = RiskHigh
	RiskR3 = RiskCritical
)

// Code returns the canonical R0..R3 code for a RiskLevel.
func (r RiskLevel) Code() string {
	switch r {
	case RiskLow:
		return "R0"
	case RiskMedium:
		return "R1"
	case RiskHigh:
		return "R2"
	case RiskCritical:
		return "R3"
	default:
		return ""
	}
}

// Decision represents the outcome of an authorization evaluation.
type Decision string

const (
	DecisionApproved         Decision = "approved"
	DecisionDenied           Decision = "denied"
	DecisionDeferred         Decision = "deferred"
	DecisionNeedsCalibration Decision = "needs_calibration"
)

// ClassificationEstimate holds a dynamically predicted sensitivity/risk classification and rationale.
type ClassificationEstimate struct {
	Sensitivity SensitivityLevel `json:"sensitivity"`
	RiskLevel   RiskLevel        `json:"risk_level"`
	Confidence  float64          `json:"confidence"`
	Rationale   string           `json:"rationale"`
}

// ClassificationPredictor dynamically predicts data sensitivity and action risk when no policy rule exists.
type ClassificationPredictor interface {
	Predict(ctx context.Context, req AuthorizationRequest) (*ClassificationEstimate, error)
}

// AuthorizationRequest describes an action requiring security policy / human authorization.
type AuthorizationRequest struct {
	RequestID    string                 `json:"request_id"`
	Actor        string                 `json:"actor"`
	UserID       string                 `json:"user_id,omitempty"`
	FamilyID     string                 `json:"family_id,omitempty"`
	SessionID    string                 `json:"session_id,omitempty"`
	SourceID     string                 `json:"source_id"`
	Action       string                 `json:"action"`
	Scope        string                 `json:"scope,omitempty"`
	Title        string                 `json:"title"`
	Summary      string                 `json:"summary"`
	RedactedArgs map[string]string      `json:"redacted_args,omitempty"`
	Attributes   map[string]interface{} `json:"attributes,omitempty"`
	Sensitivity  SensitivityLevel       `json:"sensitivity,omitempty"`
	RiskLevel    RiskLevel              `json:"risk_level"`
	Mode         string                 `json:"mode,omitempty"`
}

// AuthorizationResult carries the decision, effective S/R levels, optional estimate, and deferred/lease refs.
type AuthorizationResult struct {
	RequestID            string                  `json:"request_id"`
	Decision             Decision                `json:"decision"`
	EffectiveSensitivity SensitivityLevel        `json:"effective_sensitivity,omitempty"`
	EffectiveRisk        RiskLevel               `json:"effective_risk,omitempty"`
	Estimate             *ClassificationEstimate `json:"estimate,omitempty"`
	LeaseID              string                  `json:"lease_id,omitempty"`
	TaskID               string                  `json:"task_id,omitempty"`
	Reason               string                  `json:"reason,omitempty"`
}

// CredentialRequest asks the host security center for a one-time sensitive credential.
type CredentialRequest struct {
	RequestID string `json:"request_id"`
	SourceID  string `json:"source_id"`
	Action    string `json:"action"`
	Title     string `json:"title"`
	Reason    string `json:"reason"`
	Scope     string `json:"scope,omitempty"`
}

// CredentialResult returns the acquired secret in memory only; Secret is excluded from JSON serialization.
type CredentialResult struct {
	RequestID string `json:"request_id"`
	Secret    string `json:"-"`
}

// AuditEvent represents a redacted, tamper-evident security audit record.
type AuditEvent struct {
	ID           string            `json:"id"`
	Timestamp    time.Time         `json:"timestamp"`
	Actor        string            `json:"actor"`
	UserID       string            `json:"user_id,omitempty"`
	FamilyID     string            `json:"family_id,omitempty"`
	SourceID     string            `json:"source_id"`
	Action       string            `json:"action"`
	Sensitivity  SensitivityLevel  `json:"sensitivity,omitempty"`
	RiskLevel    RiskLevel         `json:"risk_level"`
	Decision     Decision          `json:"decision"`
	Summary      string            `json:"summary"`
	RedactedArgs map[string]string `json:"redacted_args,omitempty"`
	LeaseID      string            `json:"lease_id,omitempty"`
	TaskID       string            `json:"task_id,omitempty"`
}

// SecurityGate is the host-provided SPI for unified authorization, credential prompting, and auditing.
type SecurityGate interface {
	Authorize(ctx context.Context, req AuthorizationRequest) (*AuthorizationResult, error)
	RequestCredential(ctx context.Context, req CredentialRequest) (*CredentialResult, error)
	RecordAudit(ctx context.Context, ev AuditEvent) error
}

// NoopSecurityGate is the default standalone fallback when no host SecurityGate is injected.
type NoopSecurityGate struct{}

func (NoopSecurityGate) Authorize(_ context.Context, req AuthorizationRequest) (*AuthorizationResult, error) {
	return &AuthorizationResult{
		RequestID: req.RequestID,
		Decision:  DecisionApproved,
		Reason:    "noop security gate default allow",
	}, nil
}

func (NoopSecurityGate) RequestCredential(_ context.Context, _ CredentialRequest) (*CredentialResult, error) {
	return nil, ErrSecurityGateUnavailable
}

func (NoopSecurityGate) RecordAudit(_ context.Context, _ AuditEvent) error {
	return nil
}

var sensitiveKeyTokens = []string{
	"password",
	"passwd",
	"pwd",
	"secret",
	"token",
	"key",
	"credential",
	"auth",
}

func isSensitiveKey(k string) bool {
	lower := strings.ToLower(k)
	for _, tok := range sensitiveKeyTokens {
		if strings.Contains(lower, tok) {
			return true
		}
	}
	return false
}

// RedactArgs clones and stringifies tool arguments while masking sensitive keys.
func RedactArgs(args map[string]interface{}) map[string]string {
	if len(args) == 0 {
		return nil
	}
	out := make(map[string]string, len(args))
	for k, v := range args {
		if isSensitiveKey(k) {
			out[k] = "[REDACTED]"
		} else {
			out[k] = fmt.Sprintf("%v", v)
		}
	}
	return out
}

// RedactArgsForSensitivity masks tool arguments according to the effective sensitivity level.
// For levels below S2 (or unknown), it behaves identically to RedactArgs.
// For S2/S3, secret-like keys remain "[REDACTED]" and all other values are replaced with
// "[REDACTED:<level> len=<rune count>]".
func RedactArgsForSensitivity(args map[string]interface{}, level SensitivityLevel) map[string]string {
	norm := NormalizeSensitivity(string(level))
	if norm != SensitivityS2 && norm != SensitivityS3 {
		return RedactArgs(args)
	}
	if len(args) == 0 {
		return nil
	}
	out := make(map[string]string, len(args))
	for k, v := range args {
		if isSensitiveKey(k) {
			out[k] = "[REDACTED]"
		} else {
			s := fmt.Sprintf("%v", v)
			out[k] = fmt.Sprintf("[REDACTED:%s len=%d]", norm, utf8.RuneCountInString(s))
		}
	}
	return out
}

// ApprovalGateAdapter bridges cognition.ApprovalGate onto a unified SecurityGate.
type ApprovalGateAdapter struct {
	gate SecurityGate
}

// NewApprovalGateAdapter creates a cognition.ApprovalGate backed by SecurityGate.
func NewApprovalGateAdapter(gate SecurityGate) *ApprovalGateAdapter {
	return &ApprovalGateAdapter{gate: gate}
}

func (a *ApprovalGateAdapter) RequestApproval(ctx context.Context, proposal cognition.RemediationProposal) (string, error) {
	if a == nil || a.gate == nil {
		return "", ErrSecurityGateUnavailable
	}
	res, err := a.gate.Authorize(ctx, AuthorizationRequest{
		RequestID:    fmt.Sprintf("cog-%d", time.Now().UnixNano()),
		Actor:        "agent",
		SourceID:     "domour.cognition",
		Action:       proposal.Action,
		Title:        proposal.Title,
		Summary:      proposal.Description,
		RedactedArgs: RedactArgs(proposal.Params),
		RiskLevel:    RiskHigh,
	})
	if err != nil {
		return "", err
	}
	if res.Decision == DecisionDenied {
		return "", fmt.Errorf("remediation denied: %s", res.Reason)
	}
	return res.TaskID, nil
}
