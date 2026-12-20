package flow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type fileRunRecord struct {
	Meta  *WorkflowRunMeta `json:"meta"`
	State *WorkflowState   `json:"state"`
}

// FileStore persists each workflow run atomically as a standalone JSON file.
type FileStore struct {
	mu  sync.RWMutex
	dir string
}

// NewFileStore opens or creates a file-backed atomic JSON WorkflowStore.
// If dir is empty, defaults to ~/.domour/data/flows.
func NewFileStore(dir string) (*FileStore, error) {
	if strings.TrimSpace(dir) == "" {
		homeDir, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("get home dir: %w", err)
		}
		dir = filepath.Join(homeDir, ".domour", "data", "flows")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir flow store: %w", err)
	}
	return &FileStore{dir: dir}, nil
}

func (f *FileStore) runPath(runID string) string {
	sum := sha256.Sum256([]byte(runID))
	return filepath.Join(f.dir, hex.EncodeToString(sum[:])+".json")
}

func (f *FileStore) readRecordLocked(runID string) (*fileRunRecord, error) {
	data, err := os.ReadFile(f.runPath(runID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("read flow run %s: %w", runID, err)
	}
	var rec fileRunRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("decode flow run %s: %w", runID, err)
	}
	if rec.Meta == nil || rec.State == nil {
		return nil, ErrNotFound
	}
	return &rec, nil
}

func (f *FileStore) writeRecordLocked(rec *fileRunRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("encode flow run %s: %w", rec.Meta.ID, err)
	}

	tmp, err := os.CreateTemp(f.dir, ".tmp-flow-*.json")
	if err != nil {
		return fmt.Errorf("create temp flow file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp flow file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp flow file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp flow file: %w", err)
	}
	if err := os.Rename(tmpPath, f.runPath(rec.Meta.ID)); err != nil {
		return fmt.Errorf("rename flow file: %w", err)
	}
	cleanup = false
	return nil
}

func (f *FileStore) CreateWorkflowRun(_ context.Context, meta *WorkflowRunMeta, initialNodes []*NodeData) error {
	if meta == nil || meta.ID == "" {
		return fmt.Errorf("workflow run meta and ID are required")
	}

	f.mu.Lock()
	defer f.mu.Unlock()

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

	return f.writeRecordLocked(&fileRunRecord{Meta: mc, State: state})
}

func (f *FileStore) GetWorkflowRun(_ context.Context, id string) (*WorkflowRunMeta, *WorkflowState, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	rec, err := f.readRecordLocked(id)
	if err != nil {
		return nil, nil, err
	}
	return cloneMeta(rec.Meta), cloneState(rec.State), nil
}

func (f *FileStore) ListWorkflowRuns(_ context.Context) ([]*WorkflowRunMeta, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	entries, err := os.ReadDir(f.dir)
	if err != nil {
		return nil, fmt.Errorf("read flow dir: %w", err)
	}

	var out []*WorkflowRunMeta
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || strings.HasPrefix(entry.Name(), ".tmp-") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(f.dir, entry.Name()))
		if err != nil {
			continue
		}
		var rec fileRunRecord
		if err := json.Unmarshal(data, &rec); err != nil || rec.Meta == nil {
			continue
		}
		out = append(out, cloneMeta(rec.Meta))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (f *FileStore) UpdateWorkflowRunStatus(_ context.Context, id, status string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	rec, err := f.readRecordLocked(id)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	rec.Meta.Status = status
	rec.Meta.UpdatedAt = now
	if status == StatusSucceeded || status == StatusFailed || status == StatusCanceled {
		t := now
		rec.Meta.EndedAt = &t
	} else {
		rec.Meta.EndedAt = nil
	}
	rec.State.Status = status
	rec.State.UpdatedAt = now
	return f.writeRecordLocked(rec)
}

