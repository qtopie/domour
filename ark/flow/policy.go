package flow

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

const (
	defaultPlanMaxNodes = 32
	defaultPlanMaxEdges = 64
)

var reValidNodeID = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

// PlanPolicy constrains dynamically generated workflow graphs and governs automatic guardrail injection.
type PlanPolicy struct {
	MaxNodes            int
	MaxEdges            int
	RequireAllowlist    bool
	AutoGuardrailRisk   RiskLevel
	RequireAllReachable bool
}

// DefaultPlanPolicy returns the fail-closed default planning policy.
func DefaultPlanPolicy() PlanPolicy {
	return PlanPolicy{
		MaxNodes:            defaultPlanMaxNodes,
		MaxEdges:            defaultPlanMaxEdges,
		RequireAllowlist:    true,
		AutoGuardrailRisk:   RiskHigh,
		RequireAllReachable: true,
	}
}

// PolicyReport summarizes mutations applied by policy enforcement.
type PolicyReport struct {
	InjectedGuardrails []string
}

// ValidateAndEnforcePolicy validates g against policy and catalog, then returns a deep-copied
// graph with auto-injected guardrail nodes before high-risk or approval-required steps.
func ValidateAndEnforcePolicy(g *Graph, catalog []ActionDescriptor, policy PlanPolicy) (*Graph, *PolicyReport, error) {
	if err := g.Validate(); err != nil {
		return nil, nil, err
	}

	maxNodes := policy.MaxNodes
	if maxNodes <= 0 {
		maxNodes = defaultPlanMaxNodes
	}
	maxEdges := policy.MaxEdges
	if maxEdges <= 0 {
		maxEdges = defaultPlanMaxEdges
	}

	if len(g.Nodes) > maxNodes {
		return nil, nil, fmt.Errorf("%w: node count %d exceeds limit %d", ErrInvalidGraph, len(g.Nodes), maxNodes)
	}
	if len(g.Edges) > maxEdges {
		return nil, nil, fmt.Errorf("%w: edge count %d exceeds limit %d", ErrInvalidGraph, len(g.Edges), maxEdges)
	}

	byName := make(map[string]ActionDescriptor, len(catalog))
	for _, desc := range catalog {
		name := strings.TrimSpace(desc.Name)
		if name != "" {
			desc.Name = name
			byName[name] = desc
		}
	}

	nodeIDs := deterministicNodeOrder(g)
	for _, id := range nodeIDs {
		node := g.Nodes[id]
		if !reValidNodeID.MatchString(id) {
			return nil, nil, fmt.Errorf("%w: node id %q must match ^[a-zA-Z0-9_-]+$", ErrInvalidGraph, id)
		}
		if node.Type == NodeTypeTrigger || node.Type == NodeTypeGuardrail {
			continue
		}
		actionKey := resolveNodeActionKey(node)
		if policy.RequireAllowlist {
			desc, ok := byName[actionKey]
			if !ok || !desc.AllowDynamic {
				return nil, nil, fmt.Errorf("%w: node %q references unauthorized or non-dynamic action %q", ErrInvalidGraph, id, actionKey)
			}
		}
	}

	for _, edge := range g.Edges {
		if edge.When == nil || strings.TrimSpace(edge.Condition) != "" {
			if err := ValidateConditionExpr(edge.Condition); err != nil {
				return nil, nil, fmt.Errorf("%w: invalid condition on edge %s -> %s: %v", ErrInvalidEdge, edge.From, edge.To, err)
			}
		}
	}

	if policy.RequireAllReachable {
		if err := verifyAllNodesReachable(g); err != nil {
			return nil, nil, err
		}
	}

	out := cloneGraph(g)
	report := &PolicyReport{}
	targetIDs := deterministicNodeOrder(out)

	for _, targetID := range targetIDs {
		target := out.Nodes[targetID]
		if target == nil || target.Type == NodeTypeTrigger || target.Type == NodeTypeGuardrail {
			continue
		}
		actionKey := resolveNodeActionKey(target)
		desc, ok := byName[actionKey]
		if !ok {
			continue
		}

		needsGuardrail := desc.RequireApproval ||
			(policy.AutoGuardrailRisk != "" && riskRank(desc.RiskLevel) >= riskRank(policy.AutoGuardrailRisk))
		if !needsGuardrail {
			continue
		}

		if hasExclusiveGuardrailPredecessors(out, targetID) {
			continue
		}

		guardID := allocateGuardrailID(out, targetID)
		label := target.Label
		if label == "" {
			label = targetID
		}
		guardNode := &Node{
			ID:    guardID,
			Label: fmt.Sprintf("Approve: %s", label),
			Type:  NodeTypeGuardrail,
			Attributes: map[string]string{
				"auto_injected": "true",
				"target_node":   targetID,
				"risk_level":    string(desc.RiskLevel),
			},
		}
		out.Nodes[guardID] = guardNode
		out.NodeOrder = insertBeforeInOrder(out.NodeOrder, targetID, guardID)

		for _, edge := range out.Edges {
			if edge != nil && edge.To == targetID {
				edge.To = guardID
			}
		}
		out.Edges = append(out.Edges, &Edge{
			From:      guardID,
			To:        targetID,
			Condition: "outputs.approved == true",
		})
		report.InjectedGuardrails = append(report.InjectedGuardrails, guardID)
	}

	if err := out.Validate(); err != nil {
		return nil, nil, err
	}
	return out, report, nil
}

