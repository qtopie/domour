package tool

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/qtopie/domour/ark/spi/capability"
	"github.com/qtopie/domour/ark/spi/security"
	publictool "github.com/qtopie/domour/ark/tool"
	"github.com/qtopie/domour/internal/bionic/tool/copilot"
)

// SandboxPolicy controls built-in workspace boundary and dangerous-command enforcement.
type SandboxPolicy = capability.SandboxPolicy

// DefaultSandboxPolicy returns the default sandbox policy with both workspace
// boundary enforcement and dangerous-command blocking enabled.
func DefaultSandboxPolicy() SandboxPolicy {
	return capability.DefaultSandboxPolicy()
}

// WithSandboxPolicy configures the Manager's SandboxPolicy.
func WithSandboxPolicy(policy SandboxPolicy) ManagerOption {
	return func(m *Manager) {
		m.sandboxPolicy = policy
	}
}

// WithSecurityGate injects a SecurityGate used to authorize and audit built-in tools.
func WithSecurityGate(gate security.SecurityGate) ManagerOption {
	return func(m *Manager) {
		m.securityGate = gate
	}
}

// SetSandboxPolicy updates the Manager's SandboxPolicy at runtime.
func (m *Manager) SetSandboxPolicy(policy SandboxPolicy) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sandboxPolicy = policy
}

// SetSecurityGate updates the Manager's SecurityGate at runtime.
func (m *Manager) SetSecurityGate(gate security.SecurityGate) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.securityGate = gate
}

func (m *Manager) activeSecurityGate() security.SecurityGate {
	m.mu.Lock()
	g := m.securityGate
	m.mu.Unlock()
	if g != nil {
		return g
	}
	return publictool.GetSecurityGate()
}

func checkDangerousCommand(cmdStr string, extraDeny []string) (string, bool) {
	return copilot.MatchDangerousCommand(cmdStr, extraDeny)
}

