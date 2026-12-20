package tests_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/qtopie/domour/ark/flow"
	"github.com/qtopie/domour/ark/flow/d2"
	"github.com/qtopie/domour/ark/flow/d2svg"
	"github.com/qtopie/domour/ark/schema"
	"github.com/qtopie/domour/internal/config"
	"github.com/qtopie/domour/internal/infra/llm"
)

func loadGoldenFlowFixture(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join("..", "harness", "fixtures", "flows", name)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden fixture %s: %v", path, err)
	}
	return string(data)
}

func hasD2CLI() bool {
	if _, err := exec.LookPath("d2"); err == nil {
		return true
	}
	_, err := exec.LookPath("/usr/local/bin/d2")
	return err == nil
}

type goldenMockChatModel struct {
	mu      sync.Mutex
	prompts []string
	fn      func(input []*schema.Message, cfg schema.CallOptions) (*schema.Message, error)
}

func (m *goldenMockChatModel) Generate(_ context.Context, input []*schema.Message, opts ...schema.Option) (*schema.Message, error) {
	cfg := schema.ApplyOptions(opts...)
	m.mu.Lock()
	for _, msg := range input {
		if msg != nil && msg.Role == schema.User {
			m.prompts = append(m.prompts, msg.Content)
		}
	}
	m.mu.Unlock()
	if m.fn != nil {
		return m.fn(input, cfg)
	}
	return schema.AssistantMessage("mock-ok", nil), nil
}

func (m *goldenMockChatModel) Stream(_ context.Context, _ []*schema.Message, _ ...schema.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, errors.New("stream unused")
}

type goldenPipelineTrigger struct {
	mu      sync.Mutex
	calls   []string
	failErr error
}

func (p *goldenPipelineTrigger) TriggerPipelineTask(_ context.Context, pipelineID, task string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, pipelineID+":"+task)
	return p.failErr
}

func (p *goldenPipelineTrigger) setErr(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failErr = err
}

func (p *goldenPipelineTrigger) snapshot() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.calls...)
}

func TestFlowGolden_AllFixtures_ParseRenderRoundTripAndSVG(t *testing.T) {
	t.Parallel()

	fixtures := []string{
		"adb_install.d2",
		"duos_flash.d2",
		"duos_real_flash.d2",
		"cosmos_assistant_release.d2",
		"duos_emmc_flash.d2",
	}
	d2Available := hasD2CLI()

	for _, name := range fixtures {
		name := name
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			src := loadGoldenFlowFixture(t, name)
			g, err := d2.Parse(src)
			if err != nil {
				t.Fatalf("d2.Parse(%s) error = %v", name, err)
			}

			rendered, err := d2.Render(g)
			if err != nil {
				t.Fatalf("d2.Render(%s) error = %v", name, err)
			}
			g2, err := d2.Parse(rendered)
			if err != nil {
				t.Fatalf("d2.Parse(rendered %s) error = %v\nD2:\n%s", name, err, rendered)
			}

			if len(g2.Nodes) != len(g.Nodes) {
				t.Fatalf("%s node count mismatch: got %d, want %d", name, len(g2.Nodes), len(g.Nodes))
			}
			if !reflect.DeepEqual(g2.Vars, g.Vars) {
				t.Fatalf("%s vars mismatch: got %#v, want %#v", name, g2.Vars, g.Vars)
			}
			for id, wantNode := range g.Nodes {
				gotNode := g2.Nodes[id]
				if gotNode == nil {
					t.Fatalf("%s missing node %q after render round-trip", name, id)
				}
				if gotNode.Type != wantNode.Type || gotNode.Label != wantNode.Label {
					t.Fatalf("%s node %q mismatch: got (%q, %q), want (%q, %q)", name, id, gotNode.Type, gotNode.Label, wantNode.Type, wantNode.Label)
				}
				if !reflect.DeepEqual(gotNode.Attributes, wantNode.Attributes) {
					t.Fatalf("%s node %q attrs mismatch: got %#v, want %#v", name, id, gotNode.Attributes, wantNode.Attributes)
				}
			}
			if len(g2.Edges) != len(g.Edges) {
				t.Fatalf("%s edge count mismatch: got %d, want %d", name, len(g2.Edges), len(g.Edges))
			}
			for i, wantEdge := range g.Edges {
				gotEdge := g2.Edges[i]
				if gotEdge.From != wantEdge.From || gotEdge.To != wantEdge.To || gotEdge.Condition != wantEdge.Condition {
					t.Fatalf("%s edge[%d] mismatch: got %+v, want %+v", name, i, gotEdge, wantEdge)
				}
			}

			if d2Available {
				ctx := context.Background()
				for label, candidate := range map[string]string{"original": src, "rendered": rendered} {
					pkg, err := d2svg.CompileSelfDescribingSVG(ctx, candidate)
					if err != nil {
						t.Fatalf("%s (%s) CompileSelfDescribingSVG error = %v", name, label, err)
					}
					gotD2, gotFP, err := d2svg.ExtractD2FromSVG(pkg.SVGContent)
					if err != nil {
						t.Fatalf("%s (%s) ExtractD2FromSVG error = %v", name, label, err)
					}
					if gotD2 != candidate || gotFP != d2.ComputeFingerprint(candidate) {
						t.Fatalf("%s (%s) SVG round-trip mismatch", name, label)
					}
				}
			}
		})
	}
}

