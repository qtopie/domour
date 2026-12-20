package flow

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/qtopie/domour/ark/schema"
)

type scriptedChatModel struct {
	mu       sync.Mutex
	calls    []*schema.Message
	optsSeen []schema.CallOptions
	fn       func(attempt int, input []*schema.Message, cfg schema.CallOptions) (*schema.Message, error)
}

func (m *scriptedChatModel) Generate(_ context.Context, input []*schema.Message, opts ...schema.Option) (*schema.Message, error) {
	cfg := schema.ApplyOptions(opts...)
	m.mu.Lock()
	m.calls = append(m.calls, input...)
	m.optsSeen = append(m.optsSeen, cfg)
	attempt := len(m.optsSeen)
	m.mu.Unlock()
	return m.fn(attempt, input, cfg)
}

func (m *scriptedChatModel) Stream(_ context.Context, _ []*schema.Message, _ ...schema.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, errors.New("stream not used in synthesizer tests")
}

func TestValidateConditionExpr(t *testing.T) {
	t.Parallel()

	valid := []string{
		"",
		"default",
		"else",
		"always",
		"true",
		"false",
		"approved",
		"rejected",
		`outputs.score >= 80 && vars.env == 'prod'`,
		`outputs.env in ["staging", "prod"]`,
		`!outputs.failed`,
	}
	for _, expr := range valid {
		if err := ValidateConditionExpr(expr); err != nil {
			t.Fatalf("ValidateConditionExpr(%q) unexpected error = %v", expr, err)
		}
	}

	invalid := []string{
		`outputs.score >=`,
		`(outputs.approved`,
		`outputs.decision == "unterminated`,
		`outputs.score === 10`,
		`outputs.a outputs.b`,
	}
	for _, expr := range invalid {
		if err := ValidateConditionExpr(expr); err == nil {
			t.Fatalf("ValidateConditionExpr(%q) expected syntax error, got nil", expr)
		}
	}
}

