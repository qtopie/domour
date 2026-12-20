package flow

import "strings"

// InteractionKind classifies structured human-in-the-loop interaction prompts.
type InteractionKind string

const (
	InteractionApprove      InteractionKind = "approve"
	InteractionChoice       InteractionKind = "choice"
	InteractionForm         InteractionKind = "form"
	InteractionEditArtifact InteractionKind = "edit_artifact"
)

// InteractionOption defines a selectable choice presented to a human reviewer.
type InteractionOption struct {
	Value       string `json:"value"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// InteractionField defines a structured input field for form or artifact editing prompts.
type InteractionField struct {
	Name        string              `json:"name"`
	Label       string              `json:"label"`
	Type        string              `json:"type,omitempty"`
	Required    bool                `json:"required,omitempty"`
	Default     any                 `json:"default,omitempty"`
	Placeholder string              `json:"placeholder,omitempty"`
	Options     []InteractionOption `json:"options,omitempty"`
}

// InteractionSpec describes a structured human-in-the-loop interaction request rendered by a UI.
type InteractionSpec struct {
	Kind          InteractionKind     `json:"kind"`
	Title         string              `json:"title"`
	Description   string              `json:"description,omitempty"`
	Fields        []InteractionField  `json:"fields,omitempty"`
	Options       []InteractionOption `json:"options,omitempty"`
	Payload       map[string]any      `json:"payload,omitempty"`
	DefaultAction string              `json:"default_action,omitempty"`
}

// SuspendWithInteraction pauses workflow execution and attaches a structured InteractionSpec
// that the runtime emits via EventInteraction and persists in NodeData.PendingInteraction.
func SuspendWithInteraction(spec *InteractionSpec, outputs map[string]any) error {
	reason := ""
	if spec != nil {
		if strings.TrimSpace(spec.Description) != "" {
			reason = strings.TrimSpace(spec.Description)
		} else {
			reason = strings.TrimSpace(spec.Title)
		}
	}
	return &SuspendError{
		Reason:      reason,
		Outputs:     cloneAnyMap(outputs),
		Interaction: cloneInteractionSpec(spec),
	}
}

func cloneInteractionSpec(spec *InteractionSpec) *InteractionSpec {
	if spec == nil {
		return nil
	}
	cp := *spec
	if spec.Options != nil {
		cp.Options = append([]InteractionOption(nil), spec.Options...)
	}
	if spec.Fields != nil {
		cp.Fields = make([]InteractionField, len(spec.Fields))
		for i, f := range spec.Fields {
			fc := f
			if f.Options != nil {
				fc.Options = append([]InteractionOption(nil), f.Options...)
			}
			if f.Default != nil {
				fc.Default = cloneAnyValue(f.Default)
			}
			cp.Fields[i] = fc
		}
	}
	if spec.Payload != nil {
		cp.Payload = cloneAnyMap(spec.Payload)
	}
	return &cp
}
