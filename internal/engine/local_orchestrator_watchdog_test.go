package engine

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	einomodel "github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/qtopie/domour/ark/spi/cognition"
	"github.com/qtopie/domour/internal/bionic/tool"
	"github.com/qtopie/domour/internal/cognitor/proxy"
	"github.com/qtopie/domour/internal/infra/eventbus/local"
)

type watchdogMockChatModel struct {
	mu          sync.Mutex
	turn        int
	seenInputs  [][]*schema.Message
	respondFunc func(turn int, in []*schema.Message) *schema.Message
}

func (m *watchdogMockChatModel) Generate(ctx context.Context, in []*schema.Message, opts ...einomodel.Option) (*schema.Message, error) {
	m.mu.Lock()
	turn := m.turn
	m.turn++
	copied := append([]*schema.Message(nil), in...)
	m.seenInputs = append(m.seenInputs, copied)
	m.mu.Unlock()
	return m.respondFunc(turn, in), nil
}

func (m *watchdogMockChatModel) Stream(ctx context.Context, in []*schema.Message, opts ...einomodel.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := m.Generate(ctx, in, opts...)
	if err != nil {
		return nil, err
	}
	sr, sw := schema.Pipe[*schema.Message](1)
	go func() {
		defer sw.Close()
		sw.Send(msg, nil)
	}()
	return sr, nil
}

func (m *watchdogMockChatModel) BindTools(tools []*schema.ToolInfo) error { return nil }
func (m *watchdogMockChatModel) WithTools(tools []*schema.ToolInfo) (einomodel.ToolCallingChatModel, error) {
	return m, nil
}

type watchdogMockCognitor struct {
	client *proxy.Client
}

func (c *watchdogMockCognitor) GetClient(ctx context.Context, entry string) (*proxy.Client, error) {
	return c.client, nil
}
func (c *watchdogMockCognitor) GetClientWithOverride(ctx context.Context, entry, provider, model string) (*proxy.Client, error) {
	return c.client, nil
}

type watchdogMockExecutor struct {
	fn func(ctx context.Context, cmd tool.Command) (tool.Result, error)
}

func (e *watchdogMockExecutor) Execute(ctx context.Context, command tool.Command) (tool.Result, error) {
	return e.fn(ctx, command)
}
func (e *watchdogMockExecutor) Veto(ctx context.Context, action string) bool     { return false }
func (e *watchdogMockExecutor) ListTools(ctx context.Context) ([]tool.ToolInfo, error) { return nil, nil }
func (e *watchdogMockExecutor) ToolManager() *tool.Manager                       { return nil }

