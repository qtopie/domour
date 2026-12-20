package flow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/qtopie/domour/ark/schema"
)

type streamingMockChatModel struct {
	streamFn   func(ctx context.Context, input []*schema.Message, opts ...schema.Option) (*schema.StreamReader[*schema.Message], error)
	generateFn func(ctx context.Context, input []*schema.Message, opts ...schema.Option) (*schema.Message, error)
}

func (m *streamingMockChatModel) Generate(ctx context.Context, input []*schema.Message, opts ...schema.Option) (*schema.Message, error) {
	if m.generateFn != nil {
		return m.generateFn(ctx, input, opts...)
	}
	return nil, errors.New("generate not implemented")
}

func (m *streamingMockChatModel) Stream(ctx context.Context, input []*schema.Message, opts ...schema.Option) (*schema.StreamReader[*schema.Message], error) {
	if m.streamFn != nil {
		return m.streamFn(ctx, input, opts...)
	}
	return nil, errors.New("stream not supported")
}

func TestEngine_StructuredInteraction_PersistenceAndResume_Stores(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	fs, err := NewFileStore(tmpDir)
	if err != nil {
		t.Fatalf("NewFileStore error = %v", err)
	}

	stores := []struct {
		name  string
		store WorkflowStore
	}{
		{name: "MemoryStore", store: NewMemoryStore()},
		{name: "FileStore", store: fs},
	}

	for _, sc := range stores {
		sc := sc
		t.Run(sc.name, func(t *testing.T) {
			t.Parallel()

			g := NewGraph().
				AddNode(&Node{ID: "choose", Label: "Pick Target", Type: NodeTypeDefault, Attributes: map[string]string{"action": "chooser"}}).
				AddNode(&Node{ID: "gate", Label: "Deploy Gate", Type: NodeTypeGuardrail, Attributes: map[string]string{"description": "Confirm prod deploy", "risk_level": "high"}}).
				AddNode(&Node{ID: "finish", Type: NodeTypeDefault}).
				AddEdge(&Edge{From: "choose", To: "gate"}).
				AddEdge(&Edge{From: "gate", To: "finish", Condition: "outputs.approved == true"})

			eng := NewEngine(sc.store)
			eng.RegisterAction("chooser", ActionFunc(func(actx *ActionContext) (map[string]any, error) {
				if env, ok := actx.NodeData.Inputs["target_env"].(string); ok && env != "" {
					return map[string]any{"target_env": env}, nil
				}
				return nil, SuspendWithInteraction(&InteractionSpec{
					Kind:          InteractionChoice,
					Title:         "Select target environment",
					Description:   "Choose where to deploy",
					DefaultAction: "staging",
					Options: []InteractionOption{
						{Value: "staging", Label: "Staging"},
						{Value: "prod", Label: "Production"},
					},
					Fields: []InteractionField{
						{Name: "target_env", Label: "Target Env", Type: "select", Required: true, Default: "staging"},
					},
				}, map[string]any{"draft": "ready"})
			}))

			ctx := context.Background()
			runID := "hitl-" + sc.name
			if err := sc.store.CreateWorkflowRun(ctx, &WorkflowRunMeta{ID: runID, WorkflowID: "wf-hitl", Graph: g}, nil); err != nil {
				t.Fatalf("CreateWorkflowRun error = %v", err)
			}

			evCh, unsub := eng.SubscribeWithReplay(runID, 0, 64)
			defer unsub()

			if err := eng.Execute(ctx, runID); err != nil {
				t.Fatalf("Execute error = %v", err)
			}

			_, st1, err := sc.store.GetWorkflowRun(ctx, runID)
			if err != nil {
				t.Fatalf("GetWorkflowRun error = %v", err)
			}
			nd1 := st1.Nodes["choose"]
			if nd1 == nil || nd1.PendingInteraction == nil || nd1.PendingInteraction.Kind != InteractionChoice {
				t.Fatalf("expected persisted InteractionChoice on choose, got %+v", nd1)
			}

			if sc.name == "FileStore" {
				reopened, err := NewFileStore(tmpDir)
				if err != nil {
					t.Fatalf("reopen FileStore error = %v", err)
				}
				_, stReloaded, err := reopened.GetWorkflowRun(ctx, runID)
				if err != nil || stReloaded.Nodes["choose"].PendingInteraction == nil || stReloaded.Nodes["choose"].PendingInteraction.Title != "Select target environment" {
					t.Fatalf("FileStore reload lost PendingInteraction: err=%v node=%+v", err, stReloaded.Nodes["choose"])
				}
			}

			// Resume choose with user form selection; run should advance to gate and emit InteractionApprove.
			if err := eng.Resume(ctx, runID, ResumeRequest{
				NodeInputs: map[string]map[string]any{
					"choose": {"target_env": "prod"},
				},
			}); err != nil {
				t.Fatalf("Resume(choose) error = %v", err)
			}

			_, st2, _ := sc.store.GetWorkflowRun(ctx, runID)
			if st2.Nodes["choose"].PendingInteraction != nil {
				t.Fatalf("expected PendingInteraction cleared after choose resumed, got %+v", st2.Nodes["choose"].PendingInteraction)
			}
			if st2.Nodes["gate"].PendingInteraction == nil || st2.Nodes["gate"].PendingInteraction.Kind != InteractionApprove {
				t.Fatalf("expected InteractionApprove on gate, got %+v", st2.Nodes["gate"])
			}

			if err := eng.Resume(ctx, runID, ResumeRequest{NodeID: "gate", Approved: true}); err != nil {
				t.Fatalf("Resume(gate) error = %v", err)
			}

			_, st3, _ := sc.store.GetWorkflowRun(ctx, runID)
			if st3.Status != StatusSucceeded || st3.Nodes["gate"].PendingInteraction != nil {
				t.Fatalf("expected succeeded and cleared interaction on gate, got status=%q node=%+v", st3.Status, st3.Nodes["gate"])
			}

			var interactions int
			for len(evCh) > 0 {
				ev := <-evCh
				if ev.Type == EventInteraction {
					interactions++
				}
			}
			if interactions < 2 {
				t.Fatalf("expected at least 2 EventInteraction events, got %d", interactions)
			}
		})
	}
}

