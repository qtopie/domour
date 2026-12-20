package engine

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/qtopie/domour/ark/schema"
	infraspi "github.com/qtopie/domour/ark/spi/infra"
	"github.com/qtopie/domour/internal/bionic/tool"
	"github.com/qtopie/domour/internal/cognitor/proxy"
	"github.com/qtopie/domour/internal/infra/eventbus/local"
)

func TestLocalOrchestrator_PropagatesWorkspaceMeta(t *testing.T) {
	model := &watchdogMockChatModel{
		respondFunc: func(turn int, in []*schema.Message) *schema.Message {
			if turn == 0 {
				return &schema.Message{
					Role: schema.Assistant,
					ToolCalls: []schema.ToolCall{{
						ID:       "call-ws-1",
						Function: schema.FunctionCall{Name: "shell", Arguments: `{"command":"pwd"}`},
					}},
				}
			}
			return &schema.Message{Role: schema.Assistant, Content: "done"}
		},
	}

	var mu sync.Mutex
	var capturedCmd tool.Command
	exec := &watchdogMockExecutor{
		fn: func(ctx context.Context, cmd tool.Command) (tool.Result, error) {
			mu.Lock()
			capturedCmd = cmd
			mu.Unlock()
			return tool.Result{CommandID: cmd.ID, Observation: "/tmp/proj-beta", Done: true}, nil
		},
	}

	orch := NewLocalOrchestrator(&watchdogMockCognitor{client: proxy.NewTestClient("mock", "mock-flash", model)}, exec, local.NewEventBus())
	_, err := orch.StartWorkflow(context.Background(), "wf-ws-1", AgentWorkflowInput{
		SessionID: "s-ws-2",
		Workspace: "/tmp/proj-beta",
		Stage:     "reply",
		Reasoning: "react",
		Messages:  []*schema.Message{schema.UserMessage("where am i?")},
	})
	if err != nil {
		t.Fatalf("StartWorkflow failed: %v", err)
	}

	st, err := orch.WaitForWorkflow(context.Background(), "wf-ws-1")
	if err != nil {
		t.Fatalf("WaitForWorkflow failed: %v", err)
	}
	if st.Status != "completed" {
		t.Fatalf("expected completed status, got %s (err=%v)", st.Status, st.Err)
	}

	mu.Lock()
	defer mu.Unlock()
	if capturedCmd.Meta["workspace"] != "/tmp/proj-beta" {
		t.Fatalf("expected cmd.Meta[workspace]=%q, got %q", "/tmp/proj-beta", capturedCmd.Meta["workspace"])
	}
	if capturedCmd.Meta["session_id"] != "s-ws-2" {
		t.Fatalf("expected cmd.Meta[session_id]=%q, got %q", "s-ws-2", capturedCmd.Meta["session_id"])
	}
}

func TestWorkflowInput_WorkspaceJSONRoundTrip(t *testing.T) {
	in := infraspi.WorkflowInput{
		SessionID: "auto-1",
		Workspace: "/tmp/proj-gamma",
		Stage:     "autopilot",
	}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	var out infraspi.WorkflowInput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("json.Unmarshal failed: %v", err)
	}
	if out.Workspace != "/tmp/proj-gamma" || out.SessionID != "auto-1" {
		t.Fatalf("unexpected WorkflowInput after round-trip: %+v", out)
	}
}
