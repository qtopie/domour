package assistant

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	einomodel "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/qtopie/domour/ark/session"
	"github.com/qtopie/domour/ark/spi/cognition"
	"github.com/qtopie/domour/internal/app/assistant/shared"
	"github.com/qtopie/domour/internal/bionic/tool"
	"github.com/qtopie/domour/internal/cognitor/proxy"
	"github.com/qtopie/domour/internal/engine"
	db "github.com/qtopie/domour/internal/infra/db"
)

type cpFakeChatModel struct {
	provider string
	model    string
}

func (f *cpFakeChatModel) Generate(_ context.Context, _ []*schema.Message, _ ...einomodel.Option) (*schema.Message, error) {
	return schema.AssistantMessage("checkpoint summary from "+f.provider+"/"+f.model, nil), nil
}

func (f *cpFakeChatModel) Stream(ctx context.Context, msgs []*schema.Message, opts ...einomodel.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := f.Generate(ctx, msgs, opts...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]*schema.Message{msg}), nil
}

func (f *cpFakeChatModel) BindTools(_ []*schema.ToolInfo) error { return nil }

type cpFakeCognitor struct{}

func (c *cpFakeCognitor) GetClient(_ context.Context, _ string) (*proxy.Client, error) {
	return proxy.NewTestClient("default-p", "default-m", &cpFakeChatModel{provider: "default-p", model: "default-m"}), nil
}

func (c *cpFakeCognitor) GetClientWithOverride(_ context.Context, _, provider, model string) (*proxy.Client, error) {
	return proxy.NewTestClient(provider, model, &cpFakeChatModel{provider: provider, model: model}), nil
}

type cpFakeExecutor struct{}

func (cpFakeExecutor) Execute(_ context.Context, _ tool.Command) (tool.Result, error) {
	return tool.Result{}, nil
}
func (cpFakeExecutor) Veto(_ context.Context, _ string) bool           { return false }
func (cpFakeExecutor) ListTools(_ context.Context) ([]tool.ToolInfo, error) { return nil, nil }
func (cpFakeExecutor) ToolManager() *tool.Manager                             { return nil }

// [SPEC-DOMOUR-COG-009] Autopilot triggers Checkpoint & Reset at threshold, writes JSON artifact,
// resets history to concise summary, preserves Session.Workspace and stickiness, and returns Status="checkpointed".
func TestAutopilotCheckpointReset_PreservesWorkspaceAndWritesArtifact(t *testing.T) {
	// 1. Threshold trigger unit checks
	if trig, _ := shouldTriggerSessionCheckpoint(cognition.ModeExecutionPolicy{}, 100, time.Hour); trig {
		t.Fatalf("expected disabled policy (0 thresholds) not to trigger checkpoint")
	}
	if trig, reason := shouldTriggerSessionCheckpoint(cognition.ModeExecutionPolicy{MaxTurnsBeforeReset: 4}, 4, time.Second); !trig || reason != "max_turns_reached" {
		t.Fatalf("expected max_turns_reached, got trig=%v reason=%q", trig, reason)
	}
	if trig, reason := shouldTriggerSessionCheckpoint(cognition.ModeExecutionPolicy{SessionResetDuration: 10 * time.Second}, 1, 10*time.Second); !trig || reason != "reset_duration_reached" {
		t.Fatalf("expected reset_duration_reached, got trig=%v reason=%q", trig, reason)
	}

	// 2. End-to-end Autopilot checkpoint & reset with isolated workspace
	wsDir := t.TempDir()
	ctx := context.Background()
	store := db.NewMemoryStore()

	const providerName = "mock-cp-provider"
	proxy.SetProviderHealth(providerName, true, nil)
	defer proxy.SetProviderHealth(providerName, false, nil)

	cog := &cpFakeCognitor{}
	eng := engine.NewEngine(cog, cpFakeExecutor{})
	svc := NewAssistantService(
		eng,
		store,
		WithServiceExecutionPolicies(map[cognition.ExecutionMode]cognition.ModeExecutionPolicy{
			cognition.ModeAutopilot: {
				MaxTurnsBeforeReset: 2,
			},
		}),
	)

	const sessionID = "s-cp-autopilot-1"
	if err := store.SaveSession(ctx, session.Session{
		ID:             sessionID,
		Workspace:      wsDir,
		ActiveProvider: providerName,
		ActiveModel:    "mock-cp-model",
	}); err != nil {
		t.Fatalf("seed session failed: %v", err)
	}

	resp, err := svc.Autopilot(ctx, shared.MotorAutopilotRequest{
		SessionID:   sessionID,
		Seq:         1,
		Goal:        "Refactor telemetry pipeline and save progress handoff",
		Constraints: []string{"preserve workspace binding", "minimal diff", "keep tests green"},
		MaxSteps:    5,
	}, providerName, "mock-cp-model", nil)
	if err != nil {
		t.Fatalf("Autopilot failed: %v", err)
	}

	if resp.Status != "checkpointed" {
		t.Fatalf("expected Status='checkpointed', got %q (meta=%+v)", resp.Status, resp.Meta)
	}
	cpPath := resp.Meta["checkpoint_path"]
	if cpPath == "" {
		t.Fatalf("expected non-empty Meta[checkpoint_path], got %+v", resp.Meta)
	}
	if resp.Meta["checkpoint_reason"] != "max_turns_reached" {
		t.Fatalf("expected checkpoint_reason='max_turns_reached', got %q", resp.Meta["checkpoint_reason"])
	}
	if resp.Meta["workspace"] != wsDir {
		t.Fatalf("expected Meta[workspace]=%q, got %q", wsDir, resp.Meta["workspace"])
	}

	expectedPrefix := filepath.Join(wsDir, ".domour", "checkpoints")
	if !strings.HasPrefix(cpPath, expectedPrefix) {
		t.Fatalf("expected checkpoint under %q, got %q", expectedPrefix, cpPath)
	}

	raw, err := os.ReadFile(cpPath)
	if err != nil {
		t.Fatalf("read checkpoint file %q failed: %v", cpPath, err)
	}
	var cp SessionCheckpoint
	if err := json.Unmarshal(raw, &cp); err != nil {
		t.Fatalf("unmarshal checkpoint JSON failed: %v", err)
	}
	if cp.SessionID != sessionID || cp.Workspace != wsDir || cp.Turns < 2 || cp.Reason != "max_turns_reached" {
		t.Fatalf("unexpected checkpoint payload: %+v", cp)
	}

	// Verify session history was reset while preserving workspace, handoff summary, and stickiness
	sess, err := store.GetSession(ctx, sessionID)
	if err != nil {
		t.Fatalf("GetSession failed: %v", err)
	}
	if len(sess.History) != 0 {
		t.Fatalf("expected reset session History to be empty, got %d items", len(sess.History))
	}
	if !strings.Contains(sess.MemorySummary, cpPath) {
		t.Fatalf("expected MemorySummary to contain checkpoint path %q, got %q", cpPath, sess.MemorySummary)
	}
	if sess.Workspace != wsDir {
		t.Fatalf("expected Session.Workspace preserved as %q, got %q", wsDir, sess.Workspace)
	}
	if sess.ActiveProvider != providerName || sess.ActiveModel != "mock-cp-model" {
		t.Fatalf("expected stickiness preserved (%s/%s), got (%s/%s)",
			providerName, "mock-cp-model", sess.ActiveProvider, sess.ActiveModel)
	}
}
