package flow

import (
	"fmt"
	"maps"
	"sort"
	"strings"
)

// OutputKeyGraphPatch is the reserved internal output key stripped by the Engine before persistence.
const OutputKeyGraphPatch = "__graph_patch__"

// EdgeKey identifies directed edges between From and To for patch removal.
type EdgeKey struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// GraphPatch describes incremental or replacement mutations to a workflow graph.
type GraphPatch struct {
	Reason       string             `json:"reason,omitempty"`
	AddNodes     []*Node            `json:"add_nodes,omitempty"`
	UpdateNodes  []*Node            `json:"update_nodes,omitempty"`
	RemoveNodes  []string           `json:"remove_nodes,omitempty"`
	AddEdges     []*Edge            `json:"add_edges,omitempty"`
	RemoveEdges  []EdgeKey          `json:"remove_edges,omitempty"`
	SetVars      map[string]string  `json:"set_vars,omitempty"`
	ReplaceGraph *Graph             `json:"replace_graph,omitempty"`
	Policy       *PlanPolicy        `json:"policy,omitempty"`
	Catalog      []ActionDescriptor `json:"catalog,omitempty"`
}

// AttachGraphPatch returns a cloned outputs map carrying patch for mid-flight Engine application.
func AttachGraphPatch(outputs map[string]any, patch GraphPatch) map[string]any {
	out := cloneAnyMap(outputs)
	if out == nil {
		out = make(map[string]any, 1)
	}
	out[OutputKeyGraphPatch] = patch
	return out
}

func extractAndStripGraphPatch(outputs map[string]any) (map[string]any, *GraphPatch, error) {
	if outputs == nil {
		return nil, nil, nil
	}
	rawPatch, exists := outputs[OutputKeyGraphPatch]
	if !exists {
		return outputs, nil, nil
	}

	cleaned := make(map[string]any, len(outputs)-1)
	for k, v := range outputs {
		if k == OutputKeyGraphPatch {
			continue
		}
		cleaned[k] = v
	}

	switch p := rawPatch.(type) {
	case GraphPatch:
		return cleaned, &p, nil
	case *GraphPatch:
		if p == nil {
			return cleaned, nil, nil
		}
		cp := *p
		return cleaned, &cp, nil
	default:
		return cleaned, nil, fmt.Errorf("invalid %s payload type %T", OutputKeyGraphPatch, rawPatch)
	}
}

