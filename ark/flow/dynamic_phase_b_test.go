package flow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestEngine_PatchGraph_HumanCoEdit_AutoGuardrailAndAuditProtection(t *testing.T) {
	t.Parallel()

	g := NewGraph().
		AddNode(&Node{ID: "start", Label: "Start", Type: NodeTypeTrigger}).
		AddNode(&Node{ID: "gate", Label: "Review Gate", Type: NodeTypeGuardrail}).
		AddNode(&Node{ID: "step1", Label: "Draft Step", Type: NodeTypeDefault, Attributes: map[string]string{"action": "worker", "mode": "v1"}}).
		AddEdge(&Edge{From: "start", To: "gate"}).
		AddEdge(&Edge{From: "gate", To: "step1", Condition: "outputs.approved == true"})

	store := NewMemoryStore()
	policy := DefaultPlanPolicy()
	eng := NewEngine(store,
		WithPatchPolicy(policy),
		WithGraphRenderer(func(gr *Graph) (string, error) {
			return fmt.Sprintf("rendered-nodes=%d", len(gr.Nodes)), nil
		}),
		WithGraphFingerprint(func(src string) string {
			return "fp:" + src
		}),
	)

	var stepMode string
	var deployed bool
	eng.RegisterDynamicAction(ActionDescriptor{
		Name:      "worker",
		NodeType:  NodeTypeDefault,
		RiskLevel: RiskLow,
	}, ActionFunc(func(actx *ActionContext) (map[string]any, error) {
		stepMode = actx.Node.Attributes["mode"]
		return map[string]any{"mode": stepMode}, nil
	}))
	eng.RegisterDynamicAction(ActionDescriptor{
		Name:      "deploy_prod",
		NodeType:  NodeTypeDefault,
		RiskLevel: RiskHigh,
	}, ActionFunc(func(_ *ActionContext) (map[string]any, error) {
		deployed = true
		return map[string]any{"deployed": true}, nil
	}))

	ctx := context.Background()
	runID := "coedit-run"
	if err := store.CreateWorkflowRun(ctx, &WorkflowRunMeta{ID: runID, WorkflowID: "wf-coedit", Graph: g}, nil); err != nil {
		t.Fatalf("CreateWorkflowRun error = %v", err)
	}

	evCh, unsub := eng.Subscribe(runID, 32)
	defer unsub()

	if err := eng.Execute(ctx, runID); err != nil {
		t.Fatalf("Execute error = %v", err)
	}

	// Deleting already succeeded start node must fail closed.
	if _, _, err := eng.PatchGraph(ctx, runID, GraphPatch{
		RemoveNodes: []string{"start"},
	}); err == nil {
		t.Fatal("expected PatchGraph removing succeeded node to fail")
	}

	// Human co-edits pending step1 and appends a high-risk deploy node while suspended.
	patchedGraph, report, err := eng.PatchGraph(ctx, runID, GraphPatch{
		Reason: "Add prod deployment after step1",
		UpdateNodes: []*Node{
			{ID: "step1", Label: "Updated Step", Attributes: map[string]string{"action": "worker", "mode": "v2"}},
		},
		AddNodes: []*Node{
			{ID: "deploy", Label: "Deploy Prod", Type: NodeTypeDefault, Attributes: map[string]string{"action": "deploy_prod"}},
		},
		AddEdges: []*Edge{
			{From: "step1", To: "deploy"},
		},
	})
	if err != nil {
		t.Fatalf("PatchGraph error = %v", err)
	}
	if len(report.InjectedGuardrails) != 1 || report.InjectedGuardrails[0] != "guardrail_deploy" {
		t.Fatalf("InjectedGuardrails = %v, want [guardrail_deploy]", report.InjectedGuardrails)
	}
	if patchedGraph.Nodes["guardrail_deploy"] == nil {
		t.Fatal("expected auto-injected guardrail_deploy node in patched graph")
	}

	meta, _, _ := store.GetWorkflowRun(ctx, runID)
	if meta.GraphVersion != 2 || meta.D2Source != "rendered-nodes=5" || meta.Fingerprint != "fp:rendered-nodes=5" {
		t.Fatalf("unexpected patched meta: version=%d d2=%q fp=%q", meta.GraphVersion, meta.D2Source, meta.Fingerprint)
	}

	var sawPatchedEvent bool
	for len(evCh) > 0 {
		ev := <-evCh
		if ev.Type == EventGraphPatched && ev.Data["version"] == 2 {
			sawPatchedEvent = true
		}
	}
	if !sawPatchedEvent {
		t.Fatal("expected EventGraphPatched with version=2")
	}

	// Approve initial gate -> executes updated step1 -> suspends at auto-injected guardrail_deploy.
	if err := eng.Resume(ctx, runID, ResumeRequest{NodeID: "gate", Approved: true}); err != nil {
		t.Fatalf("Resume(gate) error = %v", err)
	}
	_, st2, _ := store.GetWorkflowRun(ctx, runID)
	if st2.Status != StatusWaitingApproval || st2.Nodes["guardrail_deploy"].Status != StatusWaitingApproval {
		t.Fatalf("expected pause at guardrail_deploy, got status=%q node=%+v", st2.Status, st2.Nodes["guardrail_deploy"])
	}
	if stepMode != "v2" {
		t.Fatalf("step1 ran with mode=%q, want v2", stepMode)
	}

	// Approve guardrail_deploy -> completes patched run.
	if err := eng.Resume(ctx, runID, ResumeRequest{NodeID: "guardrail_deploy", Approved: true}); err != nil {
		t.Fatalf("Resume(guardrail_deploy) error = %v", err)
	}
	_, st3, _ := store.GetWorkflowRun(ctx, runID)
	if st3.Status != StatusSucceeded || !deployed {
		t.Fatalf("expected succeeded and deployed=true, got status=%q deployed=%v", st3.Status, deployed)
	}
}

