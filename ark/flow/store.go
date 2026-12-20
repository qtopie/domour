package flow

import (
	"context"
	"maps"
	"strings"
	"time"
)

// WorkflowStore defines the persistence SPI for workflow runs and node states.
type WorkflowStore interface {
	CreateWorkflowRun(ctx context.Context, meta *WorkflowRunMeta, initialNodes []*NodeData) error
	GetWorkflowRun(ctx context.Context, id string) (*WorkflowRunMeta, *WorkflowState, error)
	ListWorkflowRuns(ctx context.Context) ([]*WorkflowRunMeta, error)
	UpdateWorkflowRunStatus(ctx context.Context, id, status string) error
	UpdateWorkflowNodeStatus(ctx context.Context, runID, nodeID, status string, outputs map[string]any) error
	UpdateWorkflowNodeInputs(ctx context.Context, runID, nodeID string, inputs map[string]any, attachments []Attachment) error
	UpdateWorkflowNodeInteraction(ctx context.Context, runID, nodeID string, spec *InteractionSpec) error
	RecordWorkflowEdgeTraces(ctx context.Context, runID string, traces []EdgeTrace) error
	UpdateWorkflowGraph(ctx context.Context, runID string, graph *Graph, d2Source, fingerprint string, addedNodes, removedNodes []string) (int, error)
	ResetWorkflowNodes(ctx context.Context, runID string, nodeIDs []string, clearGuardrailApproval bool) error
}

func cloneMeta(m *WorkflowRunMeta) *WorkflowRunMeta {
	if m == nil {
		return nil
	}
	cp := *m
	if m.EndedAt != nil {
		t := *m.EndedAt
		cp.EndedAt = &t
	}
	if m.Graph != nil {
		cp.Graph = cloneGraph(m.Graph)
	}
	return &cp
}

func cloneGraph(g *Graph) *Graph {
	if g == nil {
		return nil
	}
	out := &Graph{
		Nodes:     make(map[string]*Node, len(g.Nodes)),
		NodeOrder: append([]string(nil), g.NodeOrder...),
		Edges:     make([]*Edge, 0, len(g.Edges)),
		Vars:      maps.Clone(g.Vars),
	}
	for id, n := range g.Nodes {
		if n == nil {
			continue
		}
		nc := *n
		nc.Attributes = maps.Clone(n.Attributes)
		out.Nodes[id] = &nc
	}
	for _, e := range g.Edges {
		if e == nil {
			continue
		}
		ec := *e
		out.Edges = append(out.Edges, &ec)
	}
	return out
}

func cloneNodeData(nd *NodeData) *NodeData {
	if nd == nil {
		return nil
	}
	cp := *nd
	cp.Inputs = cloneAnyMap(nd.Inputs)
	cp.Outputs = cloneAnyMap(nd.Outputs)
	if nd.StartedAt != nil {
		t := *nd.StartedAt
		cp.StartedAt = &t
	}
	if nd.Attachments != nil {
		cp.Attachments = append([]Attachment(nil), nd.Attachments...)
	}
	if nd.PendingInteraction != nil {
		cp.PendingInteraction = cloneInteractionSpec(nd.PendingInteraction)
	}
	if nd.History != nil {
		cp.History = make([]NodeAttempt, len(nd.History))
		for i, h := range nd.History {
			hc := h
			hc.Inputs = cloneAnyMap(h.Inputs)
			hc.Outputs = cloneAnyMap(h.Outputs)
			cp.History[i] = hc
		}
	}
	return &cp
}

func recordNodeAttempt(node *NodeData, status string, now time.Time) {
	if node == nil {
		return
	}
	if status != StatusSucceeded && status != StatusFailed && status != StatusWaitingApproval {
		return
	}
	attemptNum := node.Attempts
	if attemptNum <= 0 {
		attemptNum = 1
	}
	startTime := now
	if node.StartedAt != nil && !node.StartedAt.IsZero() {
		startTime = *node.StartedAt
	}

	var feedback string
	if node.Inputs != nil {
		if fb, ok := node.Inputs["human_feedback"].(string); ok && strings.TrimSpace(fb) != "" {
			feedback = strings.TrimSpace(fb)
		} else if rc, ok := node.Inputs["review_comment"].(string); ok && strings.TrimSpace(rc) != "" {
			feedback = strings.TrimSpace(rc)
		}
	}

	rec := NodeAttempt{
		Attempt:       attemptNum,
		Status:        status,
		Inputs:        cloneAnyMap(node.Inputs),
		Outputs:       cloneAnyMap(node.Outputs),
		HumanFeedback: feedback,
		StartedAt:     startTime,
		EndedAt:       now,
	}
	if n := len(node.History); n > 0 && node.History[n-1].Attempt == attemptNum && node.History[n-1].Status == StatusWaitingApproval {
		node.History[n-1] = rec
		return
	}
	node.History = append(node.History, rec)
}

func cloneState(s *WorkflowState) *WorkflowState {
	if s == nil {
		return nil
	}
	cp := *s
	cp.Nodes = make(map[string]*NodeData, len(s.Nodes))
	for k, nd := range s.Nodes {
		cp.Nodes[k] = cloneNodeData(nd)
	}
	if s.EdgeTraces != nil {
		cp.EdgeTraces = append([]EdgeTrace(nil), s.EdgeTraces...)
	}
	return &cp
}

func cloneAnyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = cloneAnyValue(v)
	}
	return out
}

func cloneAnyValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		return cloneAnyMap(val)
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = cloneAnyValue(item)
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
