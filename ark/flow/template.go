package flow

import (
	"fmt"
	"regexp"
	"strings"
)

var reTemplateVar = regexp.MustCompile(`\{\{\s*([a-zA-Z0-9_\.-]+)\s*\}\}`)

// ExpandTemplate resolves {{vars.*}}, {{inputs.*}}, {{prev.outputs.*}}, and {{<node>.outputs/inputs.*}}
// placeholders against actx. Unresolved placeholders are preserved as-is.
func ExpandTemplate(raw string, actx *ActionContext) string {
	if raw == "" || actx == nil || !strings.Contains(raw, "{{") {
		return raw
	}

	return reTemplateVar.ReplaceAllStringFunc(raw, func(match string) string {
		sub := reTemplateVar.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		expr := strings.TrimSpace(sub[1])

		if strings.HasPrefix(expr, "vars.") {
			key := strings.TrimPrefix(expr, "vars.")
			if actx.GraphVars != nil {
				if val, ok := actx.GraphVars[key]; ok {
					return val
				}
			}
			return match
		}

		if strings.HasPrefix(expr, "inputs.") {
			key := strings.TrimPrefix(expr, "inputs.")
			if actx.NodeData != nil {
				if val := lookupDotPath(actx.NodeData.Inputs, key); val != nil {
					return fmt.Sprint(val)
				}
			}
			return match
		}

		if strings.HasPrefix(expr, "prev.outputs.") {
			key := strings.TrimPrefix(expr, "prev.outputs.")
			if actx.State != nil && actx.PrevNodeID != "" {
				if prev := actx.State.Nodes[actx.PrevNodeID]; prev != nil {
					if val := lookupDotPath(prev.Outputs, key); val != nil {
						return fmt.Sprint(val)
					}
				}
			}
			return match
		}

		// <node_id>.outputs.<path> or <node_id>.inputs.<path>
		if idx := strings.IndexByte(expr, '.'); idx > 0 && actx.State != nil {
			nodeID := expr[:idx]
			rest := expr[idx+1:]
			nd := actx.State.Nodes[nodeID]
			if nd != nil {
				switch {
				case strings.HasPrefix(rest, "outputs."):
					if val := lookupDotPath(nd.Outputs, strings.TrimPrefix(rest, "outputs.")); val != nil {
						return fmt.Sprint(val)
					}
				case strings.HasPrefix(rest, "inputs."):
					if val := lookupDotPath(nd.Inputs, strings.TrimPrefix(rest, "inputs.")); val != nil {
						return fmt.Sprint(val)
					}
				case rest == "status" && nd.Status != "":
					return nd.Status
				}
			}
		}

		return match
	})
}