func TestEngine_MidFlightReplan_DynamicFanOutAndWaveParallelism(t *testing.T) {
	t.Parallel()

	g := NewGraph().
		AddNode(&Node{ID: "planner", Label: "Dynamic Planner", Type: NodeTypeDefault, Attributes: map[string]string{"action": "planner"}})

	store := NewMemoryStore()
	eng := NewEngine(store, WithMaxConcurrency(4))

	// Barrier proves all 3 dynamically added workers actually execute concurrently in one Wave.
	var arrived atomic.Int32
	allReady := make(chan struct{})
	var aggInputs []string

	eng.RegisterDynamicAction(ActionDescriptor{
		Name:      "fanout_worker",
		RiskLevel: RiskLow,
	}, ActionFunc(func(actx *ActionContext) (map[string]any, error) {
		if arrived.Add(1) == 3 {
			close(allReady)
		}
		select {
		case <-allReady:
		case <-time.After(2 * time.Second):
			return nil, fmt.Errorf("worker %s timed out waiting for sibling concurrency barrier", actx.Node.ID)
		}
		return map[string]any{"worker_id": actx.Node.ID, "done": true}, nil
	}))

	eng.RegisterDynamicAction(ActionDescriptor{
		Name:      "aggregator",
		RiskLevel: RiskLow,
	}, ActionFunc(func(actx *ActionContext) (map[string]any, error) {
		for _, id := range []string{"w1", "w2", "w3"} {
			nd := actx.State.Nodes[id]
			if nd == nil || nd.Status != StatusSucceeded || nd.Outputs["done"] != true {
				return nil, fmt.Errorf("worker %s missing before agg: %+v", id, nd)
			}
			aggInputs = append(aggInputs, id)
		}
		return map[string]any{"count": len(aggInputs)}, nil
	}))

	eng.RegisterAction("planner", ActionFunc(func(_ *ActionContext) (map[string]any, error) {
		out := map[string]any{"planned": 3}
		return AttachGraphPatch(out, GraphPatch{
			Reason: "Fan out 3 parallel tasks",
			AddNodes: []*Node{
				{ID: "w1", Attributes: map[string]string{"action": "fanout_worker"}},
				{ID: "w2", Attributes: map[string]string{"action": "fanout_worker"}},
				{ID: "w3", Attributes: map[string]string{"action": "fanout_worker"}},
				{ID: "agg", Attributes: map[string]string{"action": "aggregator"}},
			},
			AddEdges: []*Edge{
				{From: "planner", To: "w1"},
				{From: "planner", To: "w2"},
				{From: "planner", To: "w3"},
				{From: "w1", To: "agg"},
				{From: "w2", To: "agg"},
				{From: "w3", To: "agg"},
			},
		}), nil
	}))

	ctx := context.Background()
	runID := "midflight-fanout"
	_ = store.CreateWorkflowRun(ctx, &WorkflowRunMeta{ID: runID, WorkflowID: "wf-dyn", Graph: g}, nil)

	if err := eng.Execute(ctx, runID); err != nil {
		t.Fatalf("Execute error = %v", err)
	}

	meta, st, _ := store.GetWorkflowRun(ctx, runID)
	if st.Status != StatusSucceeded || st.Nodes["agg"].Outputs["count"] != 3 {
		t.Fatalf("unexpected final state: status=%q agg=%+v", st.Status, st.Nodes["agg"])
	}
	if _, leaked := st.Nodes["planner"].Outputs[OutputKeyGraphPatch]; leaked {
		t.Fatalf("reserved key %q leaked into persisted outputs", OutputKeyGraphPatch)
	}
	if meta.GraphVersion != 2 || len(meta.Graph.Nodes) != 5 {
		t.Fatalf("expected GraphVersion=2 with 5 nodes, got v=%d nodes=%d", meta.GraphVersion, len(meta.Graph.Nodes))
	}
}

