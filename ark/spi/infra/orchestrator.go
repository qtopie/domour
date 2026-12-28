package infra

import (
	"context"

	"github.com/qtopie/domour/ark/schema"
	"github.com/qtopie/domour/ark/spi/cognition"
)

// WorkflowState represents the execution status and output message of a workflow.
type WorkflowState struct {
	Status string          `json:"status"` // "running", "completed", "failed"
	Result *schema.Message `json:"result,omitempty"`
	Err    error           `json:"error,omitempty"`
}

// WorkflowInput defines the neutral execution parameters for an agent workflow run.
type WorkflowInput struct {
	SessionID   string                         `json:"session_id"`
	Workspace   string                         `json:"workspace,omitempty"`
	Messages    []*schema.Message              `json:"messages"`
	Provider    string                         `json:"provider"`
	Model       string                         `json:"model"`
	StreamFinal bool                           `json:"stream_final"`
	Stage       string                         `json:"stage"`
	Reasoning           string                         `json:"reasoning,omitempty"`
	RequiredSensitivity string                         `json:"required_sensitivity,omitempty"`
	Policy              *cognition.ModeExecutionPolicy `json:"policy,omitempty"`
	Meta        map[string]string              `json:"meta,omitempty"`
}

// AgentOrchestrator defines the engine interface for orchestrating agent workflows.
type AgentOrchestrator interface {
	StartWorkflow(ctx context.Context, workflowID string, input any) (string, error)
	GetWorkflowStatus(ctx context.Context, workflowID string) (*WorkflowState, error)
	WaitForWorkflow(ctx context.Context, workflowID string) (*WorkflowState, error)
	EventBus() EventBus
}

// CancellableOrchestrator is an optional extension for orchestrators that support
// propagating explicit cancellation to in-flight workflows and tool executions.
type CancellableOrchestrator interface {
	CancelWorkflow(workflowID string) error
}
