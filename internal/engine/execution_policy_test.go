package engine

import (
	"testing"
	"time"

	"github.com/qtopie/domour/ark/spi/cognition"
	"github.com/qtopie/domour/internal/config"
)

func TestResolveModeExecutionPolicy_Precedence(t *testing.T) {
	// 1. Mode defaults differ across chat, copilot, and autopilot.
	chatDef := ResolveModeExecutionPolicy("reply", nil, nil, nil, 0)
	copilotDef := ResolveModeExecutionPolicy("copilot", nil, nil, nil, 0)
	autopilotDef := ResolveModeExecutionPolicy("autopilot", nil, nil, nil, 0)

	if chatDef.ToolIdleTimeout != 20*time.Second || chatDef.WorkflowTimeout != 3*time.Minute {
		t.Fatalf("unexpected chat defaults: %+v", chatDef)
	}
	if copilotDef.ToolIdleTimeout != 60*time.Second || copilotDef.WorkflowTimeout != 15*time.Minute {
		t.Fatalf("unexpected copilot defaults: %+v", copilotDef)
	}
	if autopilotDef.ToolHardTimeout != 0 || autopilotDef.WorkflowTimeout != 0 {
		t.Fatalf("expected autopilot hard/workflow timeouts to be 0 (caller-driven), got: %+v", autopilotDef)
	}

	// 2. Config overrides defaults (including explicit "0" to disable).
	zero := 0
	cfgPolicies := map[string]config.ExecutionPolicyConfig{
		"copilot": {
			ToolIdleTimeout:        "90s",
			ToolHardTimeout:        "0",
			SameToolTimeoutBreaker: &zero,
		},
	}
	fromCfg := ResolveModeExecutionPolicy("copilot", nil, cfgPolicies, nil, 0)
	if fromCfg.ToolIdleTimeout != 90*time.Second {
		t.Fatalf("expected config idle timeout 90s, got %s", fromCfg.ToolIdleTimeout)
	}
	if fromCfg.ToolHardTimeout != 0 {
		t.Fatalf("expected config explicit '0' to disable hard timeout, got %s", fromCfg.ToolHardTimeout)
	}
	if fromCfg.SameToolTimeoutBreaker != 0 {
		t.Fatalf("expected config explicit 0 breaker, got %d", fromCfg.SameToolTimeoutBreaker)
	}

	// 3. Request override beats config.
	reqOverride := &cognition.ModeExecutionPolicy{
		ToolIdleTimeout:        12 * time.Second,
		SameToolTimeoutBreaker: 3,
	}
	fromReq := ResolveModeExecutionPolicy("copilot", reqOverride, cfgPolicies, nil, 0)
	if fromReq.ToolIdleTimeout != 12*time.Second || fromReq.SameToolTimeoutBreaker != 3 {
		t.Fatalf("expected request override to win, got %+v", fromReq)
	}

	// 4. Per-tool explicit timeout beats everything.
	fromTool := ResolveModeExecutionPolicy("copilot", reqOverride, cfgPolicies, nil, 5)
	if fromTool.ToolHardTimeout != 5*time.Second || fromTool.ToolIdleTimeout != 5*time.Second {
		t.Fatalf("expected tool timeout 5s to cap both hard and idle, got %+v", fromTool)
	}
}
