package flow

import (
	"context"
	"fmt"
	"time"
)

// WebMCPHandler handles interactive client-side tool calls triggered during workflow execution.
type WebMCPHandler func(ctx context.Context, toolName string, args map[string]any) (map[string]any, error)

// WebMCPAction bridges workflow nodes with interactive WebMCP client tools.
// It is fail-closed: if no handler is configured, Execute returns an error rather than approving.
type WebMCPAction struct {
	handler WebMCPHandler
	timeout time.Duration
}

// NewWebMCPAction creates a WebMCPAction with the given handler.
func NewWebMCPAction(handler WebMCPHandler) *WebMCPAction {
	return &WebMCPAction{
		handler: handler,
		timeout: 30 * time.Second,
	}
}

// Execute emits an interaction event and delegates to the configured WebMCPHandler.
func (a *WebMCPAction) Execute(actx *ActionContext) (map[string]any, error) {
	if actx == nil {
		return nil, fmt.Errorf("webmcp action requires non-nil ActionContext")
	}

	toolName := "flow_request_human_approval"
	if actx.Node != nil && actx.Node.Attributes != nil {
		if t, ok := actx.Node.Attributes["tool_name"]; ok && t != "" {
			toolName = t
		}
	} else if actx.NodeData != nil && actx.NodeData.Inputs != nil {
		if t, ok := actx.NodeData.Inputs["tool_name"].(string); ok && t != "" {
			toolName = t
		}
	}

	nodeID := ""
	if actx.Node != nil {
		nodeID = actx.Node.ID
	}

	actx.Log(fmt.Sprintf("[WebMCP] Invoking tool %s for node %s", toolName, nodeID))
	if actx.Emitter != nil {
		actx.Emitter.Emit(WorkflowEvent{
			RunID:   actx.RunID,
			NodeID:  nodeID,
			Type:    EventInteraction,
			Level:   "info",
			Message: fmt.Sprintf("WebMCP tool %s interaction required", toolName),
			Data: map[string]any{
				"tool_name": toolName,
				"node_id":   nodeID,
			},
		})
	}

	if a.handler == nil {
		return nil, fmt.Errorf("webmcp handler not configured for tool %q on node %q", toolName, nodeID)
	}

	timeout := a.timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(actx.Context, timeout)
	defer cancel()

	args := map[string]any{
		"node_id": nodeID,
	}
	if actx.NodeData != nil && actx.NodeData.Inputs != nil {
		for k, v := range actx.NodeData.Inputs {
			args[k] = v
		}
	}
	if actx.Node != nil && actx.Node.Attributes != nil {
		for k, v := range actx.Node.Attributes {
			args[k] = v
		}
	}
	return a.handler(ctx, toolName, args)
}