func TestEngine_EdgeTracesAndEvents(t *testing.T) {
	t.Parallel()

	g := NewGraph().
		AddNode(&Node{ID: "check", Attributes: map[string]string{"action": "check"}}).
		AddNode(&Node{ID: "fast", Attributes: map[string]string{"action": "noop"}}).
		AddNode(&Node{ID: "slow", Attributes: map[string]string{"action": "noop"}}).
		AddEdge(&Edge{From: "check", To: "fast", Condition: `outputs.score >= 80`}).
		AddEdge(&Edge{From: "check", To: "slow", Condition: `default`})

	store := NewMemoryStore()
	eng := NewEngine(store)
	eng.RegisterAction("check", ActionFunc(func(_ *ActionContext) (map[string]any, error) {
		return map[string]any{"score": 95}, nil
	}))
	eng.RegisterAction("noop", ActionFunc(func(_ *ActionContext) (map[string]any, error) {
		return map[string]any{"ok": true}, nil
	}))

	ctx := context.Background()
	runID := "edge-trace-run"
	_ = store.CreateWorkflowRun(ctx, &WorkflowRunMeta{ID: runID, WorkflowID: "wf-edge", Graph: g}, nil)

	evCh, unsub := eng.Subscribe(runID, 64)
	defer unsub()

	if err := eng.Execute(ctx, runID); err != nil {
		t.Fatalf("Execute error = %v", err)
	}

	_, st, err := store.GetWorkflowRun(ctx, runID)
	if err != nil {
		t.Fatalf("GetWorkflowRun error = %v", err)
	}
	if len(st.EdgeTraces) != 2 {
		t.Fatalf("expected 2 EdgeTraces persisted, got %d (%+v)", len(st.EdgeTraces), st.EdgeTraces)
	}

	seen := map[string]bool{}
	for _, tr := range st.EdgeTraces {
		seen[tr.From+"->"+tr.To] = tr.Taken
	}
	if !seen["check->fast"] || seen["check->slow"] {
		t.Fatalf("unexpected EdgeTraces taken flags: %+v", seen)
	}

	var edgeEvents int
	for len(evCh) > 0 {
		ev := <-evCh
		if ev.Type == EventEdgeTaken {
			edgeEvents++
		}
	}
	if edgeEvents != 2 {
		t.Fatalf("expected 2 EventEdgeTaken events emitted, got %d", edgeEvents)
	}
}