// resolveRealPathWithMissing resolves symlinks on the deepest existing ancestor
// so non-existent child targets under a symlink escaping the workspace are caught.
func resolveRealPathWithMissing(absPath string) string {
	cleaned := filepath.Clean(absPath)
	var tail []string
	cur := cleaned
	for {
		if _, err := os.Lstat(cur); err == nil {
			realCur, evalErr := filepath.EvalSymlinks(cur)
			if evalErr != nil {
				realCur = cur
			}
			for i := len(tail) - 1; i >= 0; i-- {
				realCur = filepath.Join(realCur, tail[i])
			}
			return realCur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return cleaned
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func enforceWorkspaceBoundary(workspace, rawTarget string) error {
	ws := strings.TrimSpace(workspace)
	if ws == "" {
		return nil
	}
	absWS, err := filepath.Abs(ws)
	if err != nil {
		return fmt.Errorf("sandbox: invalid workspace path %q: %w", ws, err)
	}
	realWS := resolveRealPathWithMissing(absWS)

	target := strings.TrimSpace(rawTarget)
	if target == "" {
		return nil
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(absWS, target)
	}
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return fmt.Errorf("sandbox: invalid target path %q: %w", rawTarget, err)
	}
	realTarget := resolveRealPathWithMissing(absTarget)

	rel, err := filepath.Rel(realWS, realTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("sandbox violation: path %q escapes workspace %q", rawTarget, workspace)
	}
	return nil
}

func (m *Manager) enforceSandbox(command Command) error {
	m.mu.Lock()
	policy := m.sandboxPolicy
	m.mu.Unlock()

	if policy.WorkspaceSandbox {
		ws := strings.TrimSpace(command.Meta["workspace"])
		if ws != "" {
			switch command.Action {
			case "read_file", "write_file", "edit_file", "edit_file_lines", "list_dir":
				if p, _ := command.Input["path"].(string); strings.TrimSpace(p) != "" {
					if err := enforceWorkspaceBoundary(ws, p); err != nil {
						return err
					}
				}
			case "find_files", "grep_search", "run_command":
				if d, _ := command.Input["dir"].(string); strings.TrimSpace(d) != "" {
					if err := enforceWorkspaceBoundary(ws, d); err != nil {
						return err
					}
				}
			case "run_agentic_cli":
				if d, _ := command.Input["workspace"].(string); strings.TrimSpace(d) != "" {
					if err := enforceWorkspaceBoundary(ws, d); err != nil {
						return err
					}
				}
			}
		}
	}

	if policy.BlockDangerousCommands {
		switch command.Action {
		case "run_command":
			if cmdStr, _ := command.Input["command"].(string); cmdStr != "" {
				if reason, blocked := checkDangerousCommand(cmdStr, policy.DenyCommandPatterns); blocked {
					return fmt.Errorf("sandbox violation: %s", reason)
				}
			}
		case "run_agentic_cli":
			if prompt, _ := command.Input["prompt"].(string); prompt != "" {
				if reason, blocked := checkDangerousCommand(prompt, policy.DenyCommandPatterns); blocked {
					return fmt.Errorf("sandbox violation: %s", reason)
				}
			}
		}
	}

	return nil
}

func builtinToolRiskProfile(name string) (requiresAuth bool, sens security.SensitivityLevel, risk security.RiskLevel) {
	switch name {
	case "run_command", "run_agentic_cli", "delegate_copilot":
		return true, security.SensitivityS1, security.RiskHigh
	case "write_file", "edit_file", "edit_file_lines", "manage_task":
		return true, security.SensitivityS1, security.RiskMedium
	default:
		return false, security.SensitivityS0, security.RiskLow
	}
}

func (m *Manager) authorizeBuiltinWithGate(ctx context.Context, state *toolState, command Command) (early *Result, auditFn func(execErr error), err error) {
	if state.isPublic {
		return nil, nil, nil
	}
	gate := m.activeSecurityGate()
	if gate == nil {
		return nil, nil, nil
	}
	requiresAuth, sens, risk := builtinToolRiskProfile(command.Action)
	if !requiresAuth {
		return nil, nil, nil
	}

	input := command.Input
	if input == nil {
		input = map[string]interface{}{}
	}
	authRes, authErr := gate.Authorize(ctx, security.AuthorizationRequest{
		RequestID:    fmt.Sprintf("builtin-%d", time.Now().UnixNano()),
		Actor:        "agent",
		SourceID:     "domour.builtin",
		Action:       command.Action,
		Scope:        fmt.Sprintf("domour.builtin:%s", command.Action),
		Title:        fmt.Sprintf("Agent 请求执行内置工具: %s", command.Action),
		Summary:      state.spec.Description,
		RedactedArgs: security.RedactArgs(input),
		Attributes:   input,
		Sensitivity:  sens,
		RiskLevel:    risk,
	})
	if authErr != nil {
		return nil, nil, fmt.Errorf("security authorization failed for %s: %w", command.Action, authErr)
	}

	var leaseID string
	if authRes != nil {
		if authRes.EffectiveRisk != "" {
			risk = authRes.EffectiveRisk
		}
		if authRes.EffectiveSensitivity != "" {
			sens = authRes.EffectiveSensitivity
		}
		leaseID = authRes.LeaseID
		switch authRes.Decision {
		case security.DecisionDenied:
			return nil, nil, fmt.Errorf("security authorization denied for %s: %s", command.Action, authRes.Reason)
		case security.DecisionDeferred:
			return &Result{
				CommandID:   firstNonEmpty(strings.TrimSpace(command.ID), command.Action),
				Observation: fmt.Sprintf("操作已提交异步审批（TaskID: %s），等待人工批准后执行。", authRes.TaskID),
				Done:        true,
				Meta: map[string]string{
					"deferred": "true",
					"task_id":  authRes.TaskID,
				},
			}, nil, nil
		case security.DecisionNeedsCalibration:
			predSummary := "未知等级"
			rationale := authRes.Reason
			if authRes.Estimate != nil {
				predSummary = fmt.Sprintf("数据敏感度 %s / 动作风险 %s (%s)", authRes.Estimate.Sensitivity, authRes.Estimate.RiskLevel.Code(), authRes.Estimate.RiskLevel)
				if authRes.Estimate.Rationale != "" {
					rationale = authRes.Estimate.Rationale
				}
			}
			return &Result{
				CommandID:   firstNonEmpty(strings.TrimSpace(command.ID), command.Action),
				Observation: fmt.Sprintf("工具 %s 尚未完成安全分级标定，系统预测：%s。依据：%s。请先向用户确认合适的数据敏感度(S0~S3)、动作风险(R0~R3)与授权策略并校准保存后再重试。", command.Action, predSummary, rationale),
				Done:        true,
			}, nil, nil
		}
	}

	auditFn = func(execErr error) {
		outcome := "success"
		if execErr != nil {
			outcome = "error"
		}
		_ = gate.RecordAudit(ctx, security.AuditEvent{
			ID:           fmt.Sprintf("audit-%d", time.Now().UnixNano()),
			Timestamp:    time.Now().UTC(),
			Actor:        "agent",
			SourceID:     "domour.builtin",
			Action:       command.Action,
			Sensitivity:  sens,
			RiskLevel:    risk,
			Decision:     security.DecisionApproved,
			Summary:      fmt.Sprintf("builtin tool %s (%s)", command.Action, outcome),
			LeaseID:      leaseID,
			RedactedArgs: security.RedactArgs(input),
		})
	}
	return nil, auditFn, nil
}
