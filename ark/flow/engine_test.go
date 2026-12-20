package flow

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestEngine_ConditionalBranchingAndSkippedNodes(t *testing.T) {
	t.Parallel()

	g := NewGraph().
		SetVar("env", "prod").
		AddNode(&Node{ID: "start", Type: NodeTypeTrigger}).
		AddNode(&Node{ID: "check", Type: NodeTypeDefault, Attributes: map[string]string{"action": "scorer"}}).
		AddNode(&Node{ID: "deploy", Type: NodeTypeDefault, Attributes: map[string]string{"action": "record"}}).
		AddNode(&Node{ID: "fallback", Type: NodeTypeDefault, Attributes: map[string]string{"action": "record"}}).
		AddEdge(&Edge{From: "start", To: "check"}).
		AddEdge(&Edge{From: "check", To: "deploy", Condition: `outputs.score >= 80 && vars.env == "prod"`}).
		AddEdge(&Edge{From: "check", To: "fallback", Condition: `default`})

	fs, err := NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore error = %v", err)
	}
	eng := NewEngine(fs)

	var executed []string
	eng.RegisterAction("scorer", ActionFunc(func(actx *ActionContext) (map[string]any, error) {
		executed = append(executed, actx.Node.ID)
		return map[string]any{"score": 92}, nil
	}))
	eng.RegisterAction("record", ActionFunc(func(actx *ActionContext) (map[string]any, error) {
		executed = append(executed, actx.Node.ID)
		return map[string]any{"ran": actx.Node.ID}, nil
	}))

	ctx := context.Background()
	if err := fs.CreateWorkflowRun(ctx, &WorkflowRunMeta{ID: "run-cond", WorkflowID: "wf", Graph: g}, nil); err != nil {
		t.Fatalf("CreateWorkflowRun error = %v", err)
	}

	if err := eng.Execute(ctx, "run-cond"); err != nil {
		t.Fatalf("Execute error = %v", err)
	}

	_, state, err := fs.GetWorkflowRun(ctx, "run-cond")
	if err != nil {
		t.Fatalf("GetWorkflowRun error = %v", err)
	}
	if state.Status != StatusSucceeded {
		t.Fatalf("run status = %q, want %q", state.Status, StatusSucceeded)
	}
	if state.Nodes["deploy"].Status != StatusSucceeded {
		t.Fatalf("deploy status = %q, want succeeded", state.Nodes["deploy"].Status)
	}
	if state.Nodes["fallback"].Status != StatusSkipped {
		t.Fatalf("fallback status = %q, want skipped", state.Nodes["fallback"].Status)
	}
	if len(executed) != 2 || executed[0] != "check" || executed[1] != "deploy" {
		t.Fatalf("executed = %v, want [check deploy]", executed)
	}
}

func TestEngine_DiamondFanInAndOuterLoop(t *testing.T) {
	t.Parallel()

	g := NewGraph().
		AddNode(&Node{ID: "start", Type: NodeTypeTrigger}).
		AddNode(&Node{ID: "a1", Type: NodeTypeDefault, Attributes: map[string]string{"action": "mark"}}).
		AddNode(&Node{ID: "a2", Type: NodeTypeDefault, Attributes: map[string]string{"action": "mark"}}).
		AddNode(&Node{ID: "b1", Type: NodeTypeDefault, Attributes: map[string]string{"action": "mark"}}).
		AddNode(&Node{ID: "join", Type: NodeTypeDefault, Attributes: map[string]string{"action": "join"}}).
		AddEdge(&Edge{From: "start", To: "a1"}).
		AddEdge(&Edge{From: "start", To: "b1"}).
		AddEdge(&Edge{From: "a1", To: "a2"}).
		AddEdge(&Edge{From: "a2", To: "join"}).
		AddEdge(&Edge{From: "b1", To: "join"}).
		AddEdge(&Edge{From: "join", To: "start", Condition: `outputs.retry == true`})

	store := NewMemoryStore()
	eng := NewEngine(store)

	var mu sync.Mutex
	var order []string
	var joinCount int
	eng.RegisterAction("mark", ActionFunc(func(actx *ActionContext) (map[string]any, error) {
		mu.Lock()
		order = append(order, actx.Node.ID)
		mu.Unlock()
		return map[string]any{"ok": true}, nil
	}))
	eng.RegisterAction("join", ActionFunc(func(actx *ActionContext) (map[string]any, error) {
		mu.Lock()
		order = append(order, "join")
		mu.Unlock()
		joinCount++
		// Verify both upstream outputs are visible in state.
		if actx.State.Nodes["a2"].Outputs["ok"] != true || actx.State.Nodes["b1"].Outputs["ok"] != true {
			return nil, fmt.Errorf("missing upstream outputs before join")
		}
		return map[string]any{"retry": joinCount == 1}, nil
	}))

	ctx := context.Background()
	_ = store.CreateWorkflowRun(ctx, &WorkflowRunMeta{ID: "run-diamond", WorkflowID: "wf", Graph: g}, nil)
	if err := eng.Execute(ctx, "run-diamond"); err != nil {
		t.Fatalf("Execute error = %v", err)
	}

	if joinCount != 2 {
		t.Fatalf("joinCount = %d, want 2 (initial + 1 outer retry)", joinCount)
	}
	// First pass: a1, a2, b1 all run before join.
	if order[3] != "join" {
		t.Fatalf("expected join at index 3 after [a1 a2 b1], got order=%v", order)
	}
}

