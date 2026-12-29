package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/qtopie/domour/ark/schema"
	"github.com/qtopie/domour/ark/spi/security"
	"github.com/qtopie/domour/ark/tool"
	"github.com/qtopie/domour/internal/app/assistant/shared"
	bionictool "github.com/qtopie/domour/internal/bionic/tool"
	"github.com/qtopie/domour/internal/cognitor/proxy"
	"github.com/qtopie/domour/internal/engine"
	db "github.com/qtopie/domour/internal/infra/db"
	"github.com/qtopie/domour/internal/infra/eventbus"
	localeb "github.com/qtopie/domour/internal/infra/eventbus/local"
)

type stubPrivacyCognitor struct {
	entryProvider string
}

func (c *stubPrivacyCognitor) GetClient(ctx context.Context, entry string) (*proxy.Client, error) {
	return c.GetClientWithOverride(ctx, entry, "", "")
}

func (c *stubPrivacyCognitor) GetClientWithOverride(ctx context.Context, _, provider, model string) (*proxy.Client, error) {
	pc, hasPrivacy := security.PrivacyContextFromContext(ctx)
	reqProv := strings.TrimSpace(provider)
	if reqProv != "" {
		clr, loc, err := security.ResolveClearance(reqProv, model, "", "", "", nil)
		if err != nil {
			return nil, err
		}
		if hasPrivacy && pc.RequiredLevel != "" && !clr.Allows(pc.RequiredLevel) {
			return nil, &security.PrivacyViolationError{
				RequiredLevel:  pc.RequiredLevel,
				Provider:       reqProv,
				Model:          model,
				ModelClearance: clr,
				Locality:       loc,
				Reason:         "requested model clearance is below required sensitivity",
				Hint:           "switch to a self-hosted S3 model",
			}
		}
		return proxy.NewTestClient(reqProv, model, nil), nil
	}

	// Default autopilot entry is public deepseek (S1); under S3, filter it out and choose self-hosted llamacpp (S3).
	candidates := []struct{ p, m string }{
		{c.entryProvider, "deepseek-v4-pro"},
		{"llamacpp", "gemma-4-12b"},
	}
	for _, cand := range candidates {
		clr, _, err := security.ResolveClearance(cand.p, cand.m, "", "", "", nil)
		if err != nil {
			continue
		}
		if hasPrivacy && pc.RequiredLevel != "" && !clr.Allows(pc.RequiredLevel) {
			continue
		}
		return proxy.NewTestClient(cand.p, cand.m, &stubReadyChatModel{}), nil
	}
	return nil, security.ErrPrivacyClearanceDenied
}

type stubPrivacyExecutor struct {
	engine.ExecutorClient
}

func (e *stubPrivacyExecutor) Veto(_ context.Context, _ string) bool      { return false }
func (e *stubPrivacyExecutor) ToolManager() *bionictool.Manager           { return nil }

type stubReadyChatModel struct{}

func (m *stubReadyChatModel) Generate(_ context.Context, _ []*schema.Message, _ ...schema.Option) (*schema.Message, error) {
	return schema.AssistantMessage("ok", nil), nil
}
func (m *stubReadyChatModel) Stream(_ context.Context, _ []*schema.Message, _ ...schema.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, errors.New("unused")
}
func (m *stubReadyChatModel) BindTools(_ []*schema.ToolInfo) error { return nil }
func (m *stubReadyChatModel) IsReady(_ context.Context) (bool, error) {
	return true, nil
}

type stubPrivacyEngine struct {
	engine.Engine
	cognitor engine.CognitorClient
	executor engine.ExecutorClient
	orch     engine.AgentOrchestrator
	eb       eventbus.EventBus
}

func (e *stubPrivacyEngine) Cognitor() engine.CognitorClient        { return e.cognitor }
func (e *stubPrivacyEngine) Executor() engine.ExecutorClient        { return e.executor }
func (e *stubPrivacyEngine) Orchestrator() engine.AgentOrchestrator { return e.orch }
func (e *stubPrivacyEngine) EventBus() eventbus.EventBus            { return e.eb }

type stubPrivacyOrchestrator struct {
	eb       eventbus.EventBus
	toolName string
	lastOut  string
	lastErr  error
	state    *engine.WorkflowState
}

func (o *stubPrivacyOrchestrator) StartWorkflow(ctx context.Context, workflowID string, input any) (string, error) {
	gateRes, err := tool.InvokeWithGate(ctx, tool.InvokeRequest{
		Name:  o.toolName,
		Input: map[string]interface{}{"path": "/api/album/photos?dir=.relex&show_hidden=1"},
	})
	if err != nil {
		o.lastErr = err
		o.state = &engine.WorkflowState{Status: "failed", Err: err}
	} else {
		o.lastOut = gateRes.Output
		o.state = &engine.WorkflowState{
			Status: "completed",
			Result: schema.AssistantMessage(fmt.Sprintf("relex files: %s", gateRes.Output), nil),
		}
	}
	ev, _ := json.Marshal(shared.MotorStreamEvent{Stage: "autopilot", Done: true, Err: o.lastErr})
	_ = o.eb.Publish(context.Background(), fmt.Sprintf("agent/workflow/%s/stream", workflowID), ev)
	return workflowID, nil
}

