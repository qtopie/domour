package flow

import (
	"context"
	"strings"
	"testing"

	"github.com/qtopie/domour/ark/schema"
)

type mockChatModel struct {
	gotMessages []*schema.Message
	gotModel    string
	reply       string
}

func (m *mockChatModel) Generate(_ context.Context, input []*schema.Message, opts ...schema.Option) (*schema.Message, error) {
	m.gotMessages = input
	m.gotModel = schema.ApplyOptions(opts...).Model
	return &schema.Message{
		Role:    schema.Assistant,
		Content: m.reply,
		ResponseMeta: &schema.ResponseMeta{
			Usage: &schema.TokenUsage{TotalTokens: 42},
		},
	}, nil
}

func (m *mockChatModel) Stream(_ context.Context, _ []*schema.Message, _ ...schema.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, nil
}

type mockAgentRunner struct {
	gotReq AgentRunRequest
	res    *AgentRunResult
}

func (r *mockAgentRunner) Run(_ context.Context, req AgentRunRequest) (*AgentRunResult, error) {
	r.gotReq = req
	return r.res, nil
}

func TestDefaultAgentAction_ChatModelAndAgentRunner(t *testing.T) {
	t.Parallel()

	act := &DefaultAgentAction{}

	// 1. Missing both ChatModel and AgentRunner returns explicit error.
	_, err := act.Execute(&ActionContext{
		Context: context.Background(),
		Node:    &Node{ID: "a1", Label: "A1", Type: NodeTypeAgent},
	})
	if err == nil {
		t.Fatal("expected error when neither AgentRunner nor ChatModel is configured")
	}

	// 2. ChatModel path expands templates and passes WithModel.
	cm := &mockChatModel{reply: "chatmodel-ok"}
	out, err := act.Execute(&ActionContext{
		Context:   context.Background(),
		RunID:     "run-1",
		Node:      &Node{ID: "a1", Label: "A1", Type: NodeTypeAgent, Attributes: map[string]string{"system_prompt": "Repo={{vars.repo}}", "model": "gpt-4o"}},
		NodeData:  &NodeData{NodeID: "a1", Inputs: map[string]any{"prompt": "Analyze {{vars.repo}}", "human_feedback": "be concise", "loop_count": 1}},
		GraphVars: map[string]string{"repo": "domour"},
		ChatModel: cm,
	})
	if err != nil {
		t.Fatalf("ChatModel Execute error = %v", err)
	}
	if cm.gotModel != "gpt-4o" {
		t.Fatalf("gotModel = %q, want gpt-4o", cm.gotModel)
	}
	if len(cm.gotMessages) != 2 || cm.gotMessages[0].Content != "Repo=domour" || !strings.Contains(cm.gotMessages[1].Content, "Analyze domour") || !strings.Contains(cm.gotMessages[1].Content, "be concise") {
		t.Fatalf("unexpected ChatModel messages: %+v", cm.gotMessages)
	}
	if out["response"] != "chatmodel-ok" || out["tokens"] != 42 {
		t.Fatalf("unexpected ChatModel outputs: %+v", out)
	}

	// 3. AgentRunner takes precedence over ChatModel.
	runner := &mockAgentRunner{
		res: &AgentRunResult{
			Text:        "runner-ok",
			TotalTokens: 100,
			Outputs:     map[string]any{"score": 95},
		},
	}
	out2, err := act.Execute(&ActionContext{
		Context:     context.Background(),
		RunID:       "run-1",
		Node:        &Node{ID: "a1", Label: "A1", Type: NodeTypeAgent},
		ChatModel:   cm,
		AgentRunner: runner,
	})
	if err != nil {
		t.Fatalf("AgentRunner Execute error = %v", err)
	}
	if out2["summary"] != "runner-ok" || out2["score"] != 95 {
		t.Fatalf("unexpected AgentRunner outputs: %+v", out2)
	}
}

func TestWebMCPAction_FailClosedAndHandler(t *testing.T) {
	t.Parallel()

	// Nil handler must fail closed (never silently approve).
	emitter := NewEventEmitter()
	events, unsub := emitter.Subscribe("r1", 8)
	defer unsub()

	nilAction := NewWebMCPAction(nil)
	_, err := nilAction.Execute(&ActionContext{
		Context: context.Background(),
		RunID:   "r1",
		Node:    &Node{ID: "gate", Type: NodeTypeDefault},
		Emitter: emitter,
	})
	if err == nil {
		t.Fatal("expected WebMCPAction with nil handler to fail closed")
	}

	var sawInteraction bool
	for len(events) > 0 {
		evt := <-events
		if evt.Type == EventInteraction {
			sawInteraction = true
		}
	}
	if !sawInteraction {
		t.Fatal("expected EventInteraction to be emitted")
	}

	okAction := NewWebMCPAction(func(_ context.Context, toolName string, args map[string]any) (map[string]any, error) {
		return map[string]any{"tool": toolName, "approved": true, "node_id": args["node_id"]}, nil
	})
	out, err := okAction.Execute(&ActionContext{
		Context: context.Background(),
		RunID:   "r1",
		Node:    &Node{ID: "gate", Attributes: map[string]string{"tool_name": "custom_dialog"}},
	})
	if err != nil {
		t.Fatalf("WebMCPAction Execute error = %v", err)
	}
	if out["tool"] != "custom_dialog" || out["approved"] != true {
		t.Fatalf("unexpected WebMCPAction output: %+v", out)
	}
}
