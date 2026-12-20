package schema

import (
	"encoding/json"
	"maps"
	"sort"
)

// DataType represents a JSON Schema primitive or composite type for tool parameters.
type DataType string

const (
	String  DataType = "string"
	Integer DataType = "integer"
	Number  DataType = "number"
	Boolean DataType = "boolean"
	Array   DataType = "array"
	Object  DataType = "object"
)

// ParameterInfo describes a single tool parameter in code-defined schemas.
type ParameterInfo struct {
	Type      DataType                  `json:"type"`
	Desc      string                    `json:"desc,omitempty"`
	Enum      []string                  `json:"enum,omitempty"`
	Required  bool                      `json:"required,omitempty"`
	SubParams map[string]*ParameterInfo `json:"sub_params,omitempty"`
	ElemInfo  *ParameterInfo            `json:"elem_info,omitempty"`
}

// ToolInfo describes a callable tool and its parameter schema.
type ToolInfo struct {
	Name        string       `json:"name"`
	Desc        string       `json:"desc,omitempty"`
	ParamsOneOf *ParamsOneOf `json:"params,omitempty"`
}

// ParamsOneOf holds tool parameter definitions either as typed ParameterInfo
// entries or as a lossless raw JSON Schema map (for example from MCP servers).
type ParamsOneOf struct {
	params    map[string]*ParameterInfo
	rawSchema map[string]any
}

// NewParamsOneOfByParams constructs a ParamsOneOf from typed parameter definitions.
func NewParamsOneOfByParams(params map[string]*ParameterInfo) *ParamsOneOf {
	cloned := make(map[string]*ParameterInfo, len(params))
	for k, v := range params {
		cloned[k] = cloneParameterInfo(v)
	}
	return &ParamsOneOf{params: cloned}
}

// NewParamsOneOfByJSONSchema constructs a ParamsOneOf by preserving a raw JSON Schema map.
func NewParamsOneOfByJSONSchema(raw map[string]any) *ParamsOneOf {
	if raw == nil {
		return nil
	}
	return &ParamsOneOf{rawSchema: deepCopyMap(raw)}
}

// ToJSONSchema converts the parameter definition into a deep-copied standard JSON Schema object.
func (p *ParamsOneOf) ToJSONSchema() (map[string]any, error) {
	if p == nil {
		return nil, nil
	}
	if p.rawSchema != nil {
		copied := deepCopyMap(p.rawSchema)
		if _, hasType := copied["type"]; !hasType {
			if _, hasProps := copied["properties"]; hasProps {
				copied["type"] = "object"
			}
		}
		return copied, nil
	}
	return paramsMapToJSONSchema(p.params), nil
}

// MarshalJSON serializes ParamsOneOf as a standard JSON Schema object.
func (p *ParamsOneOf) MarshalJSON() ([]byte, error) {
	js, err := p.ToJSONSchema()
	if err != nil {
		return nil, err
	}
	if js == nil {
		return []byte("null"), nil
	}
	return json.Marshal(js)
}

// UnmarshalJSON deserializes a standard JSON Schema object into ParamsOneOf.
func (p *ParamsOneOf) UnmarshalJSON(data []byte) error {
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.params = nil
	p.rawSchema = deepCopyMap(raw)
	return nil
}

func paramsMapToJSONSchema(params map[string]*ParameterInfo) map[string]any {
	props := make(map[string]any, len(params))
	var required []string

	for name, info := range params {
		if info == nil {
			continue
		}
		props[name] = parameterInfoToJSONSchema(info)
		if info.Required {
			required = append(required, name)
		}
	}

	out := map[string]any{
		"type":       "object",
		"properties": props,
	}
	if len(required) > 0 {
		sort.Strings(required)
		out["required"] = required
	}
	return out
}

func parameterInfoToJSONSchema(info *ParameterInfo) map[string]any {
	out := make(map[string]any)
	if info.Type != "" {
		out["type"] = string(info.Type)
	} else {
		out["type"] = string(String)
	}
	if info.Desc != "" {
		out["description"] = info.Desc
	}
	if len(info.Enum) > 0 {
		enumCopy := append([]string(nil), info.Enum...)
		out["enum"] = enumCopy
	}
	if info.Type == Array && info.ElemInfo != nil {
		out["items"] = parameterInfoToJSONSchema(info.ElemInfo)
	}
	if (info.Type == Object || len(info.SubParams) > 0) && len(info.SubParams) > 0 {
		subSchema := paramsMapToJSONSchema(info.SubParams)
		out["properties"] = subSchema["properties"]
		if req, ok := subSchema["required"]; ok {
			out["required"] = req
		}
	}
	return out
}

func cloneParameterInfo(info *ParameterInfo) *ParameterInfo {
	if info == nil {
		return nil
	}
	cp := *info
	if info.Enum != nil {
		cp.Enum = append([]string(nil), info.Enum...)
	}
	if info.ElemInfo != nil {
		cp.ElemInfo = cloneParameterInfo(info.ElemInfo)
	}
	if info.SubParams != nil {
		cp.SubParams = make(map[string]*ParameterInfo, len(info.SubParams))
		for k, v := range info.SubParams {
			cp.SubParams[k] = cloneParameterInfo(v)
		}
	}
	return &cp
}

func deepCopyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = deepCopyValue(v)
	}
	return out
}

func deepCopyValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return deepCopyMap(val)
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = deepCopyValue(item)
		}
		return out
	case []string:
		return append([]string(nil), val...)
	case map[string]string:
		return maps.Clone(val)
	default:
		return val
	}
}
