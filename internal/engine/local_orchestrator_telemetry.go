package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/qtopie/domour/ark/schema"
	domourtelem "github.com/qtopie/domour/ark/telemetry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const domourAgentTracerName = "domour.agent"

type turnTrajectoryTracker struct {
	rootSpan    trace.Span
	tr          *domourtelem.AgentTrajectory
	loopCount   int
	hitMaxLoops bool
}

func lastUserMessageContent(msgs []*schema.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i] != nil && msgs[i].Role == schema.User {
			return msgs[i].Content
		}
	}
	return ""
}

func startTurnTrajectory(ctx context.Context, workflowID string, input AgentWorkflowInput) (context.Context, *turnTrajectoryTracker) {
	tracer := otel.Tracer(domourAgentTracerName)
	spanCtx, rootSpan := tracer.Start(ctx, "invoke_agent",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String("gen_ai.operation.name", "invoke_agent"),
			attribute.String("gen_ai.agent.name", "domour"),
			attribute.String("gen_ai.conversation.id", input.SessionID),
			attribute.String("domour.workflow.id", workflowID),
			attribute.String("domour.stage", input.Stage),
		),
	)

	now := time.Now()
	traceID := ""
	if sc := rootSpan.SpanContext(); sc.IsValid() {
		traceID = sc.TraceID().String()
	}

	userInput := lastUserMessageContent(input.Messages)
	tr := &domourtelem.AgentTrajectory{
		ID:            fmt.Sprintf("tr-%s-%d", workflowID, now.UnixNano()),
		TraceID:       traceID,
		SessionID:     input.SessionID,
		TurnID:        workflowID,
		AgentName:     "domour",
		TriggerSource: input.Stage,
		Provider:      input.Provider,
		Model:         input.Model,
		Stage:         input.Stage,
		UserInput:     userInput,
		UserInputLen:  len(userInput),
		StartedAt:     now,
	}

	return spanCtx, &turnTrajectoryTracker{
		rootSpan: rootSpan,
		tr:       tr,
	}
}

func (t *turnTrajectoryTracker) startChatSpan(ctx context.Context, provider, model string) (context.Context, trace.Span, time.Time) {
	tracer := otel.Tracer(domourAgentTracerName)
	spanName := "chat"
	if model != "" {
		spanName = "chat " + model
	}
	attrs := []attribute.KeyValue{
		attribute.String("gen_ai.operation.name", "chat"),
	}
	if provider != "" {
		attrs = append(attrs, attribute.String("gen_ai.system", provider))
	}
	if model != "" {
		attrs = append(attrs, attribute.String("gen_ai.request.model", model))
	}
	chatCtx, span := tracer.Start(ctx, spanName,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attrs...),
	)
	return chatCtx, span, time.Now()
}

func (t *turnTrajectoryTracker) endChatSpan(span trace.Span, iteration int, provider, model string, start time.Time, resp *schema.Message, err error) {
	durMs := time.Since(start).Milliseconds()
	if t.tr.Provider == "" && provider != "" {
		t.tr.Provider = provider
	}
	if t.tr.Model == "" && model != "" {
		t.tr.Model = model
	}

	var inTok, outTok int64
	var finishReason string
	var output string
	if resp != nil {
		output = resp.Content
		if resp.ResponseMeta != nil {
			finishReason = resp.ResponseMeta.FinishReason
			if resp.ResponseMeta.Usage != nil {
				inTok = int64(resp.ResponseMeta.Usage.PromptTokens)
				outTok = int64(resp.ResponseMeta.Usage.CompletionTokens)
			}
		}
	}

	var attrs []attribute.KeyValue
	if inTok > 0 {
		attrs = append(attrs, attribute.Int64("gen_ai.usage.input_tokens", inTok))
	}
	if outTok > 0 {
		attrs = append(attrs, attribute.Int64("gen_ai.usage.output_tokens", outTok))
	}
	if finishReason != "" {
		attrs = append(attrs, attribute.StringSlice("gen_ai.response.finish_reasons", []string{finishReason}))
	}
	if len(attrs) > 0 {
		span.SetAttributes(attrs...)
	}
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}

	spanID := ""
	if sc := span.SpanContext(); sc.IsValid() {
		spanID = sc.SpanID().String()
	}
	span.End()

	step := domourtelem.TrajectoryStep{
		Index:        len(t.tr.Steps),
		Iteration:    iteration,
		Kind:         domourtelem.StepKindLLMChat,
		SpanID:       spanID,
		Model:        model,
		Output:       output,
		InputTokens:  inTok,
		OutputTokens: outTok,
		FinishReason: finishReason,
		DurationMs:   durMs,
		Timestamp:    start,
	}
	if err != nil {
		step.Error = err.Error()
	}
	t.tr.Steps = append(t.tr.Steps, step)
	t.tr.Metrics.TotalInputTokens += inTok
	t.tr.Metrics.TotalOutputTokens += outTok
}

