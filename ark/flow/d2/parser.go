package d2

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/qtopie/domour/ark/flow"
)

var (
	reNodeDecl = regexp.MustCompile(`^([a-zA-Z0-9_-]+)(?:\s*:\s*(?:"([^"]*)"|'([^']*)'|([^\{\s]+)))?\s*(\{)?$`)
	reEdgeDecl = regexp.MustCompile(`^([a-zA-Z0-9_-]+)\s*->\s*([a-zA-Z0-9_-]+)(?:\s*:\s*(?:"([^"]*)"|'([^']*)'|([^\{\s]+)))?\s*(\{)?$`)
	reAttr     = regexp.MustCompile(`^([a-zA-Z0-9_\.-]+)\s*:\s*(.*)$`)
)

// ComputeFingerprint returns the SHA-256 hex digest of d2Text prefixed with "sha256:".
func ComputeFingerprint(d2Text string) string {
	sum := sha256.Sum256([]byte(d2Text))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Parse parses a D2 workflow definition into a validated *flow.Graph.
func Parse(d2Text string) (*flow.Graph, error) {
	graph := flow.NewGraph()

	scanner := bufio.NewScanner(strings.NewReader(d2Text))
	var currentBlockType string // "node", "edge", "vars", "classes"
	var currentNodeID string
	var currentEdge *flow.Edge
	braceDepth := 0

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())

		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		if strings.HasPrefix(line, "direction:") {
			continue
		}

		if line == "}" {
			if braceDepth > 0 {
				braceDepth--
				if braceDepth == 0 {
					currentBlockType = ""
					currentNodeID = ""
					currentEdge = nil
				}
			}
			continue
		}

		if braceDepth > 0 {
			if strings.HasSuffix(line, "{") {
				braceDepth++
			}
			switch currentBlockType {
			case "classes":
				// Ignore styling class definitions.
			case "vars":
				if m := reAttr.FindStringSubmatch(line); m != nil {
					graph.SetVar(strings.TrimSpace(m[1]), cleanValue(m[2]))
				}
			case "node":
				if node := graph.Nodes[currentNodeID]; node != nil {
					if m := reAttr.FindStringSubmatch(line); m != nil {
						applyNodeAttr(node, strings.TrimSpace(m[1]), cleanValue(m[2]))
					}
				}
			case "edge":
				if m := reAttr.FindStringSubmatch(line); m != nil && currentEdge != nil {
					k := strings.TrimSpace(m[1])
					v := cleanValue(m[2])
					if k == "condition" && currentEdge.Condition == "" {
						currentEdge.Condition = v
					}
				}
			}
			continue
		}

		if strings.HasPrefix(line, "vars:") && strings.HasSuffix(line, "{") {
			currentBlockType = "vars"
			braceDepth = 1
			continue
		}
		if strings.HasPrefix(line, "classes:") && strings.HasSuffix(line, "{") {
			currentBlockType = "classes"
			braceDepth = 1
			continue
		}

		// Chained edges: a -> b -> c
		if strings.Contains(line, "->") {
			parts := strings.Split(line, "->")
			if len(parts) > 2 {
				first := strings.TrimSpace(parts[0])
				allClean := first != ""
				chainNodes := []string{first}
				for i := 1; i < len(parts); i++ {
					p := strings.TrimSpace(parts[i])
					if idx := strings.Index(p, ":"); idx != -1 {
						p = strings.TrimSpace(p[:idx])
					}
					if idx := strings.Index(p, "{"); idx != -1 {
						p = strings.TrimSpace(p[:idx])
					}
					if p != "" {
						chainNodes = append(chainNodes, p)
					} else {
						allClean = false
					}
				}
				if allClean && len(chainNodes) >= 2 {
					for i := 0; i < len(chainNodes)-1; i++ {
						graph.AddEdge(&flow.Edge{
							From: chainNodes[i],
							To:   chainNodes[i+1],
						})
					}
					continue
				}
			}
		}

		// Single edge: a -> b or a -> b: "condition" {
		if m := reEdgeDecl.FindStringSubmatch(line); m != nil {
			cond := m[3]
			if cond == "" {
				cond = m[4]
			}
			if cond == "" {
				cond = m[5]
			}
			edge := &flow.Edge{
				From:      m[1],
				To:        m[2],
				Condition: strings.TrimSpace(cond),
			}
			graph.AddEdge(edge)

			if m[6] == "{" {
				currentBlockType = "edge"
				currentEdge = edge
				braceDepth = 1
			}
			continue
		}

		// Inline node block: id: "label" { class: trigger; ... }
		if openIdx := strings.Index(line, "{"); openIdx != -1 && strings.HasSuffix(line, "}") {
			declPart := strings.TrimSpace(line[:openIdx])
			bodyPart := strings.TrimSpace(line[openIdx+1 : len(line)-1])

			if m := reNodeDecl.FindStringSubmatch(declPart); m != nil {
				id, label := extractIDAndLabel(m)
				node := &flow.Node{
					ID:         id,
					Label:      label,
					Type:       flow.NodeTypeDefault,
					Attributes: make(map[string]string),
				}
				for _, pair := range strings.Split(bodyPart, ";") {
					pair = strings.TrimSpace(pair)
					if mAttr := reAttr.FindStringSubmatch(pair); mAttr != nil {
						applyNodeAttr(node, strings.TrimSpace(mAttr[1]), cleanValue(mAttr[2]))
					}
				}
				graph.AddNode(node)
				continue
			}
		}

		// Multiline or bare node declaration: id: "label" { or id: "label" or id {
		if m := reNodeDecl.FindStringSubmatch(line); m != nil {
			id, label := extractIDAndLabel(m)
			node := &flow.Node{
				ID:         id,
				Label:      label,
				Type:       flow.NodeTypeDefault,
				Attributes: make(map[string]string),
			}
			graph.AddNode(node)

			if m[5] == "{" {
				currentBlockType = "node"
				currentNodeID = id
				braceDepth = 1
			}
			continue
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read D2 text: %w", err)
	}
	if err := graph.Validate(); err != nil {
		return nil, err
	}
	return graph, nil
}