func TestFlowGolden_ADBInstall_DualGuardrailClosedLoop(t *testing.T) {
	t.Parallel()

	src := loadGoldenFlowFixture(t, "adb_install.d2")
	store := flow.NewMemoryStore()
	trigger := &goldenPipelineTrigger{}
	model := &goldenMockChatModel{
		fn: func(input []*schema.Message, _ schema.CallOptions) (*schema.Message, error) {
			return schema.AssistantMessage("ok: "+input[len(input)-1].Content, nil), nil
		},
	}

	eng := flow.NewEngine(store,
		flow.WithGraphParser(d2.Parse),
		flow.WithChatModel(model),
		flow.WithPipelineTrigger(trigger),
	)

	ctx := context.Background()
	runID := "golden-adb-install"
	if err := store.CreateWorkflowRun(ctx, &flow.WorkflowRunMeta{
		ID:          runID,
		WorkflowID:  "adb-install",
		Name:        "ADB Install Golden",
		D2Source:    src,
		Fingerprint: d2.ComputeFingerprint(src),
	}, nil); err != nil {
		t.Fatalf("CreateWorkflowRun error = %v", err)
	}

	if err := eng.Execute(ctx, runID); err != nil {
		t.Fatalf("first Execute error = %v", err)
	}
	_, state, _ := store.GetWorkflowRun(ctx, runID)
	if state.Status != flow.StatusWaitingApproval {
		t.Fatalf("expected waiting_approval, got %q", state.Status)
	}
	assertNodeStatus(t, state, "preflight", flow.StatusSucceeded)
	assertNodeStatus(t, state, "dev_guide", flow.StatusSucceeded)
	assertNodeStatus(t, state, "wait_device_ready", flow.StatusWaitingApproval)
	assertNodePendingOrAbsent(t, state, "build_and_install")

	if err := eng.Resume(ctx, runID, flow.ResumeRequest{NodeID: "wait_device_ready", Approved: true}); err != nil {
		t.Fatalf("first Resume error = %v", err)
	}
	_, state, _ = store.GetWorkflowRun(ctx, runID)
	if state.Status != flow.StatusWaitingApproval {
		t.Fatalf("expected waiting_approval after first Resume, got %q", state.Status)
	}
	assertNodeStatus(t, state, "build_and_install", flow.StatusSucceeded)
	assertNodeStatus(t, state, "confirm_app_launch", flow.StatusWaitingApproval)

	if calls := trigger.snapshot(); len(calls) != 1 || calls[0] != "mobile-app-ci:build_and_adb_install" {
		t.Fatalf("unexpected pipeline trigger calls = %v", calls)
	}

	if err := eng.Resume(ctx, runID, flow.ResumeRequest{NodeID: "confirm_app_launch", Approved: true}); err != nil {
		t.Fatalf("second Resume error = %v", err)
	}
	_, state, _ = store.GetWorkflowRun(ctx, runID)
	if state.Status != flow.StatusSucceeded {
		t.Fatalf("expected succeeded after second Resume, got %q", state.Status)
	}
	assertNodeStatus(t, state, "security_cleanup", flow.StatusSucceeded)
}