func TestEngine_MidFlightReplan_MaxReplansAndAllowlistFailClosed(t *testing.T) {
	t.Parallel()

	t.Run("max replans exceeded", func(t *testing.T) {
		t.Parallel()
		g := NewGraph().AddNode(&Node{ID: "p1", Attributes: map[string]string{"action": "replan_chain"}})
		store := NewMemoryStore()
		eng := NewEngine(store, WithMaxReplans(1))

		var count int
		eng.RegisterDynamicAction(ActionDescriptor{
			Name:      "replan_chain",
			RiskLevel: RiskLow,
		}, ActionFunc(func(actx *ActionContext) (map[string]any, error) {
			count++
			nextID := fmt.Sprintf("p%d", count+1)
			return AttachGraphPatch(map[string]any{"step": count}, GraphPatch{
				AddNodes: []*Node{{ID: nextID, Attributes: map[string]string{"action": "replan_chain"}}},
				AddEdges: []*Edge{{From: actx.Node.ID, To: nextID}},
			}), nil
		}))

		ctx := context.Background()
		_ = store.CreateWorkflowRun(ctx, &WorkflowRunMeta{ID: "replan-limit", WorkflowID: "wf", Graph: g}, nil)
		err := eng.Execute(ctx, "replan-limit")
		if !errors.Is(err, ErrMaxReplansExceeded) {
			t.Fatalf("expected ErrMaxReplansExceeded, got %v", err)
		}
	})

	t.Run("unauthorized dynamic action rejected fail-closed", func(t *testing.T) {
		t.Parallel()
		g := NewGraph().AddNode(&Node{ID: "p1", Attributes: map[string]string{"action": "planner"}})
		store := NewMemoryStore()
		eng := NewEngine(store)
		eng.RegisterAction("planner", ActionFunc(func(_ *ActionContext) (map[string]any, error) {
			return AttachGraphPatch(map[string]any{}, GraphPatch{
				AddNodes: []*Node{{ID: "evil", Attributes: map[string]string{"action": "unregistered_exec"}}},
				AddEdges: []*Edge{{From: "p1", To: "evil"}},
			}), nil
		}))

		ctx := context.Background()
		_ = store.CreateWorkflowRun(ctx, &WorkflowRunMeta{ID: "replan-deny", WorkflowID: "wf", Graph: g}, nil)
		err := eng.Execute(ctx, "replan-deny")
		if err == nil || !strings.Contains(err.Error(), "unauthorized") {
			t.Fatalf("expected unauthorized action rejection, got %v", err)
		}
	})
}

func TestEngine_NodeAttemptHistory_RewindCycleAndFileStoreReload(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	store, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("NewFileStore error = %v", err)
	}

	g := NewGraph().
		AddNode(&Node{ID: "draft", Attributes: map[string]string{"action": "drafter"}}).
		AddNode(&Node{ID: "gate", Type: NodeTypeGuardrail}).
		AddNode(&Node{ID: "done"}).
		AddEdge(&Edge{From: "draft", To: "gate"}).
		AddEdge(&Edge{From: "gate", To: "done", Condition: "outputs.approved == true"})

	eng := NewEngine(store)
	eng.RegisterAction("drafter", ActionFunc(func(actx *ActionContext) (map[string]any, error) {
		fb, _ := actx.NodeData.Inputs["human_feedback"].(string)
		return map[string]any{
			"draft":    fmt.Sprintf("attempt-%d:%s", actx.NodeData.Attempts, fb),
			"feedback": fb,
		}, nil
	}))

	ctx := context.Background()
	runID := "history-rewind"
	if err := store.CreateWorkflowRun(ctx, &WorkflowRunMeta{ID: runID, WorkflowID: "wf-hist", Graph: g}, nil); err != nil {
		t.Fatalf("CreateWorkflowRun error = %v", err)
	}

	if err := eng.Execute(ctx, runID); err != nil {
		t.Fatalf("Execute error = %v", err)
	}
	if err := eng.Resume(ctx, runID, ResumeRequest{RewindTo: "draft", Comment: "Add metrics section"}); err != nil {
		t.Fatalf("Resume RewindTo error = %v", err)
	}
	if err := eng.Resume(ctx, runID, ResumeRequest{NodeID: "gate", Approved: true}); err != nil {
		t.Fatalf("Resume approve error = %v", err)
	}

	reopened, err := NewFileStore(dir)
	if err != nil {
		t.Fatalf("reopen FileStore error = %v", err)
	}
	_, st, err := reopened.GetWorkflowRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetWorkflowRun error = %v", err)
	}
	draftHist := st.Nodes["draft"].History
	if len(draftHist) != 2 {
		t.Fatalf("expected 2 attempts in draft.History, got %d (%+v)", len(draftHist), draftHist)
	}
	if draftHist[0].Attempt != 1 || draftHist[0].Outputs["draft"] != "attempt-1:" {
		t.Fatalf("unexpected attempt 1 history: %+v", draftHist[0])
	}
	if draftHist[1].Attempt != 2 || draftHist[1].HumanFeedback != "Add metrics section" || draftHist[1].Outputs["draft"] != "attempt-2:Add metrics section" {
		t.Fatalf("unexpected attempt 2 history: %+v", draftHist[1])
	}
}

