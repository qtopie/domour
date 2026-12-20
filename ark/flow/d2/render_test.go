package d2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"github.com/qtopie/domour/ark/flow"
	"github.com/qtopie/domour/ark/schema"
)

func TestRender_RoundTripAndDeterminism(t *testing.T) {
	t.Parallel()

	g := flow.NewGraph().
		SetVar("env", "prod").
		SetVar("owner", "platform-team").
		AddNode(&flow.Node{
			ID:    "start",
			Label: "Start Trigger",
			Type:  flow.NodeTypeTrigger,
			Shape: "circle",
		}).
		AddNode(&flow.Node{
			ID:    "analyze",
			Label: `Analyze "Inputs"`,
			Type:  flow.NodeTypeAgent,
			Attributes: map[string]string{
				"action":        "agent",
				"system_prompt": "Summarize user 'request' cleanly",
				"model":         "gpt-4o-mini",
			},
		}).
		AddNode(&flow.Node{
			ID:    "gate",
			Label: "Approval Gate",
			Type:  flow.NodeTypeGuardrail,
		}).
		AddNode(&flow.Node{
			ID:    "deploy",
			Label: "Deploy Release",
			Type:  flow.NodeTypeDefault,
			Attributes: map[string]string{
				"action": "deploy_app",
			},
		}).
		AddEdge(&flow.Edge{From: "start", To: "analyze"}).
		AddEdge(&flow.Edge{From: "analyze", To: "gate", Condition: `outputs.score >= 80 && vars.env == 'prod'`}).
		AddEdge(&flow.Edge{From: "gate", To: "deploy", Condition: `outputs.approved == true`})

	d2a, err := Render(g)
	if err != nil {
		t.Fatalf("Render error = %v", err)
	}
	d2b, err := Render(g)
	if err != nil {
		t.Fatalf("Render second call error = %v", err)
	}
	if d2a != d2b {
		t.Fatalf("Render output is not deterministic:\n--- A ---\n%s\n--- B ---\n%s", d2a, d2b)
	}

	parsed, err := Parse(d2a)
	if err != nil {
		t.Fatalf("Parse(Render(g)) error = %v\nD2:\n%s", err, d2a)
	}
	if !reflect.DeepEqual(parsed.Vars, g.Vars) {
		t.Fatalf("parsed Vars = %#v, want %#v", parsed.Vars, g.Vars)
	}
	if !reflect.DeepEqual(parsed.NodeOrder, g.NodeOrder) {
		t.Fatalf("parsed NodeOrder = %v, want %v", parsed.NodeOrder, g.NodeOrder)
	}
	for id, wantNode := range g.Nodes {
		gotNode := parsed.Nodes[id]
		if gotNode == nil {
			t.Fatalf("missing node %q after Parse(Render(g))", id)
		}
		if gotNode.Label != wantNode.Label || gotNode.Type != wantNode.Type || gotNode.Shape != wantNode.Shape {
			t.Fatalf("node %q mismatch: got %+v, want %+v", id, gotNode, wantNode)
		}
		for k, v := range wantNode.Attributes {
			if gotNode.Attributes[k] != v {
				t.Fatalf("node %q attr[%q] = %q, want %q", id, k, gotNode.Attributes[k], v)
			}
		}
	}
	if len(parsed.Edges) != len(g.Edges) {
		t.Fatalf("len(parsed.Edges) = %d, want %d", len(parsed.Edges), len(g.Edges))
	}
	for i, wantEdge := range g.Edges {
		gotEdge := parsed.Edges[i]
		if gotEdge.From != wantEdge.From || gotEdge.To != wantEdge.To || gotEdge.Condition != wantEdge.Condition {
			t.Fatalf("edge[%d] mismatch: got %+v, want %+v", i, gotEdge, wantEdge)
		}
	}
}

func TestRender_InvalidGraph(t *testing.T) {
	t.Parallel()

	if _, err := Render(nil); err == nil {
		t.Fatal("expected error for nil graph")
	}
	if _, err := Render(flow.NewGraph()); err == nil {
		t.Fatal("expected error for empty graph")
	}
	bad := flow.NewGraph().AddNode(&flow.Node{ID: "a"}).AddEdge(&flow.Edge{From: "a", To: "missing"})
	if _, err := Render(bad); err == nil {
		t.Fatal("expected error for graph with undefined edge target")
	}
}