func TestFlowGolden_DuoSFlash_SuspendFailureAndRewind(t *testing.T) {
	t.Parallel()

	src := loadGoldenFlowFixture(t, "duos_flash.d2")
	store := flow.NewMemoryStore()
	trigger := &goldenPipelineTrigger{}
	model := &goldenMockChatModel{
		fn: func(input []*schema.Message, _ schema.CallOptions) (*schema.Message, error) {
			return schema.AssistantMessage("guided: "+input[len(input)-1].Content, nil), nil
		},
	}

	eng := flow.NewEngine(store,
		flow.WithGraphParser(d2.Parse),
		flow.WithChatModel(model),
		flow.WithPipelineTrigger(trigger),
	)

	ctx := context.Background()
	runID := "golden-duos-flash"
	if err := store.CreateWorkflowRun(ctx, &flow.WorkflowRunMeta{
		ID:         runID,
		WorkflowID: "duos-flash",
		Name:       "DuoS Flash Golden",
		D2Source:   src,
	}, nil); err != nil {
		t.Fatalf("CreateWorkflowRun error = %v", err)
	}

	if err := eng.Execute(ctx, runID); err != nil {
		t.Fatalf("Execute error = %v", err)
	}
	_, state, _ := store.GetWorkflowRun(ctx, runID)
	if state.Status != flow.StatusWaitingApproval || state.Nodes["wait_recovery_device"].Status != flow.StatusWaitingApproval {
		t.Fatalf("expected waiting_approval at wait_recovery_device, got status=%q", state.Status)
	}

	trigger.setErr(errors.New("usb_dl timeout"))
	if err := eng.Resume(ctx, runID, flow.ResumeRequest{NodeID: "wait_recovery_device", Approved: true}); err == nil {
		t.Fatal("expected flash_firmware failure on Resume")
	}
	_, state, _ = store.GetWorkflowRun(ctx, runID)
	if state.Status != flow.StatusFailed || state.Nodes["flash_firmware"].Status != flow.StatusFailed {
		t.Fatalf("expected failed flash_firmware, got run=%q node=%+v", state.Status, state.Nodes["flash_firmware"])
	}

	trigger.setErr(nil)
	if err := eng.Resume(ctx, runID, flow.ResumeRequest{
		RewindTo: "recovery_guide",
		Comment:  "Reseated USB-C cable",
	}); err != nil {
		t.Fatalf("Resume RewindTo error = %v", err)
	}
	_, state, _ = store.GetWorkflowRun(ctx, runID)
	if state.Status != flow.StatusWaitingApproval {
		t.Fatalf("expected suspension again at wait_recovery_device after rewind, got %q", state.Status)
	}
	rg := state.Nodes["recovery_guide"]
	if rg.Outputs["loop_count"] != float64(1) && rg.Outputs["loop_count"] != 1 {
		t.Fatalf("expected loop_count=1 after rewind, got %#v", rg.Outputs["loop_count"])
	}
	if rg.Outputs["applied_feedback"] != "Reseated USB-C cable" {
		t.Fatalf("expected applied_feedback to propagate, got %#v", rg.Outputs["applied_feedback"])
	}

	if err := eng.Resume(ctx, runID, flow.ResumeRequest{NodeID: "wait_recovery_device", Approved: true}); err != nil {
		t.Fatalf("final Resume error = %v", err)
	}
	_, state, _ = store.GetWorkflowRun(ctx, runID)
	if state.Status != flow.StatusSucceeded ||
		state.Nodes["flash_firmware"].Status != flow.StatusSucceeded ||
		state.Nodes["boot_probe"].Status != flow.StatusSucceeded {
		t.Fatalf("expected full completion after recovery, got status=%q nodes=%+v", state.Status, state.Nodes)
	}
}