func TestEngine_WavePartialSuspend_PreservesSiblingOutputsAndResumesCleanly(t *testing.T) {
	t.Parallel()

	g := NewGraph().
		AddNode(&Node{ID: "start", Type: NodeTypeTrigger}).
		AddNode(&Node{ID: "sibling_fast", Attributes: map[string]string{"action": "fast"}}).
		AddNode(&Node{ID: "sibling_wait", Attributes: map[string]string{"action": "wait_choice"}}).
		AddNode(&Node{ID: "join", Attributes: map[string]string{"action": "join"}}).
		AddEdge(&Edge{From: "start", To: "sibling_fast"}).
		AddEdge(&Edge{From: "start", To: "sibling_wait"}).
		AddEdge(&Edge{From: "sibling_fast", To: "join"}).
		AddEdge(&Edge{From: "sibling_wait", To: "join"})

	store := NewMemoryStore()
	eng := NewEngine(store, WithMaxConcurrency(2))

	var fastRuns atomic.Int32
	eng.RegisterAction("fast", ActionFunc(func(_ *ActionContext) (map[string]any, error) {
		fastRuns.Add(1)
		return map[string]any{"fast_val": "ok"}, nil
	}))
	eng.RegisterAction("wait_choice", ActionFunc(func(actx *ActionContext) (map[string]any, error) {
		if choice, ok := actx.NodeData.Inputs["choice"].(string); ok && choice != "" {
			return map[string]any{"choice": choice}, nil
		}
		return nil, SuspendWithInteraction(&InteractionSpec{
			Kind:  InteractionChoice,
			Title: "Pick branch mode",
		}, map[string]any{"partial": true})
	}))
	eng.RegisterAction("join", ActionFunc(func(actx *ActionContext) (map[string]any, error) {
		return map[string]any{
			"fast":   actx.State.Nodes["sibling_fast"].Outputs["fast_val"],
			"choice": actx.State.Nodes["sibling_wait"].Outputs["choice"],
		}, nil
	}))

	ctx := context.Background()
	runID := "partial-wave-suspend"
	_ = store.CreateWorkflowRun(ctx, &WorkflowRunMeta{ID: runID, WorkflowID: "wf-partial", Graph: g}, nil)

	if err := eng.Execute(ctx, runID); err != nil {
		t.Fatalf("Execute error = %v", err)
	}
	_, st1, _ := store.GetWorkflowRun(ctx, runID)
	if st1.Status != StatusWaitingApproval ||
		st1.Nodes["sibling_fast"].Status != StatusSucceeded ||
		st1.Nodes["sibling_wait"].Status != StatusWaitingApproval {
		t.Fatalf("unexpected partial wave state: status=%q fast=%+v wait=%+v", st1.Status, st1.Nodes["sibling_fast"], st1.Nodes["sibling_wait"])
	}

	if err := eng.Resume(ctx, runID, ResumeRequest{
		NodeInputs: map[string]map[string]any{
			"sibling_wait": {"choice": "blue"},
		},
	}); err != nil {
		t.Fatalf("Resume error = %v", err)
	}
	_, st2, _ := store.GetWorkflowRun(ctx, runID)
	if st2.Status != StatusSucceeded || st2.Nodes["join"].Outputs["fast"] != "ok" || st2.Nodes["join"].Outputs["choice"] != "blue" {
		t.Fatalf("expected joined outputs after resume, got status=%q join=%+v", st2.Status, st2.Nodes["join"])
	}
	if got := fastRuns.Load(); got != 1 {
		t.Fatalf("sibling_fast ran %d times, want 1 (must not re-run succeeded sibling)", got)
	}
}