func TestValidateAndEnforcePolicy_SecurityAndAutoGuardrail(t *testing.T) {
	t.Parallel()

	catalog := []ActionDescriptor{
		{Name: "fetch_data", NodeType: NodeTypeDefault, RiskLevel: RiskLow, AllowDynamic: true},
		{Name: "deploy_prod", NodeType: NodeTypeDefault, RiskLevel: RiskHigh, AllowDynamic: true},
		{Name: "secret_admin", NodeType: NodeTypeDefault, RiskLevel: RiskHigh, AllowDynamic: false},
	}

	t.Run("reject unauthorized and non-dynamic actions", func(t *testing.T) {
		g := NewGraph().
			AddNode(&Node{ID: "start", Type: NodeTypeTrigger}).
			AddNode(&Node{ID: "bad", Type: NodeTypeDefault, Attributes: map[string]string{"action": "secret_admin"}}).
			AddEdge(&Edge{From: "start", To: "bad"})

		if _, _, err := ValidateAndEnforcePolicy(g, catalog, DefaultPlanPolicy()); err == nil {
			t.Fatal("expected unauthorized AllowDynamic=false action to fail")
		}
	})

	t.Run("reject node/edge limits, invalid id, and unreachable node", func(t *testing.T) {
		smallPolicy := DefaultPlanPolicy()
		smallPolicy.MaxNodes = 2
		gLimit := NewGraph().
			AddNode(&Node{ID: "start", Type: NodeTypeTrigger}).
			AddNode(&Node{ID: "a", Attributes: map[string]string{"action": "fetch_data"}}).
			AddNode(&Node{ID: "b", Attributes: map[string]string{"action": "fetch_data"}}).
			AddEdge(&Edge{From: "start", To: "a"}).
			AddEdge(&Edge{From: "a", To: "b"})
		if _, _, err := ValidateAndEnforcePolicy(gLimit, catalog, smallPolicy); err == nil {
			t.Fatal("expected MaxNodes error")
		}

		gBadID := NewGraph().AddNode(&Node{ID: "bad.id", Type: NodeTypeTrigger})
		if _, _, err := ValidateAndEnforcePolicy(gBadID, catalog, DefaultPlanPolicy()); err == nil {
			t.Fatal("expected invalid node id error")
		}

		gOrphan := NewGraph().
			AddNode(&Node{ID: "start", Type: NodeTypeTrigger}).
			AddNode(&Node{ID: "a", Attributes: map[string]string{"action": "fetch_data"}}).
			AddNode(&Node{ID: "orphan", Attributes: map[string]string{"action": "fetch_data"}}).
			AddEdge(&Edge{From: "start", To: "a"})
		if _, _, err := ValidateAndEnforcePolicy(gOrphan, catalog, DefaultPlanPolicy()); err == nil || !strings.Contains(err.Error(), "unreachable") {
			t.Fatalf("expected unreachable node error, got %v", err)
		}
	})

	t.Run("auto-guardrail injection and idempotency", func(t *testing.T) {
		g := NewGraph().
			AddNode(&Node{ID: "start", Type: NodeTypeTrigger}).
			AddNode(&Node{ID: "fetch", Attributes: map[string]string{"action": "fetch_data"}}).
			AddNode(&Node{ID: "deploy", Label: "Deploy Prod", Attributes: map[string]string{"action": "deploy_prod"}}).
			AddEdge(&Edge{From: "start", To: "fetch"}).
			AddEdge(&Edge{From: "fetch", To: "deploy", Condition: `outputs.ok == true`})

		enforced, report, err := ValidateAndEnforcePolicy(g, catalog, DefaultPlanPolicy())
		if err != nil {
			t.Fatalf("ValidateAndEnforcePolicy error = %v", err)
		}
		if len(report.InjectedGuardrails) != 1 || report.InjectedGuardrails[0] != "guardrail_deploy" {
			t.Fatalf("InjectedGuardrails = %v, want [guardrail_deploy]", report.InjectedGuardrails)
		}
		// Original graph must not be mutated.
		if g.Nodes["guardrail_deploy"] != nil {
			t.Fatal("input graph was mutated by ValidateAndEnforcePolicy")
		}

		guard := enforced.Nodes["guardrail_deploy"]
		if guard == nil || guard.Type != NodeTypeGuardrail {
			t.Fatalf("expected NodeTypeGuardrail node, got %+v", guard)
		}

		// Idempotency: running policy again must NOT inject another guardrail.
		second, report2, err := ValidateAndEnforcePolicy(enforced, catalog, DefaultPlanPolicy())
		if err != nil {
			t.Fatalf("second ValidateAndEnforcePolicy error = %v", err)
		}
		if len(report2.InjectedGuardrails) != 0 || len(second.Nodes) != len(enforced.Nodes) {
			t.Fatalf("expected idempotent re-check, got injected=%v nodes=%d", report2.InjectedGuardrails, len(second.Nodes))
		}
	})

	t.Run("auto-guardrail on entry node without incoming edge", func(t *testing.T) {
		g := NewGraph().
			AddNode(&Node{ID: "deploy", Label: "Deploy", Attributes: map[string]string{"action": "deploy_prod"}})
		enforced, report, err := ValidateAndEnforcePolicy(g, catalog, DefaultPlanPolicy())
		if err != nil {
			t.Fatalf("ValidateAndEnforcePolicy error = %v", err)
		}
		if len(report.InjectedGuardrails) != 1 {
			t.Fatalf("InjectedGuardrails = %v, want 1", report.InjectedGuardrails)
		}
		if enforced.NodeOrder[0] != "guardrail_deploy" {
			t.Fatalf("expected guardrail_deploy first in NodeOrder, got %v", enforced.NodeOrder)
		}
	})
}