func TestFlowGolden_CosmosAssistantRelease_DiamondFanIn(t *testing.T) {
	t.Parallel()

	src := loadGoldenFlowFixture(t, "cosmos_assistant_release.d2")
	store := flow.NewMemoryStore()
	trigger := &goldenPipelineTrigger{}
	model := &goldenMockChatModel{
		fn: func(_ []*schema.Message, _ schema.CallOptions) (*schema.Message, error) {
			return schema.AssistantMessage("Release Notes v0.8.0", nil), nil
		},
	}

	var mu sync.Mutex
	var execRan []string
	eng := flow.NewEngine(store,
		flow.WithGraphParser(d2.Parse),
		flow.WithChatModel(model),
		flow.WithPipelineTrigger(trigger),
	)
	eng.RegisterAction("exec", flow.ActionFunc(func(actx *flow.ActionContext) (map[string]any, error) {
		mu.Lock()
		execRan = append(execRan, actx.Node.ID)
		mu.Unlock()
		return map[string]any{"script": actx.Node.Attributes["script"], "exit_code": 0}, nil
	}))

	ctx := context.Background()
	runID := "golden-cosmos-release"
	if err := store.CreateWorkflowRun(ctx, &flow.WorkflowRunMeta{
		ID:         runID,
		WorkflowID: "cosmos-assistant-release",
		Name:       "Cosmos Assistant Release Golden",
		D2Source:   src,
	}, nil); err != nil {
		t.Fatalf("CreateWorkflowRun error = %v", err)
	}

	if err := eng.Execute(ctx, runID); err != nil {
		t.Fatalf("Execute error = %v", err)
	}
	_, state, _ := store.GetWorkflowRun(ctx, runID)
	if state.Status != flow.StatusWaitingApproval {
		t.Fatalf("expected suspension at release_gate, got %q", state.Status)
	}
	assertNodeStatus(t, state, "release_gate", flow.StatusWaitingApproval)
	for _, id := range []string{"prepare_notes", "build_windows", "build_macos", "build_linux"} {
		assertNodeStatus(t, state, id, flow.StatusSucceeded)
	}
	assertNodePendingOrAbsent(t, state, "publish_release")

	if err := eng.Resume(ctx, runID, flow.ResumeRequest{NodeID: "release_gate", Approved: true}); err != nil {
		t.Fatalf("Resume error = %v", err)
	}
	_, state, _ = store.GetWorkflowRun(ctx, runID)
	if state.Status != flow.StatusSucceeded || state.Nodes["publish_release"].Status != flow.StatusSucceeded {
		t.Fatalf("expected publish_release completion, got status=%q publish=%+v", state.Status, state.Nodes["publish_release"])
	}
	if len(execRan) != 3 {
		t.Fatalf("expected 3 exec builds to run, got %v", execRan)
	}
	if calls := trigger.snapshot(); len(calls) != 1 || calls[0] != "cosmos-assistant-release:publish" {
		t.Fatalf("unexpected pipeline trigger calls = %v", calls)
	}
}