func TestEngine_BoundedCycleAndMaxSteps(t *testing.T) {
	t.Parallel()

	// 1. Bounded cycle converges in 2 attempts.
	g := NewGraph().
		AddNode(&Node{ID: "review", Type: NodeTypeDefault, Attributes: map[string]string{"action": "review"}}).
		AddNode(&Node{ID: "fix", Type: NodeTypeDefault, Attributes: map[string]string{"action": "fix"}}).
		AddNode(&Node{ID: "done", Type: NodeTypeDefault}).
		AddEdge(&Edge{From: "review", To: "fix", Condition: `outputs.passed == false`}).
		AddEdge(&Edge{From: "review", To: "done", Condition: `outputs.passed == true`}).
		AddEdge(&Edge{From: "fix", To: "review"})

	store := NewMemoryStore()
	eng := NewEngine(store, WithMaxSteps(20))

	eng.RegisterAction("review", ActionFunc(func(actx *ActionContext) (map[string]any, error) {
		return map[string]any{"passed": actx.NodeData.Attempts >= 2}, nil
	}))
	eng.RegisterAction("fix", ActionFunc(func(actx *ActionContext) (map[string]any, error) {
		return map[string]any{"fixed": true}, nil
	}))

	ctx := context.Background()
	_ = store.CreateWorkflowRun(ctx, &WorkflowRunMeta{ID: "run-cycle", WorkflowID: "wf", Graph: g}, nil)
	if err := eng.Execute(ctx, "run-cycle"); err != nil {
		t.Fatalf("Execute cycle error = %v", err)
	}

	_, state, _ := store.GetWorkflowRun(ctx, "run-cycle")
	if state.Nodes["review"].Attempts != 2 || state.Nodes["done"].Status != StatusSucceeded {
		t.Fatalf("unexpected cycle state: review=%+v done=%+v", state.Nodes["review"], state.Nodes["done"])
	}

	// 2. Infinite loop stops with ErrMaxStepsExceeded.
	infGraph := NewGraph().
		AddNode(&Node{ID: "a", Type: NodeTypeDefault}).
		AddNode(&Node{ID: "b", Type: NodeTypeDefault}).
		AddEdge(&Edge{From: "a", To: "b"}).
		AddEdge(&Edge{From: "b", To: "a"})

	engBounded := NewEngine(store, WithMaxSteps(5))
	_ = store.CreateWorkflowRun(ctx, &WorkflowRunMeta{ID: "run-inf", WorkflowID: "wf", Graph: infGraph}, nil)
	err := engBounded.Execute(ctx, "run-inf")
	if !errors.Is(err, ErrMaxStepsExceeded) {
		t.Fatalf("expected ErrMaxStepsExceeded, got %v", err)
	}
}