func (f *FileStore) UpdateWorkflowNodeStatus(_ context.Context, runID, nodeID, status string, outputs map[string]any) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	rec, err := f.readRecordLocked(runID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	node, exists := rec.State.Nodes[nodeID]
	if !exists {
		node = &NodeData{NodeID: nodeID}
		rec.State.Nodes[nodeID] = node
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
			node.Outputs[k] = v
		}
	}
	recordNodeAttempt(node, status, now)
	node.UpdatedAt = now
	rec.State.UpdatedAt = now
	return f.writeRecordLocked(rec)
}

func (f *FileStore) UpdateWorkflowNodeInputs(_ context.Context, runID, nodeID string, inputs map[string]any, attachments []Attachment) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	rec, err := f.readRecordLocked(runID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	node, exists := rec.State.Nodes[nodeID]
	if !exists {
		node = &NodeData{NodeID: nodeID, Status: StatusPending}
		rec.State.Nodes[nodeID] = node
	}
	if inputs != nil {
		if node.Inputs == nil {
			node.Inputs = make(map[string]any)
		}
		for k, v := range inputs {
			node.Inputs[k] = v
		}
	}
	if attachments != nil {
		node.Attachments = append([]Attachment(nil), attachments...)
	}
	node.UpdatedAt = now
	rec.State.UpdatedAt = now
	return f.writeRecordLocked(rec)
}

func (f *FileStore) UpdateWorkflowNodeInteraction(_ context.Context, runID, nodeID string, spec *InteractionSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	rec, err := f.readRecordLocked(runID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	node, exists := rec.State.Nodes[nodeID]
	if !exists {
		node = &NodeData{NodeID: nodeID, Status: StatusPending}
		rec.State.Nodes[nodeID] = node
	}
	node.PendingInteraction = cloneInteractionSpec(spec)
	node.UpdatedAt = now
	rec.State.UpdatedAt = now
	return f.writeRecordLocked(rec)
}

func (f *FileStore) RecordWorkflowEdgeTraces(_ context.Context, runID string, traces []EdgeTrace) error {
	if len(traces) == 0 {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()

	rec, err := f.readRecordLocked(runID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, tr := range traces {
		if tr.UpdatedAt.IsZero() {
			tr.UpdatedAt = now
		}
		rec.State.EdgeTraces = append(rec.State.EdgeTraces, tr)
	}
	rec.State.UpdatedAt = now
	return f.writeRecordLocked(rec)
}

func (f *FileStore) UpdateWorkflowGraph(_ context.Context, runID string, graph *Graph, d2Source, fingerprint string, addedNodes, removedNodes []string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	rec, err := f.readRecordLocked(runID)
	if err != nil {
		return 0, err
	}
	now := time.Now().UTC()
	if rec.Meta.GraphVersion <= 0 {
		rec.Meta.GraphVersion = 1
	}
	rec.Meta.GraphVersion++
	if graph != nil {
		rec.Meta.Graph = cloneGraph(graph)
	}
	if d2Source != "" {
		rec.Meta.D2Source = d2Source
	}
	if fingerprint != "" {
		rec.Meta.Fingerprint = fingerprint
	}
	rec.Meta.UpdatedAt = now

	for _, id := range removedNodes {
		delete(rec.State.Nodes, id)
	}
	for _, id := range addedNodes {
		if rec.State.Nodes[id] == nil {
			rec.State.Nodes[id] = &NodeData{
				NodeID:    id,
				Status:    StatusPending,
				UpdatedAt: now,
			}
		}
	}
	rec.State.UpdatedAt = now
	if err := f.writeRecordLocked(rec); err != nil {
		return 0, err
	}
	return rec.Meta.GraphVersion, nil
}

func (f *FileStore) ResetWorkflowNodes(_ context.Context, runID string, nodeIDs []string, clearGuardrailApproval bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	rec, err := f.readRecordLocked(runID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, nodeID := range nodeIDs {
		node, exists := rec.State.Nodes[nodeID]
		if !exists {
			node = &NodeData{NodeID: nodeID}
			rec.State.Nodes[nodeID] = node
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
	rec.State.UpdatedAt = now
	return f.writeRecordLocked(rec)
}