func (t *turnTrajectoryTracker) startToolSpan(ctx context.Context, toolName, toolCallID string) (context.Context, trace.Span, time.Time) {
	tracer := otel.Tracer(domourAgentTracerName)
	spanName := "execute_tool"
	if toolName != "" {
		spanName = "execute_tool " + toolName
	}
	toolCtx, span := tracer.Start(ctx, spanName,
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String("gen_ai.operation.name", "execute_tool"),
			attribute.String("gen_ai.tool.name", toolName),
			attribute.String("gen_ai.tool.call.id", toolCallID),
		),
	)
	return toolCtx, span, time.Now()
}

func (t *turnTrajectoryTracker) endToolSpan(span trace.Span, iteration int, toolName, toolCallID, args, obs string, start time.Time, err error, isWatchdog bool) {
	durMs := time.Since(start).Milliseconds()
	if isWatchdog {
		span.AddEvent("domour.watchdog.Intervene", trace.WithAttributes(
			attribute.String("gen_ai.tool.name", toolName),
		))
	}
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}

	spanID := ""
	if sc := span.SpanContext(); sc.IsValid() {
		spanID = sc.SpanID().String()
	}
	span.End()

	step := domourtelem.TrajectoryStep{
		Index:      len(t.tr.Steps),
		Iteration:  iteration,
		Kind:       domourtelem.StepKindToolCall,
		SpanID:     spanID,
		ToolName:   toolName,
		ToolCallID: toolCallID,
		Input:      args,
		Output:     obs,
		DurationMs: durMs,
		Timestamp:  start,
	}
	if err != nil {
		step.Error = err.Error()
		t.tr.Metrics.ToolErrorCount++
	}
	t.tr.Metrics.ToolCallCount++
	t.tr.Steps = append(t.tr.Steps, step)

	if isWatchdog {
		t.tr.Metrics.WatchdogCount++
		t.tr.Steps = append(t.tr.Steps, domourtelem.TrajectoryStep{
			Index:      len(t.tr.Steps),
			Iteration:  iteration,
			Kind:       domourtelem.StepKindWatchdog,
			SpanID:     spanID,
			ToolName:   toolName,
			ToolCallID: toolCallID,
			Output:     obs,
			DurationMs: durMs,
			Timestamp:  time.Now(),
		})
	}
}

func (t *turnTrajectoryTracker) finish(ctx context.Context, res *schema.Message, err error, recorder func(context.Context, *domourtelem.AgentTrajectory)) {
	now := time.Now()
	t.tr.CompletedAt = now
	t.tr.DurationMs = now.Sub(t.tr.StartedAt).Milliseconds()
	t.tr.LoopCount = t.loopCount

	if res != nil {
		t.tr.FinalOutput = res.Content
		t.tr.FinalOutputLen = len(res.Content)
	}

	switch {
	case errors.Is(err, context.Canceled):
		t.tr.ExitReason = domourtelem.ExitReasonCancelled
	case errors.Is(err, context.DeadlineExceeded):
		t.tr.ExitReason = domourtelem.ExitReasonTimeout
	case t.hitMaxLoops:
		t.tr.ExitReason = domourtelem.ExitReasonMaxLoops
	case err != nil:
		t.tr.ExitReason = domourtelem.ExitReasonError
	default:
		t.tr.ExitReason = domourtelem.ExitReasonCompleted
	}

	t.rootSpan.SetAttributes(
		attribute.Int("domour.loop.count", t.tr.LoopCount),
		attribute.String("domour.exit.reason", string(t.tr.ExitReason)),
		attribute.Int64("gen_ai.usage.input_tokens", t.tr.Metrics.TotalInputTokens),
		attribute.Int64("gen_ai.usage.output_tokens", t.tr.Metrics.TotalOutputTokens),
	)
	if err != nil {
		t.rootSpan.RecordError(err)
		t.rootSpan.SetStatus(codes.Error, err.Error())
	}
	t.rootSpan.End()

	if recorder != nil {
		recorder(ctx, t.tr)
	}
}