func applyPatchToGraph(
	current *Graph,
	state *WorkflowState,
	patch GraphPatch,
	defaultCatalog []ActionDescriptor,
	policy *PlanPolicy,
) (*Graph, *PolicyReport, []string, []string, error) {
	if current == nil {
		return nil, nil, nil, nil, fmt.Errorf("%w: current graph is nil", ErrInvalidGraph)
	}

	isLockedNode := func(id string) bool {
		if state == nil || state.Nodes[id] == nil {
			return false
		}
		st := state.Nodes[id].Status
		return st == StatusSucceeded || st == StatusRunning
	}

	var next *Graph
	affected := make(map[string]bool)

	if patch.ReplaceGraph != nil {
		next = cloneGraph(patch.ReplaceGraph)
		for id := range current.Nodes {
			if isLockedNode(id) && next.Nodes[id] == nil {
				return nil, nil, nil, nil, fmt.Errorf("%w: cannot remove executed node %q via ReplaceGraph", ErrInvalidGraph, id)
			}
		}
		for id := range next.Nodes {
			if !isLockedNode(id) {
				affected[id] = true
			}
		}
	} else {
		next = cloneGraph(current)
		if len(patch.SetVars) > 0 {
			for k, v := range patch.SetVars {
				next.SetVar(k, v)
			}
		}

		if len(patch.RemoveEdges) > 0 {
			remEdge := make(map[EdgeKey]bool, len(patch.RemoveEdges))
			for _, ek := range patch.RemoveEdges {
				remEdge[ek] = true
			}
			filtered := make([]*Edge, 0, len(next.Edges))
			for _, e := range next.Edges {
				if e == nil || remEdge[EdgeKey{From: e.From, To: e.To}] {
					continue
				}
				filtered = append(filtered, e)
			}
			next.Edges = filtered
		}

		if len(patch.RemoveNodes) > 0 {
			remSet := make(map[string]bool, len(patch.RemoveNodes))
			for _, rawID := range patch.RemoveNodes {
				id := strings.TrimSpace(rawID)
				if id == "" {
					continue
				}
				if isLockedNode(id) {
					return nil, nil, nil, nil, fmt.Errorf("%w: cannot remove node %q in status %q", ErrInvalidGraph, id, state.Nodes[id].Status)
				}
				remSet[id] = true
				delete(next.Nodes, id)
			}
			if len(remSet) > 0 {
				var order []string
				for _, id := range next.NodeOrder {
					if !remSet[id] {
						order = append(order, id)
					}
				}
				next.NodeOrder = order

				var edges []*Edge
				for _, e := range next.Edges {
					if e != nil && !remSet[e.From] && !remSet[e.To] {
						edges = append(edges, e)
					}
				}
				next.Edges = edges
			}
		}

		for _, n := range patch.AddNodes {
			if n == nil {
				continue
			}
			id := strings.TrimSpace(n.ID)
			if id == "" {
				return nil, nil, nil, nil, fmt.Errorf("%w: added node id cannot be empty", ErrInvalidGraph)
			}
			if next.Nodes[id] != nil {
				return nil, nil, nil, nil, fmt.Errorf("%w: node %q already exists", ErrInvalidGraph, id)
			}
			nc := *n
			nc.ID = id
			nc.Attributes = maps.Clone(n.Attributes)
			next.AddNode(&nc)
			affected[id] = true
		}

		for _, n := range patch.UpdateNodes {
			if n == nil {
				continue
			}
			id := strings.TrimSpace(n.ID)
			existing := next.Nodes[id]
			if existing == nil {
				return nil, nil, nil, nil, fmt.Errorf("%w: update target node %q not found", ErrInvalidGraph, id)
			}
			if isLockedNode(id) {
				return nil, nil, nil, nil, fmt.Errorf("%w: cannot update node %q in status %q", ErrInvalidGraph, id, state.Nodes[id].Status)
			}
			if n.Label != "" {
				existing.Label = n.Label
			}
			if n.Type != "" {
				existing.Type = n.Type
			}
			if n.Shape != "" {
				existing.Shape = n.Shape
			}
			if n.Attributes != nil {
				existing.Attributes = maps.Clone(n.Attributes)
			}
			affected[id] = true
		}

		for _, e := range patch.AddEdges {
			if e == nil {
				continue
			}
			ec := *e
			ec.From = strings.TrimSpace(e.From)
			ec.To = strings.TrimSpace(e.To)
			ec.Condition = strings.TrimSpace(e.Condition)
			next.AddEdge(&ec)
		}
	}

	if err := next.Validate(); err != nil {
		return nil, nil, nil, nil, err
	}
	for _, id := range deterministicNodeOrder(next) {
		if !reValidNodeID.MatchString(id) {
			return nil, nil, nil, nil, fmt.Errorf("%w: node id %q must match ^[a-zA-Z0-9_-]+$", ErrInvalidGraph, id)
		}
	}
	for _, edge := range next.Edges {
		if edge.When == nil || strings.TrimSpace(edge.Condition) != "" {
			if err := ValidateConditionExpr(edge.Condition); err != nil {
				return nil, nil, nil, nil, fmt.Errorf("%w: invalid condition on edge %s -> %s: %v", ErrInvalidEdge, edge.From, edge.To, err)
			}
		}
	}

	report := &PolicyReport{}
	if policy != nil {
		maxNodes := maxOrDefault(policy.MaxNodes, defaultPlanMaxNodes)
		maxEdges := maxOrDefault(policy.MaxEdges, defaultPlanMaxEdges)
		if len(next.Nodes) > maxNodes {
			return nil, nil, nil, nil, fmt.Errorf("%w: patched node count %d exceeds limit %d", ErrInvalidGraph, len(next.Nodes), maxNodes)
		}
		if len(next.Edges) > maxEdges {
			return nil, nil, nil, nil, fmt.Errorf("%w: patched edge count %d exceeds limit %d", ErrInvalidGraph, len(next.Edges), maxEdges)
		}

		catalog := patch.Catalog
		if len(catalog) == 0 {
			catalog = defaultCatalog
		}
		byName := make(map[string]ActionDescriptor, len(catalog))
		for _, desc := range catalog {
			name := strings.TrimSpace(desc.Name)
			if name != "" {
				desc.Name = name
				byName[name] = desc
			}
		}

		for _, id := range deterministicNodeOrder(next) {
			if !affected[id] {
				continue
			}
			node := next.Nodes[id]
			if node == nil || node.Type == NodeTypeTrigger || node.Type == NodeTypeGuardrail {
				continue
			}
			actionKey := resolveNodeActionKey(node)
			if policy.RequireAllowlist {
				desc, ok := byName[actionKey]
				if !ok || !desc.AllowDynamic {
					return nil, nil, nil, nil, fmt.Errorf("%w: patched node %q references unauthorized or non-dynamic action %q", ErrInvalidGraph, id, actionKey)
				}
			}
		}

		if policy.RequireAllReachable {
			if err := verifyAllNodesReachable(next); err != nil {
				return nil, nil, nil, nil, err
			}
		}

		// Auto-guardrail injection for newly added/updated pending nodes.
		for _, targetID := range deterministicNodeOrder(next) {
			if !affected[targetID] || isLockedNode(targetID) {
				continue
			}
			target := next.Nodes[targetID]
			if target == nil || target.Type == NodeTypeTrigger || target.Type == NodeTypeGuardrail {
				continue
			}
			desc, ok := byName[resolveNodeActionKey(target)]
			if !ok {
				continue
			}
			needsGuardrail := desc.RequireApproval ||
				(policy.AutoGuardrailRisk != "" && riskRank(desc.RiskLevel) >= riskRank(policy.AutoGuardrailRisk))
			if !needsGuardrail || hasExclusiveGuardrailPredecessors(next, targetID) {
				continue
			}

			guardID := allocateGuardrailID(next, targetID)
			label := target.Label
			if label == "" {
				label = targetID
			}
			next.Nodes[guardID] = &Node{
				ID:    guardID,
				Label: fmt.Sprintf("Approve: %s", label),
				Type:  NodeTypeGuardrail,
				Attributes: map[string]string{
					"auto_injected": "true",
					"target_node":   targetID,
					"risk_level":    string(desc.RiskLevel),
				},
			}
			next.NodeOrder = insertBeforeInOrder(next.NodeOrder, targetID, guardID)
			for _, edge := range next.Edges {
				if edge != nil && edge.To == targetID {
					edge.To = guardID
				}
			}
			next.Edges = append(next.Edges, &Edge{
				From:      guardID,
				To:        targetID,
				Condition: "outputs.approved == true",
			})
			report.InjectedGuardrails = append(report.InjectedGuardrails, guardID)
		}
	}

	if err := next.Validate(); err != nil {
		return nil, nil, nil, nil, err
	}

	var addedNodes, removedNodes []string
	for id := range next.Nodes {
		if current.Nodes[id] == nil {
			addedNodes = append(addedNodes, id)
		}
	}
	for id := range current.Nodes {
		if next.Nodes[id] == nil {
			removedNodes = append(removedNodes, id)
		}
	}
	sort.Strings(addedNodes)
	sort.Strings(removedNodes)

	return next, report, addedNodes, removedNodes, nil
}
