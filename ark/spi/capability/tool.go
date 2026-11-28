package capability

import (
	"context"
	"encoding/json"
	"io"

	"github.com/qtopie/domour/ark/spi/security"
)

// ToolSpec describes a tool's identity, input schema, and optional security metadata.
type ToolSpec struct {
	Name             string                    `json:"name"`
	Description      string                    `json:"description,omitempty"`
	InputSchema      json.RawMessage           `json:"input_schema,omitempty"` // Standard JSON Schema
	Sensitivity      security.SensitivityLevel `json:"sensitivity,omitempty"`
	RiskLevel        security.RiskLevel        `json:"risk_level,omitempty"`
	RequiresApproval bool                      `json:"requires_approval,omitempty"`
}

// ToolInvoker defines the execution contract for tools.
// In-Process Go functions, local CLI sub-processes, and external MCP servers
// all conform to this boundary.
type ToolInvoker interface {
	Spec() ToolSpec
	Invoke(ctx context.Context, input json.RawMessage) (json.RawMessage, error)
	io.Closer
}