func TestFlowGolden_DuoSEmmcFlash_ConditionalDualGuardrail(t *testing.T) {
	t.Parallel()

	src := loadGoldenFlowFixture(t, "duos_emmc_flash.d2")
	store := flow.NewMemoryStore()
	trigger := &goldenPipelineTrigger{}

	eng := flow.NewEngine(store,
		flow.WithGraphParser(d2.Parse),
		flow.WithPipelineTrigger(trigger),
	)
	eng.RegisterAction("check_firmware", flow.ActionFunc(func(actx *flow.ActionContext) (map[string]any, error) {
		return map[string]any{"ok": true, "task": actx.Node.Attributes["task"]}, nil
	}))
	eng.RegisterAction("verify_system_online", flow.ActionFunc(func(actx *flow.ActionContext) (map[string]any, error) {
		return map[string]any{"online": true, "kernel": actx.GraphVars["kernel"]}, nil
	}))

	ctx := context.Background()
	runID := "golden-duos-emmc"
	if err := store.CreateWorkflowRun(ctx, &flow.WorkflowRunMeta{
		ID:         runID,
		WorkflowID: "duos-emmc-flash",
		Name:       "DuoS eMMC Flash Golden",
		D2Source:   src,
	}, nil); err != nil {
		t.Fatalf("CreateWorkflowRun error = %v", err)
	}

	if err := eng.Execute(ctx, runID); err != nil {
		t.Fatalf("Execute error = %v", err)
	}
	_, state, _ := store.GetWorkflowRun(ctx, runID)
	if state.Status != flow.StatusWaitingApproval || state.Nodes["wait_recovery"].Status != flow.StatusWaitingApproval {
		t.Fatalf("expected waiting at wait_recovery, got status=%q node=%+v", state.Status, state.Nodes["wait_recovery"])
	}

	if err := eng.Resume(ctx, runID, flow.ResumeRequest{NodeID: "wait_recovery", Approved: true}); err != nil {
		t.Fatalf("first Resume error = %v", err)
	}
	_, state, _ = store.GetWorkflowRun(ctx, runID)
	if state.Status != flow.StatusWaitingApproval ||
		state.Nodes["flash_emmc"].Status != flow.StatusSucceeded ||
		state.Nodes["wait_reboot"].Status != flow.StatusWaitingApproval {
		t.Fatalf("expected waiting at wait_reboot, got status=%q nodes=%+v", state.Status, state.Nodes)
	}

	if err := eng.Resume(ctx, runID, flow.ResumeRequest{NodeID: "wait_reboot", Approved: true}); err != nil {
		t.Fatalf("second Resume error = %v", err)
	}
	_, state, _ = store.GetWorkflowRun(ctx, runID)
	if state.Status != flow.StatusSucceeded || state.Nodes["verify_system"].Status != flow.StatusSucceeded {
		t.Fatalf("expected succeeded at verify_system, got status=%q verify=%+v", state.Status, state.Nodes["verify_system"])
	}
	if state.Nodes["verify_system"].Outputs["kernel"] != "7.0.6-qkj1-duos" {
		t.Fatalf("expected graph var kernel propagated, got %#v", state.Nodes["verify_system"].Outputs["kernel"])
	}
}