func TestLocalOrchestrator_SelfCorrectionBreakerAndCancel(t *testing.T) {
	// Case 1: Single-tool timeout injects [Cerebellum Watchdog] and lets Brain self-correct to toolB.
	var recordedEpisodes []cognition.Episode
	var epMu sync.Mutex

	model1 := &watchdogMockChatModel{
		respondFunc: func(turn int, in []*schema.Message) *schema.Message {
			switch turn {
			case 0:
				return &schema.Message{
					Role: schema.Assistant,
					ToolCalls: []schema.ToolCall{{
						ID:       "call-1",
						Function: schema.FunctionCall{Name: "toolA", Arguments: `{"cmd":"cosmos-star version"}`},
					}},
				}
			case 1:
				return &schema.Message{
					Role: schema.Assistant,
					ToolCalls: []schema.ToolCall{{
						ID:       "call-2",
						Function: schema.FunctionCall{Name: "toolB", Arguments: `{"cmd":"cosmos-star --version"}`},
					}},
				}
			default:
				return &schema.Message{Role: schema.Assistant, Content: "recovered-via-toolB"}
			}
		},
	}

	exec1 := &watchdogMockExecutor{
		fn: func(ctx context.Context, cmd tool.Command) (tool.Result, error) {
			if cmd.Action == "toolA" {
				<-ctx.Done()
				return tool.Result{}, &tool.WatchdogTimeoutError{
					Reason:        "idle_timeout",
					Elapsed:       120 * time.Millisecond,
					PartialOutput: "starting daemon...",
					Err:           ctx.Err(),
				}
			}
			return tool.Result{CommandID: cmd.ID, Observation: "v1.2.3", Done: true}, nil
		},
	}

	orch1 := NewLocalOrchestrator(&watchdogMockCognitor{client: proxy.NewTestClient("mock", "mock-flash", model1)}, exec1, local.NewEventBus())
	orch1.SetEpisodeRecorder(func(_ context.Context, ep cognition.Episode) {
		epMu.Lock()
		recordedEpisodes = append(recordedEpisodes, ep)
		epMu.Unlock()
	})

	_, err := orch1.StartWorkflow(context.Background(), "wf-self-correct", AgentWorkflowInput{
		SessionID: "sess-1",
		Stage:     "reply",
		Reasoning: "react",
		Messages:  []*schema.Message{schema.UserMessage("check version")},
		Policy: &cognition.ModeExecutionPolicy{
			ToolIdleTimeout:           120 * time.Millisecond,
			ToolHardTimeout:           200 * time.Millisecond,
			SameToolTimeoutBreaker:    2,
			ConsecutiveFailureBreaker: 3,
		},
	})
	if err != nil {
		t.Fatalf("StartWorkflow failed: %v", err)
	}
	st1, err := orch1.WaitForWorkflow(context.Background(), "wf-self-correct")
	if err != nil {
		t.Fatalf("WaitForWorkflow failed: %v", err)
	}
	if st1.Status != "completed" || st1.Result == nil || st1.Result.Content != "recovered-via-toolB" {
		t.Fatalf("expected self-corrected completion, got status=%s err=%v res=%v", st1.Status, st1.Err, st1.Result)
	}
	// Verify [Cerebellum Watchdog] observation was fed to Turn 1.
	foundWatchdog := false
	for _, m := range model1.seenInputs[1] {
		if m.Role == schema.Tool && strings.Contains(m.Content, "[Cerebellum Watchdog]") {
			foundWatchdog = true
		}
	}
	if !foundWatchdog {
		t.Fatal("expected [Cerebellum Watchdog] tool observation in turn 1")
	}
	epMu.Lock()
	epCount := len(recordedEpisodes)
	epMu.Unlock()
	if epCount != 1 || recordedEpisodes[0].Category != "tool_self_correction" {
		t.Fatalf("expected 1 tool_self_correction episode, got %+v", recordedEpisodes)
	}

	// Case 2: Repeated same-tool timeouts trigger circuit breaker and graceful synthesis.
	model2 := &watchdogMockChatModel{
		respondFunc: func(turn int, in []*schema.Message) *schema.Message {
			if turn < 2 {
				return &schema.Message{
					Role: schema.Assistant,
					ToolCalls: []schema.ToolCall{{
						ID:       fmt.Sprintf("loop-%d", turn),
						Function: schema.FunctionCall{Name: "toolA", Arguments: `{}`},
					}},
				}
			}
			return &schema.Message{Role: schema.Assistant, Content: "breaker-synthesized"}
		},
	}
	orch2 := NewLocalOrchestrator(&watchdogMockCognitor{client: proxy.NewTestClient("mock", "mock-flash", model2)}, exec1, local.NewEventBus())
	_, err = orch2.StartWorkflow(context.Background(), "wf-breaker", AgentWorkflowInput{
		SessionID: "sess-2",
		Stage:     "reply",
		Reasoning: "react",
		Messages:  []*schema.Message{schema.UserMessage("run")},
		Policy: &cognition.ModeExecutionPolicy{
			ToolIdleTimeout:           80 * time.Millisecond,
			ToolHardTimeout:           100 * time.Millisecond,
			SameToolTimeoutBreaker:    2,
			ConsecutiveFailureBreaker: 4,
		},
	})
	if err != nil {
		t.Fatalf("StartWorkflow breaker failed: %v", err)
	}
	st2, err := orch2.WaitForWorkflow(context.Background(), "wf-breaker")
	if err != nil {
		t.Fatalf("WaitForWorkflow breaker failed: %v", err)
	}
	if st2.Status != "completed" || st2.Result == nil || st2.Result.Content != "breaker-synthesized" {
		t.Fatalf("expected breaker synthesis completion, got status=%s err=%v res=%v", st2.Status, st2.Err, st2.Result)
	}

	// Case 3: CancelWorkflow propagates cancellation to in-flight blocking tool.
	model3 := &watchdogMockChatModel{
		respondFunc: func(turn int, in []*schema.Message) *schema.Message {
			return &schema.Message{
				Role: schema.Assistant,
				ToolCalls: []schema.ToolCall{{
					ID:       "cancel-call",
					Function: schema.FunctionCall{Name: "toolA", Arguments: `{}`},
				}},
			}
		},
	}
	var toolCanceled atomic.Bool
	toolStarted := make(chan struct{})
	exec3 := &watchdogMockExecutor{
		fn: func(ctx context.Context, cmd tool.Command) (tool.Result, error) {
			close(toolStarted)
			<-ctx.Done()
			toolCanceled.Store(true)
			return tool.Result{}, ctx.Err()
		},
	}
	orch3 := NewLocalOrchestrator(&watchdogMockCognitor{client: proxy.NewTestClient("mock", "mock-flash", model3)}, exec3, local.NewEventBus())
	_, err = orch3.StartWorkflow(context.Background(), "wf-cancel", AgentWorkflowInput{
		SessionID: "sess-3",
		Stage:     "autopilot",
		Reasoning: "react",
		Messages:  []*schema.Message{schema.UserMessage("block")},
		Policy: &cognition.ModeExecutionPolicy{
			ToolIdleTimeout: 30 * time.Second,
			ToolHardTimeout: 0,
			WorkflowTimeout: 0,
		},
	})
	if err != nil {
		t.Fatalf("StartWorkflow cancel failed: %v", err)
	}
	select {
	case <-toolStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for tool execution to start")
	}
	if err := orch3.CancelWorkflow("wf-cancel"); err != nil {
		t.Fatalf("CancelWorkflow failed: %v", err)
	}
	st3, err := orch3.WaitForWorkflow(context.Background(), "wf-cancel")
	if err != nil {
		t.Fatalf("WaitForWorkflow cancel failed: %v", err)
	}
	if st3.Status != "failed" || !toolCanceled.Load() {
		t.Fatalf("expected canceled workflow & tool, got status=%s canceled=%v", st3.Status, toolCanceled.Load())
	}
}