func TestDefaultAgentAction_StreamingChunksAndFallback(t *testing.T) {
	t.Parallel()

	t.Run("emits node_chunk deltas from Stream", func(t *testing.T) {
		t.Parallel()

		emitter := NewEventEmitter()
		ch, unsub := emitter.Subscribe("stream-run", 16)
		defer unsub()

		model := &streamingMockChatModel{
			streamFn: func(_ context.Context, _ []*schema.Message, _ ...schema.Option) (*schema.StreamReader[*schema.Message], error) {
				return schema.StreamReaderFromArray([]*schema.Message{
					{Role: schema.Assistant, ReasoningContent: "thinking..."},
					{Role: schema.Assistant, Content: "Hello "},
					{
						Role:    schema.Assistant,
						Content: "World",
						ResponseMeta: &schema.ResponseMeta{
							Usage: &schema.TokenUsage{TotalTokens: 42},
						},
					},
				}), nil
			},
		}

		act := &DefaultAgentAction{}
		out, err := act.Execute(&ActionContext{
			Context:   context.Background(),
			RunID:     "stream-run",
			Node:      &Node{ID: "writer", Label: "Writer", Type: NodeTypeAgent, Attributes: map[string]string{"prompt": "hi"}},
			ChatModel: model,
			Emitter:   emitter,
		})
		if err != nil {
			t.Fatalf("Execute error = %v", err)
		}
		if out["response"] != "Hello World" || out["reasoning"] != "thinking..." || out["tokens"] != 42 {
			t.Fatalf("unexpected streamed outputs: %+v", out)
		}

		var deltas []string
		var reasoning []string
		for len(ch) > 0 {
			ev := <-ch
			if ev.Type == EventNodeChunk {
				if d, ok := ev.Data["delta"].(string); ok && d != "" {
					deltas = append(deltas, d)
				}
				if r, ok := ev.Data["reasoning_delta"].(string); ok && r != "" {
					reasoning = append(reasoning, r)
				}
			}
		}
		if strings.Join(deltas, "") != "Hello World" || strings.Join(reasoning, "") != "thinking..." {
			t.Fatalf("unexpected chunks: deltas=%v reasoning=%v", deltas, reasoning)
		}
	})

	t.Run("falls back to Generate when Stream returns error", func(t *testing.T) {
		t.Parallel()

		model := &streamingMockChatModel{
			streamFn: func(_ context.Context, _ []*schema.Message, _ ...schema.Option) (*schema.StreamReader[*schema.Message], error) {
				return nil, errors.New("streaming unavailable")
			},
			generateFn: func(_ context.Context, _ []*schema.Message, _ ...schema.Option) (*schema.Message, error) {
				return &schema.Message{Role: schema.Assistant, Content: "fallback answer"}, nil
			},
		}

		act := &DefaultAgentAction{}
		out, err := act.Execute(&ActionContext{
			Context:   context.Background(),
			RunID:     "fallback-run",
			Node:      &Node{ID: "writer", Label: "Writer", Type: NodeTypeAgent, Attributes: map[string]string{"prompt": "hi"}},
			ChatModel: model,
		})
		if err != nil {
			t.Fatalf("Execute fallback error = %v", err)
		}
		if out["response"] != "fallback answer" {
			t.Fatalf("expected fallback answer, got %+v", out)
		}
	})
}

func TestEventEmitter_BoundedHistoryAndReplayConcurrency(t *testing.T) {
	t.Parallel()

	em := NewEventEmitterWithHistory(5)
	for i := 1; i <= 8; i++ {
		em.Emit(WorkflowEvent{
			RunID:   "run-replay",
			Type:    EventLog,
			Message: fmt.Sprintf("msg-%d", i),
		})
	}

	hist := em.History("run-replay", 0)
	if len(hist) != 5 || hist[0].Seq != 4 || hist[4].Seq != 8 {
		t.Fatalf("expected ring of last 5 events (seq 4..8), got %+v", hist)
	}

	ch, unsub := em.SubscribeWithReplay("run-replay", 6, 4)
	defer unsub()

	em.Emit(WorkflowEvent{RunID: "run-replay", Type: EventLog, Message: "msg-9"})

	var got []uint64
	for i := 0; i < 3; i++ {
		ev := <-ch
		got = append(got, ev.Seq)
	}
	if len(got) != 3 || got[0] != 7 || got[1] != 8 || got[2] != 9 {
		t.Fatalf("expected continuous replay+live seq [7 8 9], got %v", got)
	}

	// Concurrent emits and replays must remain race-free.
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				em.Emit(WorkflowEvent{RunID: "conc", Type: EventLog, Message: fmt.Sprintf("%d-%d", id, j)})
			}
			_, u := em.SubscribeWithReplay("conc", 0, 8)
			u()
		}(g)
	}
	wg.Wait()
}