func TestFlowGolden_AISynthesizer_EndToEnd_WithAutoGuardrailAndSVG(t *testing.T) {
	t.Parallel()

	store := flow.NewMemoryStore()
	eng := NewGoldenSynthEngine(t, store)

	plannerModel := &goldenMockChatModel{
		fn: func(_ []*schema.Message, cfg schema.CallOptions) (*schema.Message, error) {
			if !cfg.ToolsSet || len(cfg.Tools) == 0 {
				return nil, errors.New("expected submit_workflow_graph tool definition")
			}
			payload, _ := json.Marshal(map[string]any{
				"vars": map[string]any{"version": "0.9.0"},
				"nodes": []map[string]any{
					{"id": "start", "label": "Trigger", "type": "trigger"},
					{"id": "prepare", "label": "Prepare Notes", "action": "prepare_notes"},
					{"id": "build_win", "label": "Build Windows", "action": "build_platform", "attributes": map[string]string{"os": "windows"}},
					{"id": "build_linux", "label": "Build Linux", "action": "build_platform", "attributes": map[string]string{"os": "linux"}},
					{"id": "publish", "label": "Publish Release", "action": "publish_release"},
				},
				"edges": []map[string]any{
					{"from": "start", "to": "prepare"},
					{"from": "prepare", "to": "build_win", "condition": "outputs.ready == true"},
					{"from": "prepare", "to": "build_linux", "condition": "outputs.ready == true"},
					{"from": "build_win", "to": "publish", "condition": "outputs.exit_code == 0"},
					{"from": "build_linux", "to": "publish", "condition": "outputs.exit_code == 0"},
				},
			})
			return schema.AssistantMessage("", []schema.ToolCall{
				{
					ID:       "call-golden-synth",
					Type:     "function",
					Function: schema.FunctionCall{Name: "submit_workflow_graph", Arguments: string(payload)},
				},
			}), nil
		},
	}

	opts := []flow.SynthesizerOption{
		flow.WithPlanRenderer(d2.Render),
		flow.WithPlanFingerprint(d2.ComputeFingerprint),
	}
	if hasD2CLI() {
		opts = append(opts, flow.WithPlanSVGCompiler(func(ctx context.Context, d2Source string) (string, error) {
			pkg, err := d2svg.CompileSelfDescribingSVG(ctx, d2Source)
			if err != nil {
				return "", err
			}
			return pkg.SVGContent, nil
		}))
	}

	synth := flow.NewSynthesizerFromRegistry(plannerModel, eng.ActionRegistry(), opts...)
	ctx := context.Background()
	res, err := synth.Plan(ctx, "Prepare release notes, build Windows and Linux binaries, and publish release")
	if err != nil {
		t.Fatalf("Synthesizer.Plan error = %v", err)
	}
	if len(res.InjectedGuardrails) != 1 || res.InjectedGuardrails[0] != "guardrail_publish" {
		t.Fatalf("InjectedGuardrails = %v, want [guardrail_publish]", res.InjectedGuardrails)
	}
	if _, err := d2.Parse(res.D2Source); err != nil {
		t.Fatalf("Parse(res.D2Source) error = %v\nD2:\n%s", err, res.D2Source)
	}
	if hasD2CLI() {
		extractedD2, extractedFP, err := d2svg.ExtractD2FromSVG(res.SVGContent)
		if err != nil || extractedD2 != res.D2Source || extractedFP != res.Fingerprint {
			t.Fatalf("SVG round-trip verification failed: err=%v fpMatch=%v", err, extractedFP == res.Fingerprint)
		}
	}

	meta := res.ToRunMeta("golden-ai-synth", "wf-ai-synth", "AI Golden Release")
	if err := store.CreateWorkflowRun(ctx, meta, nil); err != nil {
		t.Fatalf("CreateWorkflowRun error = %v", err)
	}
	if err := eng.Execute(ctx, "golden-ai-synth"); err != nil {
		t.Fatalf("Execute error = %v", err)
	}

	_, state, _ := store.GetWorkflowRun(ctx, "golden-ai-synth")
	if state.Status != flow.StatusWaitingApproval ||
		state.Nodes["build_win"].Status != flow.StatusSucceeded ||
		state.Nodes["build_linux"].Status != flow.StatusSucceeded ||
		state.Nodes["guardrail_publish"].Status != flow.StatusWaitingApproval {
		t.Fatalf("unexpected pre-approval state: status=%q nodes=%+v", state.Status, state.Nodes)
	}

	if err := eng.Resume(ctx, "golden-ai-synth", flow.ResumeRequest{NodeID: "guardrail_publish", Approved: true}); err != nil {
		t.Fatalf("Resume error = %v", err)
	}
	_, state, _ = store.GetWorkflowRun(ctx, "golden-ai-synth")
	if state.Status != flow.StatusSucceeded || state.Nodes["publish"].Status != flow.StatusSucceeded {
		t.Fatalf("expected succeeded after approval, got status=%q publish=%+v", state.Status, state.Nodes["publish"])
	}
}

