package d2

import (
	"fmt"
	"sort"
	"strings"

	"github.com/qtopie/domour/ark/flow"
)

// Render serializes a validated *flow.Graph into deterministic D2 workflow text
// that round-trips cleanly through Parse and compiles with the d2 CLI.
func Render(g *flow.Graph) (string, error) {
	if err := g.Validate(); err != nil {
		return "", err
	}

	var b strings.Builder
	b.WriteString("direction: right\n")

	if len(g.Vars) > 0 {
		b.WriteString("\nvars: {\n")
		keys := make([]string, 0, len(g.Vars))
		for k := range g.Vars {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "  %s: %s\n", k, quoteD2Value(g.Vars[k]))
		}
		b.WriteString("}\n")
	}

	for _, id := range orderedNodeIDs(g) {
		n := g.Nodes[id]
		if n == nil {
			continue
		}
		label := n.Label
		if label == "" {
			label = n.ID
		}
		nodeType := n.Type
		if nodeType == "" {
			nodeType = flow.NodeTypeDefault
		}

		fmt.Fprintf(&b, "\n%s: %s {\n", n.ID, quoteD2Value(label))
		fmt.Fprintf(&b, "  class: %s\n", nodeType)
		if strings.TrimSpace(n.Shape) != "" {
			fmt.Fprintf(&b, "  shape: %s\n", quoteD2Value(n.Shape))
		}
		if len(n.Attributes) > 0 {
			attrKeys := make([]string, 0, len(n.Attributes))
			for k := range n.Attributes {
				if k == "class" || k == "shape" {
					continue
				}
				attrKeys = append(attrKeys, k)
			}
			sort.Strings(attrKeys)
			for _, k := range attrKeys {
				fmt.Fprintf(&b, "  %s: %s\n", k, quoteD2Value(n.Attributes[k]))
			}
		}
		b.WriteString("}\n")
	}

	if len(g.Edges) > 0 {
		b.WriteString("\n")
		for _, edge := range g.Edges {
			if edge == nil {
				continue
			}
			cond := strings.TrimSpace(edge.Condition)
			if cond == "" {
				fmt.Fprintf(&b, "%s -> %s\n", edge.From, edge.To)
			} else {
				fmt.Fprintf(&b, "%s -> %s: %s\n", edge.From, edge.To, quoteD2Value(cond))
			}
		}
	}

	return b.String(), nil
}

func orderedNodeIDs(g *flow.Graph) []string {
	seen := make(map[string]bool, len(g.Nodes))
	out := make([]string, 0, len(g.Nodes))
	for _, id := range g.NodeOrder {
		if !seen[id] && g.Nodes[id] != nil {
			seen[id] = true
			out = append(out, id)
		}
	}
	var rest []string
	for id := range g.Nodes {
		if !seen[id] {
			rest = append(rest, id)
		}
	}
	sort.Strings(rest)
	return append(out, rest...)
}

func quoteD2Value(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	if !strings.Contains(s, `"`) {
		return `"` + s + `"`
	}
	if !strings.Contains(s, `'`) {
		return `'` + s + `'`
	}
	return `"` + strings.ReplaceAll(s, `"`, `'`) + `"`
}
