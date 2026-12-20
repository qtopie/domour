package flow

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"
)

// MemoryStore is a thread-safe in-memory WorkflowStore returning deep-copied snapshots.
type MemoryStore struct {
	mu     sync.RWMutex
	runs   map[string]*WorkflowRunMeta
	states map[string]*WorkflowState
}

// NewMemoryStore creates an in-memory WorkflowStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		runs:   make(map[string]*WorkflowRunMeta),
		states: make(map[string]*WorkflowState),
	}
}

func (m *MemoryStore) CreateWorkflowRun(_ context.Context, meta *WorkflowRunMeta, initialNodes []*NodeData) error {
	if meta == nil || meta.ID == "" {
		return fmt.Errorf("workflow run meta and ID are required")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	now := time.Now().UTC()
	mc := cloneMeta(meta)
	if mc.Status == "" {
		mc.Status = StatusPending
	}
	if mc.GraphVersion <= 0 {
		mc.GraphVersion = 1
	}
	if mc.CreatedAt.IsZero() {
		mc.CreatedAt = now
	}
	mc.UpdatedAt = now
	m.runs[mc.ID] = mc

	state := &WorkflowState{
		RunID:      mc.ID,
		WorkflowID: mc.WorkflowID,
		Status:     mc.Status,
		Nodes:      make(map[string]*NodeData, len(initialNodes)),
		UpdatedAt:  now,
	}
	for _, n := range initialNodes {
		if n == nil {
			continue
		}
		nc := cloneNodeData(n)
		if nc.Status == "" {
			nc.Status = StatusPending
		}
		state.Nodes[nc.NodeID] = nc
	}
	m.states[mc.ID] = state
	return nil
}

func (m *MemoryStore) GetWorkflowRun(_ context.Context, id string) (*WorkflowRunMeta, *WorkflowState, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	meta, ok := m.runs[id]
	if !ok {
		return nil, nil, ErrNotFound
	}
	state, ok := m.states[id]
	if !ok {
		return nil, nil, ErrNotFound
	}
	return cloneMeta(meta), cloneState(state), nil
}

func (m *MemoryStore) ListWorkflowRuns(_ context.Context) ([]*WorkflowRunMeta, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make([]*WorkflowRunMeta, 0, len(m.runs))
	for _, meta := range m.runs {
		out = append(out, cloneMeta(meta))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (m *MemoryStore) UpdateWorkflowRunStatus(_ context.Context, id, status string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	meta, ok := m.runs[id]
	if !ok {
		return ErrNotFound
	}
	now := time.Now().UTC()
	meta.Status = status
	meta.UpdatedAt = now
	if status == StatusSucceeded || status == StatusFailed || status == StatusCanceled {
		t := now
		meta.EndedAt = &t
	} else {
		meta.EndedAt = nil
	}
	if state, ok := m.states[id]; ok {
		state.Status = status
		state.UpdatedAt = now
	}
	return nil
}

func (m *MemoryStore) UpdateWorkflowNodeStatus(_ context.Context, runID, nodeID, status string, outputs map[string]any) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	state, ok := m.states[runID]
	if !ok {
		return ErrNotFound
	}
	now := time.Now().UTC()
	node, exists := state.Nodes[nodeID]
	if !exists {
		node = &NodeData{NodeID: nodeID}
		state.Nodes[nodeID] = node
	}
	if status == StatusRunning && node.Status != StatusRunning {
		node.Attempts++
		t := now
		node.StartedAt = &t
	}
	node.Status = status
	if status != StatusWaitingApproval {
		node.PendingInteraction = nil
	}
	if outputs != nil {
		if node.Outputs == nil {
			node.Outputs = make(map[string]any)
		}
		for k, v := range outputs {
			node.Outputs[k] = cloneAnyValue(v)
		}
	}
	recordNodeAttempt(node, status, now)
	node.UpdatedAt = now
	state.UpdatedAt = now
	return nil
}

func (m *MemoryStore) UpdateWorkflowNodeInputs(_ context.Context, runID, nodeID string, inputs map[string]any, attachments []Attachment) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	state, ok := m.states[runID]
	if !ok {
		return ErrNotFound
	}
	now := time.Now().UTC()
	node, exists := state.Nodes[nodeID]
	if !exists {
		node = &NodeData{NodeID: nodeID, Status: StatusPending}
		state.Nodes[nodeID] = node
	}
	if inputs != nil {
		if node.Inputs == nil {
			node.Inputs = make(map[string]any)
		}
		for k, v := range inputs {
			node.Inputs[k] = cloneAnyValue(v)
		}
	}
	if attachments != nil {
		node.Attachments = append([]Attachment(nil), attachments...)
	}
	node.UpdatedAt = now
	state.UpdatedAt = now
	return nil
}

func (m *MemoryStore) UpdateWorkflowNodeInteraction(_ context.Context, runID, nodeID string, spec *InteractionSpec) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	state, ok := m.states[runID]
	if !ok {
		return ErrNotFound
	}
	now := time.Now().UTC()
	node, exists := state.Nodes[nodeID]
	if !exists {
		node = &NodeData{NodeID: nodeID, Status: StatusPending}
		state.Nodes[nodeID] = node
	}
	node.PendingInteraction = cloneInteractionSpec(spec)
	node.UpdatedAt = now
	state.UpdatedAt = now
	return nil
}