func NewGoldenSynthEngine(t *testing.T, store flow.WorkflowStore) *flow.Engine {
	t.Helper()
	eng := flow.NewEngine(store, flow.WithGraphParser(d2.Parse))
	eng.RegisterDynamicAction(flow.ActionDescriptor{
		Name:        "prepare_notes",
		Description: "Generate bilingual release notes summary",
		NodeType:    flow.NodeTypeDefault,
		RiskLevel:   flow.RiskLow,
		OutputKeys:  []string{"ready", "notes"},
	}, flow.ActionFunc(func(_ *flow.ActionContext) (map[string]any, error) {
		return map[string]any{"ready": true, "notes": "Release notes prepared"}, nil
	}))
	eng.RegisterDynamicAction(flow.ActionDescriptor{
		Name:        "build_platform",
		Description: "Compile binary artifact for a target OS",
		NodeType:    flow.NodeTypeDefault,
		RiskLevel:   flow.RiskMedium,
		OutputKeys:  []string{"exit_code", "artifact"},
	}, flow.ActionFunc(func(actx *flow.ActionContext) (map[string]any, error) {
		osName := actx.Node.Attributes["os"]
		if osName == "" {
			osName = "generic"
		}
		return map[string]any{"exit_code": 0, "artifact": "domour-" + osName}, nil
	}))
	eng.RegisterDynamicAction(flow.ActionDescriptor{
		Name:            "publish_release",
		Description:     "Publish compiled release artifacts to production distribution",
		NodeType:        flow.NodeTypeDefault,
		RiskLevel:       flow.RiskHigh,
		RequireApproval: true,
		OutputKeys:      []string{"published"},
	}, flow.ActionFunc(func(_ *flow.ActionContext) (map[string]any, error) {
		return map[string]any{"published": true}, nil
	}))
	return eng
}

func TestFlowGolden_LiveLLM_SynthesizerEval(t *testing.T) {
	if os.Getenv("DOMOUR_LIVE_FLOW_EVAL") != "1" {
		t.Skip("set DOMOUR_LIVE_FLOW_EVAL=1 to run live LLM golden workflow synthesis eval")
	}

	llmCfg := resolveLiveEvalLLMConfig(t)
	ctx := context.Background()
	chatModel, err := llm.NewChatModel(ctx, &llmCfg)
	if err != nil {
		t.Skipf("unable to build live ChatModel (%s): %v", llmCfg.Provider, err)
	}

	store := flow.NewMemoryStore()
	eng := NewGoldenSynthEngine(t, store)

	opts := []flow.SynthesizerOption{
		flow.WithPlanRenderer(d2.Render),
		flow.WithPlanFingerprint(d2.ComputeFingerprint),
		flow.WithPlanMaxRetries(3),
	}
	if hasD2CLI() {
		opts = append(opts, flow.WithPlanSVGCompiler(func(ctx context.Context, d2Source string) (string, error) {
			pkg, err := d2svg.CompileSelfDescribingSVG(ctx, d2Source)
			if err != nil {
				return "", err
			}
			return pkg.SVGContent, nil
		}))
	}

	synth := flow.NewSynthesizerFromRegistry(chatModel, eng.ActionRegistry(), opts...)

	goals := []struct {
		id   string
		goal string
	}{
		{
			id:   "linear-release",
			goal: "First prepare release notes, then build the linux platform binary, then publish the release.",
		},
		{
			id:   "diamond-release",
			goal: "Prepare release notes, then build both windows and linux platform binaries in parallel branches, then merge them to publish the release.",
		},
	}

	for _, gCase := range goals {
		res, err := synth.Plan(ctx, gCase.goal, flow.WithPlanModel(llmCfg.Model))
		if err != nil {
			t.Fatalf("live plan %s failed: %v", gCase.id, err)
		}
		t.Logf("live plan %s succeeded: attempts=%d repairs=%v guardrails=%v\nD2:\n%s",
			gCase.id, res.Attempts, res.RepairErrors, res.InjectedGuardrails, res.D2Source)

		runID := "live-" + gCase.id
		if err := store.CreateWorkflowRun(ctx, res.ToRunMeta(runID, "wf-live", gCase.id), nil); err != nil {
			t.Fatalf("CreateWorkflowRun(%s) error = %v", runID, err)
		}
		if err := eng.Execute(ctx, runID); err != nil {
			t.Fatalf("Execute(%s) error = %v", runID, err)
		}

		for round := 0; round < 5; round++ {
			_, state, err := store.GetWorkflowRun(ctx, runID)
			if err != nil {
				t.Fatalf("GetWorkflowRun(%s) error = %v", runID, err)
			}
			if state.Status == flow.StatusSucceeded {
				break
			}
			if state.Status != flow.StatusWaitingApproval {
				t.Fatalf("live run %s reached unexpected status %q", runID, state.Status)
			}
			var approved bool
			for nodeID, nd := range state.Nodes {
				if nd != nil && nd.Status == flow.StatusWaitingApproval {
					if err := eng.Resume(ctx, runID, flow.ResumeRequest{NodeID: nodeID, Approved: true}); err != nil {
						t.Fatalf("Resume(%s, %s) error = %v", runID, nodeID, err)
					}
					approved = true
					break
				}
			}
			if !approved {
				t.Fatalf("live run %s waiting_approval without waiting node", runID)
			}
		}

		_, finalState, _ := store.GetWorkflowRun(ctx, runID)
		if finalState.Status != flow.StatusSucceeded {
			t.Fatalf("live run %s final status = %q, want succeeded", runID, finalState.Status)
		}
	}
}

