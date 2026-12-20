package schema

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestParamsOneOfByParams_ToJSONSchema(t *testing.T) {
	t.Parallel()

	p := NewParamsOneOfByParams(map[string]*ParameterInfo{
		"path": {
			Type:     String,
			Desc:     "File path",
			Required: true,
		},
		"mode": {
			Type:     String,
			Enum:     []string{"fast", "deep"},
			Required: true,
		},
		"edits": {
			Type: Array,
			ElemInfo: &ParameterInfo{
				Type: Object,
				SubParams: map[string]*ParameterInfo{
					"old": {Type: String, Required: true},
					"new": {Type: String, Required: true},
				},
			},
		},
	})

	js, err := p.ToJSONSchema()
	if err != nil {
		t.Fatalf("ToJSONSchema error = %v", err)
	}
	if js["type"] != "object" {
		t.Fatalf("type = %v, want object", js["type"])
	}
	req, ok := js["required"].([]string)
	if !ok || !reflect.DeepEqual(req, []string{"mode", "path"}) {
		t.Fatalf("required = %#v, want [mode path]", js["required"])
	}
	props := js["properties"].(map[string]any)
	edits := props["edits"].(map[string]any)
	items := edits["items"].(map[string]any)
	itemReq := items["required"].([]string)
	if !reflect.DeepEqual(itemReq, []string{"new", "old"}) {
		t.Fatalf("items.required = %#v, want [new old]", itemReq)
	}
}

func TestParamsOneOfByJSONSchema_LosslessAndRoundTrip(t *testing.T) {
	t.Parallel()

	raw := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"target": map[string]any{
				"anyOf": []any{
					map[string]any{"type": "string"},
					map[string]any{"type": "integer"},
				},
			},
		},
		"required": []any{"target"},
	}

	p := NewParamsOneOfByJSONSchema(raw)
	// Mutating original map must not affect ParamsOneOf.
	raw["additionalProperties"] = true

	js, err := p.ToJSONSchema()
	if err != nil {
		t.Fatalf("ToJSONSchema error = %v", err)
	}
	if js["additionalProperties"] != false {
		t.Fatalf("additionalProperties = %v, want false", js["additionalProperties"])
	}

	encoded, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("json.Marshal error = %v", err)
	}
	var decoded ParamsOneOf
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("json.Unmarshal error = %v", err)
	}
	roundTripped, err := decoded.ToJSONSchema()
	if err != nil {
		t.Fatalf("roundTripped ToJSONSchema error = %v", err)
	}
	props := roundTripped["properties"].(map[string]any)
	target := props["target"].(map[string]any)
	if _, hasAnyOf := target["anyOf"]; !hasAnyOf {
		t.Fatalf("expected anyOf to survive JSON round-trip: %#v", target)
	}
}