func resolveNodeActionKey(node *Node) string {
	if node == nil {
		return ""
	}
	if node.Attributes != nil {
		if act := strings.TrimSpace(node.Attributes["action"]); act != "" {
			return act
		}
	}
	if node.Type != "" {
		return string(node.Type)
	}
	return string(NodeTypeDefault)
}

func hasExclusiveGuardrailPredecessors(g *Graph, targetID string) bool {
	incoming := 0
	for _, edge := range g.Edges {
		if edge == nil || edge.To != targetID {
			continue
		}
		incoming++
		src := g.Nodes[edge.From]
		if src == nil || src.Type != NodeTypeGuardrail {
			return false
		}
	}
	return incoming > 0
}

func allocateGuardrailID(g *Graph, targetID string) string {
	base := "guardrail_" + targetID
	if g.Nodes[base] == nil {
		return base
	}
	for i := 2; ; i++ {
		cand := fmt.Sprintf("%s_%d", base, i)
		if g.Nodes[cand] == nil {
			return cand
		}
	}
}

func insertBeforeInOrder(order []string, targetID, newID string) []string {
	idx := -1
	for i, id := range order {
		if id == targetID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return append([]string{newID}, order...)
	}
	out := make([]string, 0, len(order)+1)
	out = append(out, order[:idx]...)
	out = append(out, newID)
	out = append(out, order[idx:]...)
	return out
}

func verifyAllNodesReachable(g *Graph) error {
	inDegree := make(map[string]int, len(g.Nodes))
	adj := make(map[string][]string, len(g.Nodes))
	for id := range g.Nodes {
		inDegree[id] = 0
	}
	for _, edge := range g.Edges {
		if edge == nil {
			continue
		}
		inDegree[edge.To]++
		adj[edge.From] = append(adj[edge.From], edge.To)
	}

	var entries []string
	for id, n := range g.Nodes {
		if n != nil && n.Type == NodeTypeTrigger {
			entries = append(entries, id)
		}
	}
	sort.Strings(entries)

	if len(entries) == 0 && g.Nodes["start"] != nil {
		entries = []string{"start"}
	}
	if len(entries) == 0 {
		ordered := deterministicNodeOrder(g)
		for _, id := range ordered {
			if inDegree[id] == 0 && len(adj[id]) > 0 {
				entries = []string{id}
				break
			}
		}
		if len(entries) == 0 {
			for _, id := range ordered {
				if inDegree[id] == 0 {
					entries = []string{id}
					break
				}
			}
		}
		if len(entries) == 0 && len(ordered) > 0 {
			entries = []string{ordered[0]}
		}
	}

	visited := make(map[string]bool, len(g.Nodes))
	queue := make([]string, 0, len(g.Nodes))
	for _, id := range entries {
		if !visited[id] {
			visited[id] = true
			queue = append(queue, id)
		}
	}
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		for _, next := range adj[curr] {
			if !visited[next] {
				visited[next] = true
				queue = append(queue, next)
			}
		}
	}

	if len(visited) != len(g.Nodes) {
		var unreachable []string
		for id := range g.Nodes {
			if !visited[id] {
				unreachable = append(unreachable, id)
			}
		}
		sort.Strings(unreachable)
		return fmt.Errorf("%w: unreachable node(s): %s", ErrInvalidGraph, strings.Join(unreachable, ", "))
	}
	return nil
}

func deterministicNodeOrder(g *Graph) []string {
	if g == nil {
		return nil
	}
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