func resolveLiveEvalLLMConfig(t *testing.T) llm.Config {
	t.Helper()

	cfg := llm.Config{
		Provider: strings.TrimSpace(os.Getenv("DOMOUR_LIVE_PROVIDER")),
		BaseURL:  strings.TrimSpace(os.Getenv("DOMOUR_LIVE_BASE_URL")),
		APIKey:   strings.TrimSpace(os.Getenv("DOMOUR_LIVE_API_KEY")),
		Model:    strings.TrimSpace(os.Getenv("DOMOUR_LIVE_MODEL")),
	}
	if cfg.Provider == "" || cfg.APIKey == "" {
		domCfg, err := config.LoadDomourConfig()
		if err == nil {
			if cfg.Provider == "" {
				cfg.Provider = domCfg.DefaultProviderName()
			}
			if cfg.Model == "" {
				cfg.Model = domCfg.DefaultModelName()
			}
			if cfg.APIKey == "" {
				cfg.APIKey = domCfg.APIKeyForProvider(cfg.Provider)
			}
			if cfg.BaseURL == "" {
				cfg.BaseURL = domCfg.BaseURLForProvider(cfg.Provider)
			}
		}
	}
	if cfg.Provider == "" || (cfg.APIKey == "" && !strings.Contains(strings.ToLower(cfg.Provider), "llama") && !strings.Contains(strings.ToLower(cfg.Provider), "cli")) {
		t.Skip(fmt.Sprintf("no live LLM credentials configured (provider=%q)", cfg.Provider))
	}
	return cfg
}

func assertNodeStatus(t *testing.T, state *flow.WorkflowState, nodeID, wantStatus string) {
	t.Helper()
	nd := state.Nodes[nodeID]
	if nd == nil || nd.Status != wantStatus {
		t.Fatalf("node %q = %+v, want status=%q", nodeID, nd, wantStatus)
	}
}

func assertNodePendingOrAbsent(t *testing.T, state *flow.WorkflowState, nodeID string) {
	t.Helper()
	if nd := state.Nodes[nodeID]; nd != nil && nd.Status != flow.StatusPending {
		t.Fatalf("node %q must stay pending prior to activation, got %+v", nodeID, nd)
	}
}
