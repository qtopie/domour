package engine

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qtopie/domour/ark/schema"
	domourtelem "github.com/qtopie/domour/ark/telemetry"
	"github.com/qtopie/domour/internal/bionic/tool"
	"github.com/qtopie/domour/internal/cognitor/proxy"
	"github.com/qtopie/domour/internal/infra/eventbus/local"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func spanAttrString(attrs []attribute.KeyValue, key string) (string, bool) {
	for _, kv := range attrs {
		if string(kv.Key) == key {
			return kv.Value.AsString(), true
		}
	}
	return "", false
}

func spanAttrInt64(attrs []attribute.KeyValue, key string) (int64, bool) {
	for _, kv := range attrs {
		if string(kv.Key) == key {
			return kv.Value.AsInt64(), true
		}
	}
	return 0, false
}

// SPEC-AGENT-TELEM-002: Verify LocalOrchestrator emits standard OTel gen_ai.* span tree
// (invoke_agent -> chat -> execute_tool) and reports a structured AgentTrajectory on both
// normal completion and cancellation.
func TestLocalOrchestrator_GenAITelemetryAndTrajectory(t *testing.T) {
	spanRecorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spanRecorder))
	prevTP := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prevTP)
	}()

	// --- Case 1: Normal 2-loop ReAct (LLM -> execute_tool -> LLM final answer) ---
	var mu sync.Mutex
	var recorded []*domourtelem.AgentTrajectory

	model := &watchdogMockChatModel{
		respondFunc: func(turn int, in []*schema.Message) *schema.Message {
			if turn == 0 {
				return &schema.Message{
					Role: schema.Assistant,
					ToolCalls: []schema.ToolCall{{
						ID:       "call-w1",
						Function: schema.FunctionCall{Name: "weather_get", Arguments: `{"city":"Shanghai"}`},
					}},
					ResponseMeta: &schema.ResponseMeta{
						FinishReason: "tool_calls",
						Usage: &schema.TokenUsage{
							PromptTokens:     120,
							CompletionTokens: 35,
							TotalTokens:      155,
						},
					},
				}
			}
			return &schema.Message{
				Role:    schema.Assistant,
				Content: "Shanghai is 22C and sunny.",
				ResponseMeta: &schema.ResponseMeta{
					FinishReason: "stop",
					Usage: &schema.TokenUsage{
						PromptTokens:     180,
						CompletionTokens: 20,
						TotalTokens:      200,
					},
				},
			}
		},
	}

	exec := &watchdogMockExecutor{
		fn: func(ctx context.Context, cmd tool.Command) (tool.Result, error) {
			return tool.Result{
				CommandID:   cmd.ID,
				Observation: `{"temp_c":22,"condition":"sunny"}`,
				Done:        true,
			}, nil
		},
	}

	orch := NewLocalOrchestrator(
		&watchdogMockCognitor{client: proxy.NewTestClient("google", "gemini-2.5-flash", model)},
		exec,
		local.NewEventBus(),
	)
	orch.SetTrajectoryRecorder(func(ctx context.Context, tr *domourtelem.AgentTrajectory) {
		mu.Lock()
		recorded = append(recorded, tr)
		mu.Unlock()
	})

	wfID, err := orch.StartWorkflow(context.Background(), "wf-telem-1", AgentWorkflowInput{
		SessionID: "sess-telem-1",
		Provider:  "google",
		Model:     "gemini-2.5-flash",
		Stage:     "chat",
		Reasoning: "react",
		Messages:  []*schema.Message{{Role: schema.User, Content: "What is the weather in Shanghai?"}},
	})
	if err != nil {
		t.Fatalf("StartWorkflow failed: %v", err)
	}
	st, err := orch.WaitForWorkflow(context.Background(), wfID)
	if err != nil {
		t.Fatalf("WaitForWorkflow failed: %v", err)
	}
	if st == nil || st.Result == nil || !strings.Contains(st.Result.Content, "22C") {
		t.Fatalf("unexpected workflow result: %+v", st)
	}

	// Inspect emitted OTel spans
	spans := spanRecorder.Ended()
	var rootSpan sdktrace.ReadOnlySpan
	var chatSpans []sdktrace.ReadOnlySpan
	var toolSpans []sdktrace.ReadOnlySpan

	for _, sp := range spans {
		op, _ := spanAttrString(sp.Attributes(), "gen_ai.operation.name")
		switch op {
		case "invoke_agent":
			rootSpan = sp
		case "chat":
			chatSpans = append(chatSpans, sp)
		case "execute_tool":
			toolSpans = append(toolSpans, sp)
		}
	}

	if rootSpan == nil {
		t.Fatalf("expected invoke_agent root span, got %d spans", len(spans))
	}
	if got, _ := spanAttrString(rootSpan.Attributes(), "gen_ai.conversation.id"); got != "sess-telem-1" {
		t.Errorf("invoke_agent gen_ai.conversation.id = %q, want sess-telem-1", got)
	}
	if got, _ := spanAttrString(rootSpan.Attributes(), "domour.exit.reason"); got != string(domourtelem.ExitReasonCompleted) {
		t.Errorf("invoke_agent domour.exit.reason = %q, want completed", got)
	}
	if got, _ := spanAttrInt64(rootSpan.Attributes(), "domour.loop.count"); got != 2 {
		t.Errorf("invoke_agent domour.loop.count = %d, want 2", got)
	}

	if len(chatSpans) != 2 {
		t.Fatalf("expected 2 chat spans, got %d", len(chatSpans))
	}
	rootTraceID := rootSpan.SpanContext().TraceID()
	for i, cs := range chatSpans {
		if cs.SpanContext().TraceID() != rootTraceID {
			t.Errorf("chat span[%d] trace_id mismatch: %s != %s", i, cs.SpanContext().TraceID(), rootTraceID)
		}
		if got, _ := spanAttrString(cs.Attributes(), "gen_ai.request.model"); got != "gemini-2.5-flash" {
			t.Errorf("chat span[%d] gen_ai.request.model = %q, want gemini-2.5-flash", i, got)
		}
	}
	if inTok, ok := spanAttrInt64(chatSpans[0].Attributes(), "gen_ai.usage.input_tokens"); !ok || inTok != 120 {
		t.Errorf("chat span[0] gen_ai.usage.input_tokens = %d (ok=%v), want 120", inTok, ok)
	}
	if outTok, ok := spanAttrInt64(chatSpans[0].Attributes(), "gen_ai.usage.output_tokens"); !ok || outTok != 35 {
		t.Errorf("chat span[0] gen_ai.usage.output_tokens = %d (ok=%v), want 35", outTok, ok)
	}

	if len(toolSpans) != 1 {
		t.Fatalf("expected 1 execute_tool span, got %d", len(toolSpans))
	}
	if toolSpans[0].SpanContext().TraceID() != rootTraceID {
		t.Errorf("execute_tool span trace_id mismatch")
	}
	if got, _ := spanAttrString(toolSpans[0].Attributes(), "gen_ai.tool.name"); got != "weather_get" {
		t.Errorf("execute_tool gen_ai.tool.name = %q, want weather_get", got)
	}
	if got, _ := spanAttrString(toolSpans[0].Attributes(), "gen_ai.tool.call.id"); got != "call-w1" {
		t.Errorf("execute_tool gen_ai.tool.call.id = %q, want call-w1", got)
	}

	// Inspect structured trajectory callback
	mu.Lock()
	defer mu.Unlock()
	if len(recorded) != 1 {
		t.Fatalf("expected 1 recorded trajectory, got %d", len(recorded))
	}
	tr := recorded[0]
	if tr.TraceID != rootTraceID.String() {
		t.Errorf("trajectory.TraceID = %q, want %q", tr.TraceID, rootTraceID.String())
	}
	if tr.SessionID != "sess-telem-1" || tr.ExitReason != domourtelem.ExitReasonCompleted || tr.LoopCount != 2 {
		t.Errorf("unexpected trajectory summary: session=%q exit=%q loops=%d", tr.SessionID, tr.ExitReason, tr.LoopCount)
	}
	if tr.Metrics.TotalInputTokens != 300 || tr.Metrics.TotalOutputTokens != 55 {
		t.Errorf("unexpected token metrics: in=%d out=%d (want 300, 55)", tr.Metrics.TotalInputTokens, tr.Metrics.TotalOutputTokens)
	}
	if len(tr.Steps) < 3 {
		t.Fatalf("expected at least 3 trajectory steps (llm_chat, tool_call, llm_chat), got %d", len(tr.Steps))
	}
	if tr.Steps[0].Kind != domourtelem.StepKindLLMChat || tr.Steps[1].Kind != domourtelem.StepKindToolCall || tr.Steps[2].Kind != domourtelem.StepKindLLMChat {
		t.Errorf("unexpected step order: [%s, %s, %s]", tr.Steps[0].Kind, tr.Steps[1].Kind, tr.Steps[2].Kind)
	}

	// --- Case 2: Cancelled workflow still records trajectory with ExitReasonCancelled ---
	cancelStarted := make(chan struct{})
	cancelModel := &watchdogMockChatModel{
		respondFunc: func(turn int, in []*schema.Message) *schema.Message {
			return &schema.Message{
				Role: schema.Assistant,
				ToolCalls: []schema.ToolCall{{
					ID:       "call-slow",
					Function: schema.FunctionCall{Name: "slow_tool", Arguments: `{}`},
				}},
			}
		},
	}
	cancelExec := &watchdogMockExecutor{
		fn: func(ctx context.Context, cmd tool.Command) (tool.Result, error) {
			close(cancelStarted)
			<-ctx.Done()
			return tool.Result{}, ctx.Err()
		},
	}
	orch2 := NewLocalOrchestrator(
		&watchdogMockCognitor{client: proxy.NewTestClient("google", "gemini-2.5-flash", cancelModel)},
		cancelExec,
		local.NewEventBus(),
	)
	var cancelTr *domourtelem.AgentTrajectory
	var cancelMu sync.Mutex
	orch2.SetTrajectoryRecorder(func(ctx context.Context, tr *domourtelem.AgentTrajectory) {
		cancelMu.Lock()
		cancelTr = tr
		cancelMu.Unlock()
	})

	wfID2, err := orch2.StartWorkflow(context.Background(), "wf-telem-cancel", AgentWorkflowInput{
		SessionID: "sess-telem-2",
		Provider:  "google",
		Model:     "gemini-2.5-flash",
		Stage:     "chat",
		Reasoning: "react",
		Messages:  []*schema.Message{{Role: schema.User, Content: "Run slow task"}},
	})
	if err != nil {
		t.Fatalf("StartWorkflow(cancel) failed: %v", err)
	}
	select {
	case <-cancelStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slow_tool to start")
	}
	_ = orch2.CancelWorkflow(wfID2)
	_, _ = orch2.WaitForWorkflow(context.Background(), wfID2)

	cancelMu.Lock()
	defer cancelMu.Unlock()
	if cancelTr == nil {
		t.Fatal("expected trajectory callback to fire even on workflow cancellation")
	}
	if cancelTr.ExitReason != domourtelem.ExitReasonCancelled {
		t.Errorf("cancelled trajectory ExitReason = %q, want cancelled", cancelTr.ExitReason)
	}
}