func (m *MemoryStore) RecordWorkflowEdgeTraces(_ context.Context, runID string, traces []EdgeTrace) error {
	if len(traces) == 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	state, ok := m.states[runID]
	if !ok {
		return ErrNotFound
	}
	now := time.Now().UTC()
	for _, tr := range traces {
		if tr.UpdatedAt.IsZero() {
			tr.UpdatedAt = now
		}
		state.EdgeTraces = append(state.EdgeTraces, tr)
	}
	state.UpdatedAt = now
	return nil
}

func (m *MemoryStore) UpdateWorkflowGraph(_ context.Context, runID string, graph *Graph, d2Source, fingerprint string, addedNodes, removedNodes []string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	meta, ok := m.runs[runID]
	state, sok := m.states[runID]
	if !ok || !sok {
		return 0, ErrNotFound
	}
	now := time.Now().UTC()
	if meta.GraphVersion <= 0 {
		meta.GraphVersion = 1
	}
	meta.GraphVersion++
	if graph != nil {
		meta.Graph = cloneGraph(graph)
	}
	if d2Source != "" {
		meta.D2Source = d2Source
	}
	if fingerprint != "" {
		meta.Fingerprint = fingerprint
	}
	meta.UpdatedAt = now

	for _, id := range removedNodes {
		delete(state.Nodes, id)
	}
	for _, id := range addedNodes {
		if state.Nodes[id] == nil {
			state.Nodes[id] = &NodeData{
				NodeID:    id,
				Status:    StatusPending,
				UpdatedAt: now,
			}
		}
	}
	state.UpdatedAt = now
	return meta.GraphVersion, nil
}

func (m *MemoryStore) ResetWorkflowNodes(_ context.Context, runID string, nodeIDs []string, clearGuardrailApproval bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	state, ok := m.states[runID]
	if !ok {
		return ErrNotFound
	}
	now := time.Now().UTC()
	for _, nodeID := range nodeIDs {
		node, exists := state.Nodes[nodeID]
		if !exists {
			node = &NodeData{NodeID: nodeID}
			state.Nodes[nodeID] = node
		}
		node.Status = StatusPending
		node.Outputs = nil
		node.PendingInteraction = nil
		node.StartedAt = nil
		if clearGuardrailApproval && node.Inputs != nil {
			delete(node.Inputs, "approved")
			delete(node.Inputs, "review_comment")
		}
		node.UpdatedAt = now
	}
	state.UpdatedAt = now
	return nil
}
