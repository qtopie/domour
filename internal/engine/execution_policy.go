package engine

import (
	"strings"
	"time"

	"github.com/qtopie/domour/ark/spi/cognition"
	"github.com/qtopie/domour/internal/config"
)

// NormalizeExecutionMode maps a workflow stage or mode string to a canonical ExecutionMode.
func NormalizeExecutionMode(stage string) cognition.ExecutionMode {
	switch strings.ToLower(strings.TrimSpace(stage)) {
	case string(cognition.ModeCopilot):
		return cognition.ModeCopilot
	case string(cognition.ModeAutopilot):
		return cognition.ModeAutopilot
	default:
		return cognition.ModeChat
	}
}

// DefaultModeExecutionPolicy returns recommended baseline policies per mode.
// Callers or configs may override any field (including setting durations to 0 to disable).
func DefaultModeExecutionPolicy(mode cognition.ExecutionMode) cognition.ModeExecutionPolicy {
	switch mode {
	case cognition.ModeCopilot:
		return cognition.ModeExecutionPolicy{
			Mode:                      cognition.ModeCopilot,
			ToolIdleTimeout:           60 * time.Second,
			ToolHardTimeout:           5 * time.Minute,
			WorkflowTimeout:           15 * time.Minute,
			SameToolTimeoutBreaker:    2,
			ConsecutiveFailureBreaker: 4,
		}
	case cognition.ModeAutopilot:
		return cognition.ModeExecutionPolicy{
			Mode:                      cognition.ModeAutopilot,
			ToolIdleTimeout:           120 * time.Second,
			ToolHardTimeout:           0, // Rely on progress-aware idle watchdog & caller ctx
			WorkflowTimeout:           0, // Driven by caller ctx
			SameToolTimeoutBreaker:    3,
			ConsecutiveFailureBreaker: 5,
		}
	default:
		return cognition.ModeExecutionPolicy{
			Mode:                      cognition.ModeChat,
			ToolIdleTimeout:           20 * time.Second,
			ToolHardTimeout:           45 * time.Second,
			WorkflowTimeout:           5 * time.Minute,
			SameToolTimeoutBreaker:    2,
			ConsecutiveFailureBreaker: 3,
		}
	}
}

// ResolveModeExecutionPolicy resolves the effective policy using the 4-level precedence:
// per-tool input.timeout > WorkflowInput.Policy > DomourConfig.ExecutionPolicies[mode] > mode defaults.
func ResolveModeExecutionPolicy(
	stage string,
	reqOverride *cognition.ModeExecutionPolicy,
	cfgPolicies map[string]config.ExecutionPolicyConfig,
	runtimePolicies map[cognition.ExecutionMode]cognition.ModeExecutionPolicy,
	toolTimeoutSec float64,
) cognition.ModeExecutionPolicy {
	mode := NormalizeExecutionMode(stage)
	policy := DefaultModeExecutionPolicy(mode)

	if rp, ok := runtimePolicies[mode]; ok {
		policy = mergePolicy(policy, rp)
	}
	if cfgPolicies != nil {
		if cp, ok := cfgPolicies[string(mode)]; ok {
			policy = mergePolicyFromConfig(policy, cp)
		}
	}
	if reqOverride != nil {
		policy = mergePolicy(policy, *reqOverride)
	}
	if toolTimeoutSec > 0 {
		d := time.Duration(toolTimeoutSec * float64(time.Second))
		policy.ToolHardTimeout = d
		if policy.ToolIdleTimeout > d || policy.ToolIdleTimeout == 0 {
			policy.ToolIdleTimeout = d
		}
	}
	policy.Mode = mode
	return policy
}

func mergePolicy(base, over cognition.ModeExecutionPolicy) cognition.ModeExecutionPolicy {
	if over.ToolIdleTimeout != 0 {
		base.ToolIdleTimeout = over.ToolIdleTimeout
	}
	if over.ToolHardTimeout != 0 {
		base.ToolHardTimeout = over.ToolHardTimeout
	}
	if over.WorkflowTimeout != 0 {
		base.WorkflowTimeout = over.WorkflowTimeout
	}
	if over.SameToolTimeoutBreaker > 0 {
		base.SameToolTimeoutBreaker = over.SameToolTimeoutBreaker
	}
	if over.ConsecutiveFailureBreaker > 0 {
		base.ConsecutiveFailureBreaker = over.ConsecutiveFailureBreaker
	}
	if over.SessionResetDuration != 0 {
		base.SessionResetDuration = over.SessionResetDuration
	}
	if over.MaxTurnsBeforeReset > 0 {
		base.MaxTurnsBeforeReset = over.MaxTurnsBeforeReset
	}
	return base
}

func mergePolicyFromConfig(base cognition.ModeExecutionPolicy, cp config.ExecutionPolicyConfig) cognition.ModeExecutionPolicy {
	p := cp.ToPolicy(base.Mode)
	if cp.ToolIdleTimeout != "" {
		base.ToolIdleTimeout = p.ToolIdleTimeout
	}
	if cp.ToolHardTimeout != "" {
		base.ToolHardTimeout = p.ToolHardTimeout
	}
	if cp.WorkflowTimeout != "" {
		base.WorkflowTimeout = p.WorkflowTimeout
	}
	if cp.SameToolTimeoutBreaker != nil {
		base.SameToolTimeoutBreaker = *cp.SameToolTimeoutBreaker
	}
	if cp.ConsecutiveFailureBreaker != nil {
		base.ConsecutiveFailureBreaker = *cp.ConsecutiveFailureBreaker
	}
	if cp.SessionResetDuration != "" {
		base.SessionResetDuration = p.SessionResetDuration
	}
	if cp.MaxTurnsBeforeReset != nil {
		base.MaxTurnsBeforeReset = *cp.MaxTurnsBeforeReset
	}
	return base
}