func TestEngine_GuardrailSuspendRewindAndCustomSuspend(t *testing.T) {
	t.Parallel()

	g := NewGraph().
		AddNode(&Node{ID: "plan", Type: NodeTypeDefault, Attributes: map[string]string{"action": "plan"}}).
		AddNode(&Node{ID: "gate", Type: NodeTypeGuardrail, Label: "Approve Plan"}).
		AddNode(&Node{ID: "ship", Type: NodeTypeDefault}).
		AddEdge(&Edge{From: "plan", To: "gate"}).
		AddEdge(&Edge{From: "gate", To: "ship"})

	fs, err := NewFileStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewFileStore error = %v", err)
	}
	eng := NewEngine(fs)

	var seenFeedback string
	var seenLoopCount any
	eng.RegisterAction("plan", ActionFunc(func(actx *ActionContext) (map[string]any, error) {
		if fb, ok := actx.NodeData.Inputs["human_feedback"].(string); ok {
			seenFeedback = fb
		}
		seenLoopCount = actx.NodeData.Inputs["loop_count"]
		return map[string]any{"plan": "v1"}, nil
	}))

	ctx := context.Background()
	_ = fs.CreateWorkflowRun(ctx, &WorkflowRunMeta{ID: "run-gate", WorkflowID: "wf", Graph: g}, nil)

	// 1. Initial Execute suspends at guardrail.
	if err := eng.Execute(ctx, "run-gate"); err != nil {
		t.Fatalf("Execute 1 error = %v", err)
	}
	_, st1, _ := fs.GetWorkflowRun(ctx, "run-gate")
	if st1.Status != StatusWaitingApproval || st1.Nodes["gate"].Status != StatusWaitingApproval {
		t.Fatalf("expected waiting_approval, got run=%q gate=%q", st1.Status, st1.Nodes["gate"].Status)
	}

	// 2. Rewind to "plan" with human feedback.
	if err := eng.Resume(ctx, "run-gate", ResumeRequest{
		RewindTo: "plan",
		Comment:  "add unit tests",
	}); err != nil {
		t.Fatalf("Resume RewindTo error = %v", err)
	}
	if seenFeedback != "add unit tests" || fmt.Sprint(seenLoopCount) != "1" {
		t.Fatalf("expected feedback='add unit tests' loop_count=1, got (%q, %v)", seenFeedback, seenLoopCount)
	}
	_, st2, _ := fs.GetWorkflowRun(ctx, "run-gate")
	if st2.Status != StatusWaitingApproval {
		t.Fatalf("expected second pause at guardrail, got %q", st2.Status)
	}

	// 3. Approve guardrail -> ship executes and run succeeds.
	if err := eng.Resume(ctx, "run-gate", ResumeRequest{
		NodeID:   "gate",
		Approved: true,
		Comment:  "lgtm",
	}); err != nil {
		t.Fatalf("Resume Approve error = %v", err)
	}
	_, st3, _ := fs.GetWorkflowRun(ctx, "run-gate")
	if st3.Status != StatusSucceeded || st3.Nodes["ship"].Status != StatusSucceeded {
		t.Fatalf("expected succeeded after approval, got run=%q ship=%q", st3.Status, st3.Nodes["ship"].Status)
	}

	// 4. Custom Action returning ErrSuspend.
	gSuspend := NewGraph().
		AddNode(&Node{ID: "wait", Type: NodeTypeDefault, Attributes: map[string]string{"action": "waiter"}}).
		AddNode(&Node{ID: "next", Type: NodeTypeDefault}).
		AddEdge(&Edge{From: "wait", To: "next"})

	eng.RegisterAction("waiter", ActionFunc(func(actx *ActionContext) (map[string]any, error) {
		if actx.NodeData.Inputs != nil && actx.NodeData.Inputs["ready"] == true {
			return map[string]any{"resumed": true}, nil
		}
		return nil, Suspend("need input", map[string]any{"prompt": "who?"})
	}))

	_ = fs.CreateWorkflowRun(ctx, &WorkflowRunMeta{ID: "run-custom-suspend", WorkflowID: "wf", Graph: gSuspend}, nil)
	if err := eng.Execute(ctx, "run-custom-suspend"); err != nil {
		t.Fatalf("custom suspend Execute error = %v", err)
	}
	_, stS, _ := fs.GetWorkflowRun(ctx, "run-custom-suspend")
	if stS.Status != StatusWaitingApproval || stS.Nodes["wait"].Outputs["prompt"] != "who?" {
		t.Fatalf("expected waiting_approval with suspend outputs, got %+v", stS.Nodes["wait"])
	}
}

