package flow

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

func TestStores_PersistenceResetAndDeepCopy(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	stores := []struct {
		name  string
		store WorkflowStore
	}{
		{name: "MemoryStore", store: NewMemoryStore()},
	}
	fs, err := NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore error = %v", err)
	}
	stores = append(stores, struct {
		name  string
		store WorkflowStore
	}{name: "FileStore", store: fs})

	for _, tc := range stores {
		t.Run(tc.name, func(t *testing.T) {
			meta := &WorkflowRunMeta{
				ID:         "run/weird:1",
				WorkflowID: "wf-1",
				Name:       "test",
				Status:     StatusPending,
			}
			initNodes := []*NodeData{
				{NodeID: "a", Status: StatusPending, Inputs: map[string]any{"x": "1"}},
				{NodeID: "gate", Status: StatusPending, Inputs: map[string]any{"approved": true, "review_comment": "ok"}},
			}
			if err := tc.store.CreateWorkflowRun(ctx, meta, initNodes); err != nil {
				t.Fatalf("CreateWorkflowRun error = %v", err)
			}

			if err := tc.store.UpdateWorkflowNodeStatus(ctx, meta.ID, "a", StatusRunning, nil); err != nil {
				t.Fatalf("UpdateWorkflowNodeStatus running error = %v", err)
			}
			if err := tc.store.UpdateWorkflowNodeStatus(ctx, meta.ID, "a", StatusSucceeded, map[string]any{"score": 90}); err != nil {
				t.Fatalf("UpdateWorkflowNodeStatus succeeded error = %v", err)
			}

			_, state, err := tc.store.GetWorkflowRun(ctx, meta.ID)
			if err != nil {
				t.Fatalf("GetWorkflowRun error = %v", err)
			}
			if state.Nodes["a"].Attempts != 1 || state.Nodes["a"].Outputs["score"] == nil {
				t.Fatalf("unexpected node state: %+v", state.Nodes["a"])
			}

			// Mutating snapshot must not corrupt stored state.
			state.Nodes["a"].Outputs["score"] = 0
			_, state2, err := tc.store.GetWorkflowRun(ctx, meta.ID)
			if err != nil {
				t.Fatalf("GetWorkflowRun 2 error = %v", err)
			}
			if fmt.Sprint(state2.Nodes["a"].Outputs["score"]) != "90" {
				t.Fatalf("snapshot mutation leaked into store: %#v", state2.Nodes["a"].Outputs)
			}

			if err := tc.store.ResetWorkflowNodes(ctx, meta.ID, []string{"a", "gate"}, true); err != nil {
				t.Fatalf("ResetWorkflowNodes error = %v", err)
			}
			_, state3, err := tc.store.GetWorkflowRun(ctx, meta.ID)
			if err != nil {
				t.Fatalf("GetWorkflowRun 3 error = %v", err)
			}
			if state3.Nodes["a"].Status != StatusPending || len(state3.Nodes["a"].Outputs) != 0 {
				t.Fatalf("expected node a reset, got %+v", state3.Nodes["a"])
			}
			if _, hasApproved := state3.Nodes["gate"].Inputs["approved"]; hasApproved {
				t.Fatalf("expected guardrail approval cleared, got %+v", state3.Nodes["gate"].Inputs)
			}
		})
	}
}

func TestFileStore_ReopenAndConcurrency(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	ctx := context.Background()
	fs, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore error = %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := fmt.Sprintf("run-%d", idx)
			if err := fs.CreateWorkflowRun(ctx, &WorkflowRunMeta{ID: id, WorkflowID: "wf"}, []*NodeData{{NodeID: "n1"}}); err != nil {
				t.Errorf("CreateWorkflowRun(%s) error = %v", id, err)
				return
			}
			if err := fs.UpdateWorkflowNodeStatus(ctx, id, "n1", StatusSucceeded, map[string]any{"idx": idx}); err != nil {
				t.Errorf("UpdateWorkflowNodeStatus(%s) error = %v", id, err)
			}
		}(i)
	}
	wg.Wait()

	reopened, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("reopen NewFileStore error = %v", err)
	}
	runs, err := reopened.ListWorkflowRuns(ctx)
	if err != nil {
		t.Fatalf("ListWorkflowRuns error = %v", err)
	}
	if len(runs) != 6 {
		t.Fatalf("len(runs) = %d, want 6", len(runs))
	}
}
