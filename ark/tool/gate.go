package tool

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/qtopie/domour/ark/spi/security"
)

// ErrToolNotFound is returned when a public tool is unknown or has no executable Act.
var ErrToolNotFound = errors.New("public tool not available")

// GateDecision is the outcome of a gated tool invocation.
type GateDecision string

const (
	GateExecuted         GateDecision = "executed"
	GateDenied           GateDecision = "denied"
	GateDeferred         GateDecision = "deferred"
	GateNeedsCalibration GateDecision = "needs_calibration"
)

// InvokeRequest describes a single gated tool invocation.
type InvokeRequest struct {
	Name  string
	Input map[string]interface{}
	// Actor identifies the caller for authorization and audit (defaults to UserID or "agent").
	Actor    string
	UserID   string
	FamilyID string
}

// GateResult is the structured outcome of InvokeWithGate. Denied, Deferred and
// NeedsCalibration are normal results (not errors) so callers can render them.
type GateResult struct {
	Decision GateDecision
	Output   string
	TaskID   string
	Reason   string
	Estimate *security.ClassificationEstimate
}

// RequiresAuthorization reports whether invoking t must pass through the SecurityGate.
func RequiresAuthorization(t Tool) bool {
	return t.RequiresApproval ||
		t.RiskLevel == security.RiskHigh ||
		t.RiskLevel == security.RiskCritical ||
		t.Sensitivity == security.SensitivityS2 ||
		t.Sensitivity == security.SensitivityS3 ||
		(t.RiskLevel == security.RiskUnknown && t.Sensitivity == security.SensitivityUnknown)
}

// InvokeWithGate is the single enforcement point for executing a public tool:
// authorization decision, execution, and audit. Both the ReAct tool path and
// external invokers (e.g. host OnInvoke) must use it so policy cannot diverge.
// When no SecurityGate is injected the call passes through (standalone mode).
func InvokeWithGate(ctx context.Context, req InvokeRequest) (*GateResult, error) {
	current, ok := Get(req.Name)
	if !ok || current.Act == nil {
		return nil, fmt.Errorf("%w: %q", ErrToolNotFound, req.Name)
	}
	userID := req.UserID
	familyID := req.FamilyID
	if id, ok := security.IdentityFromContext(ctx); ok {
		if userID == "" {
			userID = id.UserID
		}
		if familyID == "" {
			familyID = id.FamilyID
		}
	}
	actor := req.Actor
	if actor == "" {
		if userID != "" {
			actor = userID
		} else {
			actor = "agent"
		}
	}
	input := req.Input
	if input == nil {
		input = map[string]interface{}{}
	}

	needsAuth := RequiresAuthorization(current)
	gate := GetSecurityGate()
	effectiveRisk, effectiveSens := current.RiskLevel, current.Sensitivity
	var leaseID string

	if pc, hasPrivacy := security.PrivacyContextFromContext(ctx); hasPrivacy && pc.ModelClearance != "" {
		toolSens := current.Sensitivity
		unknownInStrict := toolSens == security.SensitivityUnknown && pc.RequiredLevel.Rank() >= security.SensitivityS2.Rank()
		underCleared := toolSens != security.SensitivityUnknown && !pc.ModelClearance.Allows(toolSens)
		if unknownInStrict || underCleared {
			reason := fmt.Sprintf("tool %s sensitivity exceeds active model clearance", req.Name)
			reqLvl := toolSens
			if unknownInStrict {
				reason = fmt.Sprintf("unclassified tool %s blocked in strict privacy mode", req.Name)
				reqLvl = pc.RequiredLevel
			}
			return denyForClearance(ctx, gate, current, req, actor, userID, familyID, input, pc, reqLvl, toolSens, reason), nil
		}
	}

	if needsAuth && gate != nil {
		srcID := current.SourceID
		if srcID == "" {
			srcID = "domour.tool"
		}
		res, err := gate.Authorize(ctx, security.AuthorizationRequest{
			RequestID:    fmt.Sprintf("tool-%d", time.Now().UnixNano()),
			Actor:        actor,
			UserID:       userID,
			FamilyID:     familyID,
			SourceID:     srcID,
			Action:       req.Name,
			Scope:        fmt.Sprintf("%s:%s", srcID, req.Name),
			Title:        fmt.Sprintf("Agent 请求执行工具: %s", req.Name),
			Summary:      current.Description,
			RedactedArgs: security.RedactArgs(input),
			Attributes:   input,
			Sensitivity:  current.Sensitivity,
			RiskLevel:    current.RiskLevel,
		})
		if err != nil {
			return nil, fmt.Errorf("security authorization failed for %s: %w", req.Name, err)
		}
		if res != nil {
			if res.EffectiveRisk != "" {
				effectiveRisk = res.EffectiveRisk
			}
			if res.EffectiveSensitivity != "" {
				effectiveSens = res.EffectiveSensitivity
			}
			leaseID = res.LeaseID
			switch res.Decision {
			case security.DecisionDenied:
				return &GateResult{Decision: GateDenied, Reason: res.Reason}, nil
			case security.DecisionDeferred:
				return &GateResult{Decision: GateDeferred, TaskID: res.TaskID, Reason: res.Reason}, nil
			case security.DecisionNeedsCalibration:
				return &GateResult{Decision: GateNeedsCalibration, Reason: res.Reason, Estimate: res.Estimate}, nil
			}
		}
	}

	// SPEC-PRIVACY-011: Re-check model clearance after authorization resolves effectiveSens
	// (e.g. calibrated policy rule or dynamic heuristic prediction) so under-cleared models
	// cannot execute escalated tools or monotonically taint the session.
	if pc, hasPrivacy := security.PrivacyContextFromContext(ctx); hasPrivacy && pc.ModelClearance != "" {
		if norm := security.NormalizeSensitivity(string(effectiveSens)); norm != security.SensitivityUnknown && !pc.ModelClearance.Allows(norm) {
			reason := fmt.Sprintf("tool %s effective sensitivity exceeds active model clearance", req.Name)
			return denyForClearance(ctx, gate, current, req, actor, userID, familyID, input, pc, norm, norm, reason), nil
		}
	}

	out, err := current.Act(ctx, input)
	if err != nil {
		return nil, err
	}
	if effectiveSens != security.SensitivityUnknown {
		security.NotifyTaint(ctx, effectiveSens)
	}
	if needsAuth && gate != nil {
		_ = gate.RecordAudit(ctx, security.AuditEvent{
			ID:           fmt.Sprintf("audit-%d", time.Now().UnixNano()),
			Timestamp:    time.Now(),
			Actor:        actor,
			UserID:       userID,
			FamilyID:     familyID,
			SourceID:     current.SourceID,
			Action:       req.Name,
			Sensitivity:  effectiveSens,
			RiskLevel:    effectiveRisk,
			Decision:     security.DecisionApproved,
			Summary:      fmt.Sprintf("Agent tool %s executed", req.Name),
			RedactedArgs: security.RedactArgsForSensitivity(input, effectiveSens),
			LeaseID:      leaseID,
		})
	}
	return &GateResult{Decision: GateExecuted, Output: out}, nil
}