func TestEngine_GuardrailRejectionBranch(t *testing.T) {
	t.Parallel()

	g := NewGraph().
		AddNode(&Node{ID: "gate", Type: NodeTypeGuardrail}).
		AddNode(&Node{ID: "deploy", Type: NodeTypeDefault}).
		AddNode(&Node{ID: "cleanup", Type: NodeTypeDefault}).
		AddEdge(&Edge{From: "gate", To: "deploy", Condition: `outputs.approved == true`}).
		AddEdge(&Edge{From: "gate", To: "cleanup", Condition: `outputs.approved == false`})

	store := NewMemoryStore()
	eng := NewEngine(store)
	ctx := context.Background()
	_ = store.CreateWorkflowRun(ctx, &WorkflowRunMeta{ID: "run-rej", WorkflowID: "wf", Graph: g}, nil)

	_ = eng.Execute(ctx, "run-rej")
	if err := eng.Resume(ctx, "run-rej", ResumeRequest{NodeID: "gate", Approved: false, Comment: "nope"}); err != nil {
		t.Fatalf("Resume reject error = %v", err)
	}

	_, state, _ := store.GetWorkflowRun(ctx, "run-rej")
	if state.Status != StatusSucceeded {
		t.Fatalf("run status = %q, want succeeded via rejection branch", state.Status)
	}
	if state.Nodes["cleanup"].Status != StatusSucceeded || state.Nodes["deploy"].Status != StatusSkipped {
		t.Fatalf("unexpected branch statuses: cleanup=%q deploy=%q", state.Nodes["cleanup"].Status, state.Nodes["deploy"].Status)
	}
}

func TestEngine_ConcurrentRunsCancelAndOTel(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	prevTP := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer func() {
		otel.SetTracerProvider(prevTP)
		_ = tp.Shutdown(context.Background())
	}()

	g := NewGraph().
		AddNode(&Node{ID: "slow", Type: NodeTypeDefault, Attributes: map[string]string{"action": "slow"}})

	store := NewMemoryStore()
	eng := NewEngine(store)

	var inFlight atomic.Int32
	var maxInFlight atomic.Int32
	barrier := make(chan struct{})
	eng.RegisterAction("slow", ActionFunc(func(actx *ActionContext) (map[string]any, error) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		if cur == 2 {
			close(barrier)
		}
		select {
		case <-barrier:
		case <-time.After(2 * time.Second):
		}
		inFlight.Add(-1)
		return map[string]any{"done": true}, nil
	}))

	ctx := context.Background()
	_ = store.CreateWorkflowRun(ctx, &WorkflowRunMeta{ID: "r-a", WorkflowID: "wf", Graph: g}, nil)
	_ = store.CreateWorkflowRun(ctx, &WorkflowRunMeta{ID: "r-b", WorkflowID: "wf", Graph: g}, nil)

	var wg sync.WaitGroup
	wg.Add(2)
	for _, id := range []string{"r-a", "r-b"} {
		go func(runID string) {
			defer wg.Done()
			if err := eng.Execute(ctx, runID); err != nil {
				t.Errorf("Execute(%s) error = %v", runID, err)
			}
		}(id)
	}
	wg.Wait()

	if maxInFlight.Load() < 2 {
		t.Fatalf("expected concurrent multi-run execution (maxInFlight >= 2), got %d", maxInFlight.Load())
	}

	// Verify OTel spans recorded.
	spans := sr.Ended()
	var sawExec, sawNode bool
	for _, sp := range spans {
		switch sp.Name() {
		case "domour.flow.execute":
			sawExec = true
		case "domour.flow.node":
			sawNode = true
		}
	}
	if !sawExec || !sawNode {
		t.Fatalf("expected domour.flow.execute and domour.flow.node OTel spans, got exec=%v node=%v", sawExec, sawNode)
	}

	// Verify context cancellation marks run canceled.
	cancelGraph := NewGraph().
		AddNode(&Node{ID: "n1", Type: NodeTypeDefault}).
		AddNode(&Node{ID: "n2", Type: NodeTypeDefault}).
		AddEdge(&Edge{From: "n1", To: "n2"})
	_ = store.CreateWorkflowRun(ctx, &WorkflowRunMeta{ID: "r-cancel", WorkflowID: "wf", Graph: cancelGraph}, nil)
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := eng.Execute(cancelCtx, "r-cancel"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	_, canceledState, _ := store.GetWorkflowRun(ctx, "r-cancel")
	if canceledState.Status != StatusCanceled {
		t.Fatalf("expected canceled status, got %q", canceledState.Status)
	}
}
