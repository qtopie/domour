package d2

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/qtopie/domour/ark/flow"
)

func TestParseAndExecuteD2Workflow(t *testing.T) {
	t.Parallel()

	src := `
direction: right
vars: {
  env: prod
}

start: "Start" {
  class: trigger
}
check: "Score Check" { class: step; action: scorer }
deploy: "Deploy" {
  class: step
  action: rec
}
fallback: "Fallback" {
  class: step
  action: rec
}

start -> check
check -> deploy: "outputs.score >= 80 && vars.env == 'prod'"
check -> fallback: "default"
`

	g, err := Parse(src)
	if err != nil {
		t.Fatalf("Parse error = %v", err)
	}
	if g.Vars["env"] != "prod" {
		t.Fatalf("Vars[env] = %q, want prod", g.Vars["env"])
	}
	if g.Nodes["start"].Type != flow.NodeTypeTrigger {
		t.Fatalf("start.Type = %q, want trigger", g.Nodes["start"].Type)
	}
	if len(g.Edges) != 3 {
		t.Fatalf("len(Edges) = %d, want 3", len(g.Edges))
	}

	store := flow.NewMemoryStore()
	eng := flow.NewEngine(store, flow.WithGraphParser(Parse))
	eng.RegisterAction("scorer", flow.ActionFunc(func(actx *flow.ActionContext) (map[string]any, error) {
		return map[string]any{"score": 90}, nil
	}))
	eng.RegisterAction("rec", flow.ActionFunc(func(actx *flow.ActionContext) (map[string]any, error) {
		return map[string]any{"ran": true}, nil
	}))

	ctx := context.Background()
	_ = store.CreateWorkflowRun(ctx, &flow.WorkflowRunMeta{
		ID:          "d2-run-1",
		WorkflowID:  "wf-d2",
		D2Source:    src,
		Fingerprint: ComputeFingerprint(src),
	}, nil)

	if err := eng.Execute(ctx, "d2-run-1"); err != nil {
		t.Fatalf("Execute error = %v", err)
	}
	_, state, _ := store.GetWorkflowRun(ctx, "d2-run-1")
	if state.Nodes["deploy"].Status != flow.StatusSucceeded || state.Nodes["fallback"].Status != flow.StatusSkipped {
		t.Fatalf("unexpected statuses: deploy=%q fallback=%q", state.Nodes["deploy"].Status, state.Nodes["fallback"].Status)
	}
}

func TestParse_ChainedEdgesInvalidEdgeAndEnsureStartEnd(t *testing.T) {
	t.Parallel()

	chained := `
a: "A"
b: "B"
c: "C"
a -> b -> c
`
	g, err := Parse(chained)
	if err != nil {
		t.Fatalf("Parse chained error = %v", err)
	}
	if len(g.Edges) != 2 || g.Edges[0].From != "a" || g.Edges[1].To != "c" {
		t.Fatalf("unexpected chained edges: %+v", g.Edges)
	}

	normalized := EnsureStartEndNodes(chained)
	if !strings.Contains(normalized, "start -> a") || !strings.Contains(normalized, "c -> end") {
		t.Fatalf("EnsureStartEndNodes output unexpected:\n%s", normalized)
	}

	if _, err := Parse("a: \"A\"\na -> missing"); !errors.Is(err, flow.ErrInvalidEdge) {
		t.Fatalf("expected ErrInvalidEdge, got %v", err)
	}
}