func denyForClearance(
	ctx context.Context,
	gate security.SecurityGate,
	current Tool,
	req InvokeRequest,
	actor, userID, familyID string,
	input map[string]interface{},
	pc security.PrivacyContext,
	reqLvl, auditSens security.SensitivityLevel,
	reason string,
) *GateResult {
	violation := &security.PrivacyViolationError{
		RequiredLevel:  reqLvl,
		Provider:       pc.Provider,
		Model:          pc.Model,
		ModelClearance: pc.ModelClearance,
		Locality:       pc.Locality,
		Reason:         reason,
		Hint:           "switch to a higher-clearance or self-hosted model, or tag the provider max_sensitivity",
	}
	slog.WarnContext(ctx, "tool blocked by privacy clearance gate",
		slog.String("tool", req.Name),
		slog.String("required_level", string(reqLvl)),
		slog.String("model_clearance", string(pc.ModelClearance)),
		slog.String("provider", pc.Provider),
		slog.String("model", pc.Model),
	)
	if gate != nil {
		_ = gate.RecordAudit(ctx, security.AuditEvent{
			ID:           fmt.Sprintf("audit-%d", time.Now().UnixNano()),
			Timestamp:    time.Now(),
			Actor:        actor,
			UserID:       userID,
			FamilyID:     familyID,
			SourceID:     current.SourceID,
			Action:       req.Name,
			Sensitivity:  auditSens,
			RiskLevel:    current.RiskLevel,
			Decision:     security.DecisionDenied,
			Summary:      fmt.Sprintf("Privacy clearance denied for tool %s (required=%s, model_clearance=%s)", req.Name, reqLvl, pc.ModelClearance),
			RedactedArgs: security.RedactArgsForSensitivity(input, reqLvl),
		})
	}
	return &GateResult{Decision: GateDenied, Reason: violation.Error()}
}