func extractIDAndLabel(m []string) (string, string) {
	id := m[1]
	label := m[2]
	if label == "" {
		label = m[3]
	}
	if label == "" {
		label = m[4]
	}
	if label == "" {
		label = id
	}
	return id, label
}

func applyNodeAttr(node *flow.Node, k, v string) {
	switch k {
	case "class":
		node.Type = flow.NodeType(strings.ToLower(v))
	case "shape":
		node.Shape = v
	default:
		if node.Attributes == nil {
			node.Attributes = make(map[string]string)
		}
		node.Attributes[k] = v
	}
}

func cleanValue(raw string) string {
	val := strings.TrimSpace(raw)
	val = strings.TrimRight(val, ",;")
	if (strings.HasPrefix(val, `"`) && strings.HasSuffix(val, `"`)) ||
		(strings.HasPrefix(val, `'`) && strings.HasSuffix(val, `'`)) {
		val = val[1 : len(val)-1]
	}
	return strings.TrimSpace(val)
}

// EnsureStartEndNodes normalizes a D2 workflow by adding canonical "start" and "end" nodes when absent.
func EnsureStartEndNodes(d2Text string) string {
	graph, err := Parse(d2Text)
	if err != nil {
		return d2Text
	}

	hasStart := graph.Nodes["start"] != nil
	hasEnd := graph.Nodes["end"] != nil
	if hasStart && hasEnd {
		return d2Text
	}

	inDegree := make(map[string]int, len(graph.Nodes))
	outDegree := make(map[string]int, len(graph.Nodes))
	for id := range graph.Nodes {
		inDegree[id] = 0
		outDegree[id] = 0
	}
	for _, edge := range graph.Edges {
		outDegree[edge.From]++
		inDegree[edge.To]++
	}

	var rootNodes []string
	var leafNodes []string
	for id := range graph.Nodes {
		if id == "start" || id == "end" {
			continue
		}
		if inDegree[id] == 0 {
			rootNodes = append(rootNodes, id)
		}
		if outDegree[id] == 0 {
			leafNodes = append(leafNodes, id)
		}
	}
	sort.Strings(rootNodes)
	sort.Strings(leafNodes)

	var additions strings.Builder
	if !hasStart {
		additions.WriteString("\nstart: \"开始\" {\n  shape: circle\n  class: trigger\n}\n")
		for _, root := range rootNodes {
			additions.WriteString(fmt.Sprintf("start -> %s\n", root))
		}
	}
	if !hasEnd {
		additions.WriteString("\nend: \"结束\" {\n  shape: circle\n  class: step\n}\n")
		for _, leaf := range leafNodes {
			additions.WriteString(fmt.Sprintf("%s -> end\n", leaf))
		}
	}

	return strings.TrimRight(d2Text, "\n") + "\n" + additions.String()
}
