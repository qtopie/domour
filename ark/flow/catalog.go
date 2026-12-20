package flow

import (
	"maps"
	"strings"
)

// RiskLevel classifies the side-effect or operational impact of an Action.
type RiskLevel string

const (
	RiskLow    RiskLevel = "low"
	RiskMedium RiskLevel = "medium"
	RiskHigh   RiskLevel = "high"
)

// ActionDescriptor describes a workflow Action's metadata, dynamic planning eligibility,
// and safety classification. AllowDynamic defaults to false (Fail-Closed).
type ActionDescriptor struct {
	Name            string            `json:"name"`
	Description     string            `json:"description,omitempty"`
	NodeType        NodeType          `json:"node_type,omitempty"`
	RiskLevel       RiskLevel         `json:"risk_level,omitempty"`
	RequireApproval bool              `json:"require_approval,omitempty"`
	AllowDynamic    bool              `json:"allow_dynamic,omitempty"`
	Attributes      map[string]string `json:"attributes,omitempty"`
	OutputKeys      []string          `json:"output_keys,omitempty"`
}

func cloneActionDescriptor(desc ActionDescriptor) ActionDescriptor {
	cp := desc
	if desc.Attributes != nil {
		cp.Attributes = maps.Clone(desc.Attributes)
	}
	if desc.OutputKeys != nil {
		cp.OutputKeys = append([]string(nil), desc.OutputKeys...)
	}
	return cp
}

func riskRank(level RiskLevel) int {
	switch strings.ToLower(strings.TrimSpace(string(level))) {
	case string(RiskLow):
		return 1
	case string(RiskMedium):
		return 2
	case string(RiskHigh):
		return 3
	default:
		return 0
	}
}
