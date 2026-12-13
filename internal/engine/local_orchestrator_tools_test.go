package engine

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/qtopie/domour/internal/app/assistant/shared"
	"github.com/qtopie/domour/internal/bionic/tool"
	"github.com/qtopie/domour/internal/cognitor/proxy"
	"github.com/qtopie/domour/internal/infra/eventbus/local"
)

type orchestratorToolMgrExecutor struct {
	mgr *tool.Manager
}

func (e *orchestratorToolMgrExecutor) Execute(ctx context.Context, cmd tool.Command) (tool.Result, error) {
	return e.mgr.Execute(ctx, cmd)
}
func (e *orchestratorToolMgrExecutor) Veto(context.Context, string) bool         { return false }
func (e *orchestratorToolMgrExecutor) ListTools(context.Context) ([]tool.ToolInfo, error) {
	return e.mgr.List(), nil
}
func (e *orchestratorToolMgrExecutor) ToolManager() *tool.Manager { return e.mgr }

func TestLocalOrchestrator_AskQuestionHaltsLoopAndUpdateStepsEmitsPlan(t *testing.T) {
	mgr := tool.NewManager(tool.WithCleanupInterval(0))
	defer mgr.Close()
	if err := mgr.Register(mgr.NewUpdateStepsTool()); err != nil {
		t.Fatalf("register update_steps: %v", err)
	}
	if err := mgr.Register(mgr.NewAskQuestionTool()); err != nil {
		t.Fatalf("register ask_question: %v", err)
	}

	model := &watchdogMockChatModel{
		respondFunc: func(turn int, in []*schema.Message) *schema.Message {
			if turn == 0 {
				return &schema.Message{
					Role: schema.Assistant,
					ToolCalls: []schema.ToolCall{
						{
							ID: "tc-steps",
							Function: schema.FunctionCall{
								Name:      "update_steps",
								Arguments: `{"steps":[{"title":"Clarify requirements","status":"in_progress"}]}`,
							},
						},
						{
							ID: "tc-ask",
							Function: schema.FunctionCall{
								Name:      "ask_question",
								Arguments: `{"questions":[{"question":"Which env?","options":["dev","prod"]}]}`,
							},
						},
					},
				}
			}
			t.Fatalf("expected ReAct loop to halt early on needs_user_input, got turn=%d", turn)
			return &schema.Message{Role: schema.Assistant, Content: "unexpected"}
		},
	}

	eb := local.NewEventBus()
	var mu sync.Mutex
	var events []shared.MotorStreamEvent
	streamDone := make(chan struct{})
	var doneOnce sync.Once
	sub, err := eb.Subscribe(context.Background(), "agent/workflow/wf-halt-1/stream", func(data []byte) {
		var ev shared.MotorStreamEvent
		if err := json.Unmarshal(data, &ev); err == nil {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
			if ev.Done {
				doneOnce.Do(func() { close(streamDone) })
			}
		}
	})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer sub.Unsubscribe()

	orch := NewLocalOrchestrator(
		&watchdogMockCognitor{client: proxy.NewTestClient("mock", "mock-flash", model)},
		&orchestratorToolMgrExecutor{mgr: mgr},
		eb,
	)

	if _, err := orch.StartWorkflow(context.Background(), "wf-halt-1", AgentWorkflowInput{
		SessionID:   "sess-halt",
		Stage:       "reply",
		Reasoning:   "react",
		StreamFinal: true,
		Messages:    []*schema.Message{schema.UserMessage("deploy it")},
	}); err != nil {
		t.Fatalf("StartWorkflow: %v", err)
	}

	st, err := orch.WaitForWorkflow(context.Background(), "wf-halt-1")
	if err != nil {
		t.Fatalf("WaitForWorkflow: %v", err)
	}
	if st.Status != "completed" || st.Result == nil || !strings.Contains(st.Result.Content, "Which env?") {
		t.Fatalf("unexpected workflow result: status=%s result=%+v err=%v", st.Status, st.Result, st.Err)
	}

	select {
	case <-streamDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stream completion event")
	}

	mu.Lock()
	defer mu.Unlock()
	foundPlanEvent := false
	for _, ev := range events {
		if ev.Stage == "plan" && ev.Thinking != nil && ev.Thinking.Stage == "steps" && strings.Contains(ev.Content, "Clarify requirements") {
			foundPlanEvent = true
			break
		}
	}
	if !foundPlanEvent {
		t.Fatalf("expected Stage=plan Thinking.Stage=steps event for update_steps, got %+v", events)
	}
}

func TestLocalOrchestrator_PlannerSeedsToolManagerSteps(t *testing.T) {
	mgr := tool.NewManager(tool.WithCleanupInterval(0))
	defer mgr.Close()

	model := &watchdogMockChatModel{
		respondFunc: func(turn int, in []*schema.Message) *schema.Message {
			if turn == 0 {
				return &schema.Message{
					Role:    schema.Assistant,
					Content: "1. Inspect files\n2. Apply fix\n3. Run tests",
				}
			}
			return &schema.Message{Role: schema.Assistant, Content: "All done."}
		},
	}

	orch := NewLocalOrchestrator(
		&watchdogMockCognitor{client: proxy.NewTestClient("mock", "mock-pro", model)},
		&orchestratorToolMgrExecutor{mgr: mgr},
		local.NewEventBus(),
	)

	if _, err := orch.StartWorkflow(context.Background(), "wf-plan-seed", AgentWorkflowInput{
		SessionID: "sess-planner",
		Stage:     "reply",
		Reasoning: "planner",
		Messages:  []*schema.Message{schema.UserMessage("plan and fix")},
	}); err != nil {
		t.Fatalf("StartWorkflow: %v", err)
	}
	st, err := orch.WaitForWorkflow(context.Background(), "wf-plan-seed")
	if err != nil || st.Status != "completed" {
		t.Fatalf("WaitForWorkflow failed: status=%s err=%v", st.Status, err)
	}

	steps := mgr.GetSteps("sess-planner")
	if len(steps) != 3 {
		t.Fatalf("expected 3 seeded steps in ToolManager, got %d (%+v)", len(steps), steps)
	}
	if steps[0].Title != "Inspect files" || steps[0].Status != tool.PlanStepPending {
		t.Fatalf("unexpected first seeded step: %+v", steps[0])
	}
}