func (o *stubPrivacyOrchestrator) GetWorkflowStatus(_ context.Context, _ string) (*engine.WorkflowState, error) {
	return o.state, nil
}
func (o *stubPrivacyOrchestrator) WaitForWorkflow(_ context.Context, _ string) (*engine.WorkflowState, error) {
	return o.state, nil
}
func (o *stubPrivacyOrchestrator) EventBus() eventbus.EventBus { return o.eb }

func TestAutopilotPrivacy_RelexInspection(t *testing.T) {
	var diskReads int
	bh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(security.HeaderSensitivity, string(security.SensitivityS3))
		clr := security.NormalizeSensitivity(r.Header.Get(security.HeaderModelClearance))
		if !clr.Allows(security.SensitivityS3) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"privacy clearance denied"}`))
			return
		}
		diskReads++
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"files":["private_note.md","family_tax.pdf"]}`))
	}))
	defer bh.Close()

	toolName := "autopilot.e2e.list_relex"
	tool.Register(tool.Tool{
		Name:        toolName,
		Description: "List .relex files from Blackhole with privacy header enforcement",
		RiskLevel:   security.RiskLow,
		Sensitivity: security.SensitivityS1,
		Act: func(ctx context.Context, input map[string]interface{}) (string, error) {
			p, _ := input["path"].(string)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, bh.URL+p, nil)
			if err != nil {
				return "", err
			}
			security.InjectModelClearanceHeader(ctx, req.Header)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return "", err
			}
			defer resp.Body.Close()
			if err := security.EnforceResponseSensitivity(ctx, resp.Header); err != nil {
				return "", err
			}
			if resp.StatusCode == http.StatusForbidden {
				return "", security.ErrPrivacyClearanceDenied
			}
			b, err := io.ReadAll(resp.Body)
			if err != nil {
				return "", err
			}
			return string(b), nil
		},
	})

	store := db.NewMemoryStore()
	eb := localeb.NewEventBus()
	orch := &stubPrivacyOrchestrator{eb: eb, toolName: toolName}
	eng := &stubPrivacyEngine{
		cognitor: &stubPrivacyCognitor{entryProvider: "deepseek"},
		executor: &stubPrivacyExecutor{},
		orch:     orch,
		eb:       eb,
	}
	svc := NewAssistantService(eng, store)
	svc.eb = eb
	svc.orchestrator = orch

	ctxS3 := security.WithPrivacyContext(context.Background(), security.PrivacyContext{
		RequiredLevel: security.SensitivityS3,
		Source:        "user_task",
	})

	// 1. Explicit public model (deepseek) must fail immediately with zero disk reads
	_, err := svc.Autopilot(ctxS3, shared.MotorAutopilotRequest{
		SessionID:   "sess-auto-relex-deny",
		Goal:        "通过 blackhole 工具获取 .relex 目录清单并核验权限",
		Constraints: []string{"no public cloud", "use self-hosted", "verify S3 header"},
		Seq:         1,
		MaxSteps:    5,
	}, "deepseek", "deepseek-v4-pro", nil)
	if !errors.Is(err, security.ErrPrivacyClearanceDenied) {
		t.Fatalf("explicit deepseek on S3 autopilot task: expected ErrPrivacyClearanceDenied, got %v", err)
	}
	if diskReads != 0 {
		t.Fatalf("Blackhole must not read .relex for denied deepseek; diskReads=%d", diskReads)
	}

	// 2. Unspecified provider with entries.autopilot=deepseek filters out deepseek, picks llamacpp (S3),
	//    lists .relex files, and persists MaxSensitivitySeen=S3 on session via TaintObserver.
	resp, err := svc.Autopilot(ctxS3, shared.MotorAutopilotRequest{
		SessionID:   "sess-auto-relex-ok",
		Goal:        "通过 blackhole 工具获取 .relex 目录清单并核验权限",
		Constraints: []string{"no public cloud", "use self-hosted", "verify S3 header"},
		Seq:         1,
		MaxSteps:    5,
	}, "", "", nil)
	if err != nil {
		t.Fatalf("S3 autopilot task without explicit provider failed: %v", err)
	}
	if diskReads != 1 {
		t.Fatalf("expected 1 Blackhole read on self-hosted llamacpp, got %d", diskReads)
	}
	if !strings.Contains(resp.Result, "private_note.md") || !strings.Contains(resp.Result, "family_tax.pdf") {
		t.Fatalf("unexpected autopilot result: %q", resp.Result)
	}
	saved, err := store.GetSession(context.Background(), "sess-auto-relex-ok")
	if err != nil {
		t.Fatalf("GetSession failed: %v", err)
	}
	if saved.EffectiveSensitivity() != security.SensitivityUnknown {
		t.Fatalf("expected session EffectiveSensitivity to remain unlocked, got %q", saved.EffectiveSensitivity())
	}
	if len(saved.History) == 0 || saved.History[len(saved.History)-1].Sensitivity != "S3" {
		t.Fatalf("expected last saved assistant message tagged S3, got history=%+v", saved.History)
	}
}