func TestRender_RealD2Compiles(t *testing.T) {
	t.Parallel()

	bin, err := exec.LookPath("d2")
	if err != nil {
		if bin2, err2 := exec.LookPath("/usr/local/bin/d2"); err2 == nil {
			bin = bin2
		} else {
			t.Skip("d2 CLI not installed; skipping real d2 render compile test")
		}
	}

	g := flow.NewGraph().
		SetVar("env", "staging").
		AddNode(&flow.Node{ID: "start", Label: "Start", Type: flow.NodeTypeTrigger}).
		AddNode(&flow.Node{ID: "fetch", Label: "Fetch Data", Type: flow.NodeTypeDefault, Attributes: map[string]string{"action": "http_get"}}).
		AddNode(&flow.Node{ID: "guardrail_deploy", Label: "Approve Deploy", Type: flow.NodeTypeGuardrail}).
		AddNode(&flow.Node{ID: "deploy", Label: "Deploy", Type: flow.NodeTypeDefault, Attributes: map[string]string{"action": "deploy_prod"}}).
		AddEdge(&flow.Edge{From: "start", To: "fetch"}).
		AddEdge(&flow.Edge{From: "fetch", To: "guardrail_deploy", Condition: `outputs.ok == true && vars.env == 'staging'`}).
		AddEdge(&flow.Edge{From: "guardrail_deploy", To: "deploy", Condition: `outputs.approved == true`})

	d2Src, err := Render(g)
	if err != nil {
		t.Fatalf("Render error = %v", err)
	}

	cmd := exec.CommandContext(context.Background(), bin, "--theme", "0", "--pad", "20", "-", "-")
	cmd.Stdin = strings.NewReader(d2Src)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("real d2 CLI failed on rendered D2: %v\nstderr: %s\nD2:\n%s", err, stderr.String(), d2Src)
	}
	if !strings.Contains(stdout.String(), "<svg") {
		t.Fatalf("expected SVG output from d2 CLI, got:\n%s", stdout.String())
	}
}

type mockPlannerModel struct{}

func (m *mockPlannerModel) Generate(_ context.Context, _ []*schema.Message, _ ...schema.Option) (*schema.Message, error) {
	payload, _ := json.Marshal(map[string]any{
		"vars": map[string]any{"region": "cn"},
		"nodes": []map[string]any{
			{"id": "start", "label": "Start", "type": "trigger"},
			{"id": "collect", "label": "Collect", "action": "collect_metrics"},
			{"id": "notify", "label": "Notify", "action": "send_alert"},
		},
		"edges": []map[string]any{
			{"from": "start", "to": "collect"},
			{"from": "collect", "to": "notify", "condition": "outputs.alert == true && vars.region == 'cn'"},
		},
	})
	return schema.AssistantMessage("", []schema.ToolCall{
		{
			ID:       "tc-d2",
			Type:     "function",
			Function: schema.FunctionCall{Name: "submit_workflow_graph", Arguments: string(payload)},
		},
	}), nil
}

func (m *mockPlannerModel) Stream(_ context.Context, _ []*schema.Message, _ ...schema.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, errors.New("unused")
}

func TestSynthesizer_WithD2Render_And_EngineExecuteFromD2(t *testing.T) {
	t.Parallel()

	store := flow.NewMemoryStore()
	eng := flow.NewEngine(store, flow.WithGraphParser(Parse))
	eng.RegisterDynamicAction(flow.ActionDescriptor{
		Name:      "collect_metrics",
		RiskLevel: flow.RiskLow,
	}, flow.ActionFunc(func(_ *flow.ActionContext) (map[string]any, error) {
		return map[string]any{"alert": true}, nil
	}))
	eng.RegisterDynamicAction(flow.ActionDescriptor{
		Name:      "send_alert",
		RiskLevel: flow.RiskMedium,
	}, flow.ActionFunc(func(_ *flow.ActionContext) (map[string]any, error) {
		return map[string]any{"sent": true}, nil
	}))

	synth := flow.NewSynthesizerFromRegistry(&mockPlannerModel{}, eng.ActionRegistry(),
		flow.WithPlanRenderer(Render),
		flow.WithPlanFingerprint(ComputeFingerprint),
	)

	ctx := context.Background()
	plan, err := synth.Plan(ctx, "Collect metrics and send alert when needed")
	if err != nil {
		t.Fatalf("Plan error = %v", err)
	}
	if plan.D2Source == "" || plan.Fingerprint != ComputeFingerprint(plan.D2Source) {
		t.Fatalf("expected valid D2Source and SHA-256 fingerprint, got fp=%q d2=%q", plan.Fingerprint, plan.D2Source)
	}

	// Execute purely from synthesized D2Source (Graph nil) to verify full D2 round-trip compatibility.
	meta := plan.ToRunMeta("d2-synth-run", "wf-d2-synth", "D2 Synthesized Flow")
	meta.Graph = nil
	if err := store.CreateWorkflowRun(ctx, meta, nil); err != nil {
		t.Fatalf("CreateWorkflowRun error = %v", err)
	}
	if err := eng.Execute(ctx, "d2-synth-run"); err != nil {
		t.Fatalf("Engine.Execute error = %v", err)
	}

	_, state, _ := store.GetWorkflowRun(ctx, "d2-synth-run")
	if state.Status != flow.StatusSucceeded || state.Nodes["notify"].Status != flow.StatusSucceeded {
		t.Fatalf("unexpected run state: status=%q notify=%+v", state.Status, state.Nodes["notify"])
	}
}