func TestSynthesizer_ToolCall_EndToEnd_WithAutoGuardrailAndEngine(t *testing.T) {
	t.Parallel()

	store := NewMemoryStore()
	eng := NewEngine(store)

	var mu sync.Mutex
	var executed []string
	eng.RegisterDynamicAction(ActionDescriptor{
		Name:        "fetch_repo",
		Description: "Fetch repository metadata",
		NodeType:    NodeTypeDefault,
		RiskLevel:   RiskLow,
		OutputKeys:  []string{"ready"},
	}, ActionFunc(func(_ *ActionContext) (map[string]any, error) {
		mu.Lock()
		executed = append(executed, "fetch_repo")
		mu.Unlock()
		return map[string]any{"ready": true}, nil
	}))
	eng.RegisterDynamicAction(ActionDescriptor{
		Name:        "deploy_release",
		Description: "Deploy release to production",
		NodeType:    NodeTypeDefault,
		RiskLevel:   RiskHigh,
		OutputKeys:  []string{"deployed"},
	}, ActionFunc(func(_ *ActionContext) (map[string]any, error) {
		mu.Lock()
		executed = append(executed, "deploy_release")
		mu.Unlock()
		return map[string]any{"deployed": true}, nil
	}))

	model := &scriptedChatModel{
		fn: func(_ int, _ []*schema.Message, cfg schema.CallOptions) (*schema.Message, error) {
			if !cfg.ToolsSet || len(cfg.Tools) != 1 || cfg.Tools[0].Name != submitGraphToolName {
				return nil, errors.New("expected submit_workflow_graph tool to be passed")
			}
			args, _ := json.Marshal(map[string]any{
				"vars": map[string]any{"env": "prod"},
				"nodes": []map[string]any{
					{"id": "start", "label": "Start", "type": "trigger"},
					{"id": "fetch", "label": "Fetch", "action": "fetch_repo"},
					{"id": "deploy", "label": "Deploy", "action": "deploy_release"},
				},
				"edges": []map[string]any{
					{"from": "start", "to": "fetch"},
					{"from": "fetch", "to": "deploy", "condition": "outputs.ready == true"},
				},
			})
			return schema.AssistantMessage("", []schema.ToolCall{
				{
					ID:   "call-1",
					Type: "function",
					Function: schema.FunctionCall{
						Name:      submitGraphToolName,
						Arguments: string(args),
					},
				},
			}), nil
		},
	}

	synth := NewSynthesizerFromRegistry(model, eng.ActionRegistry(),
		WithPlanRenderer(func(g *Graph) (string, error) {
			return "synthesized-d2", nil
		}),
		WithPlanFingerprint(func(s string) string {
			return "sha256:test"
		}),
		WithPlanSVGCompiler(func(_ context.Context, _ string) (string, error) {
			return "<svg>ok</svg>", nil
		}),
	)

	ctx := context.Background()
	res, err := synth.Plan(ctx, "Fetch code and deploy to prod", WithPlanVars(map[string]string{"owner": "alice"}))
	if err != nil {
		t.Fatalf("Plan error = %v", err)
	}
	if res.Attempts != 1 || res.D2Source != "synthesized-d2" || res.Fingerprint != "sha256:test" || res.SVGContent != "<svg>ok</svg>" {
		t.Fatalf("unexpected PlanResult metadata: %+v", res)
	}
	if len(res.InjectedGuardrails) != 1 || res.InjectedGuardrails[0] != "guardrail_deploy" {
		t.Fatalf("InjectedGuardrails = %v, want [guardrail_deploy]", res.InjectedGuardrails)
	}
	if res.Graph.Vars["owner"] != "alice" || res.Graph.Vars["env"] != "prod" {
		t.Fatalf("expected merged vars, got %#v", res.Graph.Vars)
	}

	meta := res.ToRunMeta("ai-run-1", "wf-ai", "AI Deploy Flow")
	if err := store.CreateWorkflowRun(ctx, meta, nil); err != nil {
		t.Fatalf("CreateWorkflowRun error = %v", err)
	}
	if err := eng.Execute(ctx, "ai-run-1"); err != nil {
		t.Fatalf("Execute error = %v", err)
	}

	_, state, _ := store.GetWorkflowRun(ctx, "ai-run-1")
	if state.Status != StatusWaitingApproval || state.Nodes["guardrail_deploy"].Status != StatusWaitingApproval {
		t.Fatalf("expected suspension at auto-injected guardrail_deploy, got status=%q node=%+v", state.Status, state.Nodes["guardrail_deploy"])
	}

	if err := eng.Resume(ctx, "ai-run-1", ResumeRequest{NodeID: "guardrail_deploy", Approved: true}); err != nil {
		t.Fatalf("Resume error = %v", err)
	}

	_, state, _ = store.GetWorkflowRun(ctx, "ai-run-1")
	if state.Status != StatusSucceeded || state.Nodes["deploy"].Status != StatusSucceeded {
		t.Fatalf("expected succeeded after approval, got status=%q deploy=%+v", state.Status, state.Nodes["deploy"])
	}
	if strings.Join(executed, ",") != "fetch_repo,deploy_release" {
		t.Fatalf("executed actions = %v, want [fetch_repo deploy_release]", executed)
	}
}

func TestSynthesizer_JSONFallback_And_SelfRepairLoop(t *testing.T) {
	t.Parallel()

	catalog := []ActionDescriptor{
		{Name: "search_docs", NodeType: NodeTypeDefault, RiskLevel: RiskLow, AllowDynamic: true},
		{Name: "write_report", NodeType: NodeTypeDefault, RiskLevel: RiskLow, AllowDynamic: true},
	}

	var sawRepairPrompt bool
	model := &scriptedChatModel{
		fn: func(attempt int, input []*schema.Message, _ schema.CallOptions) (*schema.Message, error) {
			if attempt == 1 {
				// Invalid attempt via fenced JSON: unauthorized action + bad condition syntax
				return schema.AssistantMessage("```json\n{\"nodes\":[{\"id\":\"start\",\"type\":\"trigger\"},{\"id\":\"s1\",\"action\":\"forbidden_action\"}],\"edges\":[{\"from\":\"start\",\"to\":\"s1\",\"condition\":\"outputs.x >=\"}]}\n```", nil), nil
			}
			for _, m := range input {
				if strings.Contains(m.Content, "Validation failed:") && strings.Contains(m.Content, "forbidden_action") {
					sawRepairPrompt = true
				}
			}
			return schema.AssistantMessage("```json\n{\"nodes\":[{\"id\":\"start\",\"type\":\"trigger\"},{\"id\":\"search\",\"action\":\"search_docs\"},{\"id\":\"write\",\"action\":\"write_report\"}],\"edges\":[{\"from\":\"start\",\"to\":\"search\"},{\"from\":\"search\",\"to\":\"write\",\"condition\":\"outputs.found == true\"}]}\n```", nil), nil
		},
	}

	synth := NewSynthesizer(model, catalog, WithPlanMaxRetries(2))
	res, err := synth.Plan(context.Background(), "Search docs and write report")
	if err != nil {
		t.Fatalf("Plan after self-repair error = %v", err)
	}
	if !sawRepairPrompt {
		t.Fatal("expected structured repair feedback to be sent on retry")
	}
	if res.Attempts != 2 || len(res.RepairErrors) != 1 {
		t.Fatalf("expected Attempts=2 and 1 RepairError, got Attempts=%d RepairErrors=%v", res.Attempts, res.RepairErrors)
	}
	if len(res.Graph.Nodes) != 3 || len(res.Graph.Edges) != 2 {
		t.Fatalf("unexpected repaired graph: nodes=%d edges=%d", len(res.Graph.Nodes), len(res.Graph.Edges))
	}
}

func TestSynthesizer_ExhaustsRetriesFailClosed(t *testing.T) {
	t.Parallel()

	catalog := []ActionDescriptor{
		{Name: "search_docs", RiskLevel: RiskLow, AllowDynamic: true},
	}
	model := &scriptedChatModel{
		fn: func(_ int, _ []*schema.Message, _ schema.CallOptions) (*schema.Message, error) {
			return schema.AssistantMessage(`{"nodes":[{"id":"start","type":"trigger"},{"id":"x","action":"unknown_tool"}],"edges":[{"from":"start","to":"x"}]}`, nil), nil
		},
	}

	synth := NewSynthesizer(model, catalog, WithPlanMaxRetries(1))
	res, err := synth.Plan(context.Background(), "Impossible goal")
	if err == nil {
		t.Fatalf("expected synthesis to fail after exhausting retries, got %+v", res)
	}
	if !strings.Contains(err.Error(), "2 attempt(s)") {
		t.Fatalf("expected attempt count in error, got %v", err)
	}
}
