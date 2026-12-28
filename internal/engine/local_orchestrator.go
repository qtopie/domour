package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/qtopie/domour/ark/schema"
	"github.com/qtopie/domour/ark/spi/cognition"
	"github.com/qtopie/domour/ark/spi/security"
	domourtelem "github.com/qtopie/domour/ark/telemetry"
	"github.com/qtopie/domour/internal/app/assistant/shared"
	"github.com/qtopie/domour/internal/bionic/tool"
	"github.com/qtopie/domour/internal/cognitor/proxy"
	"github.com/qtopie/domour/internal/config"
	"github.com/qtopie/domour/internal/infra/eventbus"
	providerruntime "github.com/qtopie/domour/internal/infra/llm/runtime"
)

const (
	// MaxToolObservationRunes caps single-tool observation size injected into LLM messages.
	MaxToolObservationRunes = 12000
	toolObsHeadRunes        = 8000
	toolObsTailRunes        = 3000
)

// BoundToolObservation truncates oversized tool outputs while preserving head and tail context.
func BoundToolObservation(observation string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = MaxToolObservationRunes
	}
	runes := []rune(observation)
	if len(runes) <= maxRunes {
		return observation
	}
	headLen := (maxRunes * 2) / 3
	tailLen := maxRunes - headLen
	if maxRunes == MaxToolObservationRunes {
		headLen = toolObsHeadRunes
		tailLen = toolObsTailRunes
	}
	omitted := len(runes) - headLen - tailLen
	marker := fmt.Sprintf("\n\n...[truncated %d chars to preserve context window]...\n\n", omitted)
	return string(runes[:headLen]) + marker + string(runes[len(runes)-tailLen:])
}

var orchLog = slog.Default().With(slog.String("component", "LocalOrchestrator"))

// LocalOrchestrator implements the AgentOrchestrator interface locally in memory.
type LocalOrchestrator struct {
	cognitor           CognitorClient
	executor           ExecutorClient
	eb                 eventbus.EventBus
	mu                 sync.RWMutex
	states             map[string]*WorkflowState
	doneChan           map[string]chan struct{}
	cancels            map[string]context.CancelFunc
	policies           map[cognition.ExecutionMode]cognition.ModeExecutionPolicy
	episodeRecorder    func(ctx context.Context, ep cognition.Episode)
	trajectoryRecorder func(ctx context.Context, tr *domourtelem.AgentTrajectory)
}

// NewLocalOrchestrator creates a new local in-process orchestrator.
func NewLocalOrchestrator(cognitor CognitorClient, executor ExecutorClient, eb eventbus.EventBus) *LocalOrchestrator {
	return &LocalOrchestrator{
		cognitor: cognitor,
		executor: executor,
		eb:       eb,
		states:   make(map[string]*WorkflowState),
		doneChan: make(map[string]chan struct{}),
		cancels:  make(map[string]context.CancelFunc),
		policies: make(map[cognition.ExecutionMode]cognition.ModeExecutionPolicy),
	}
}

// SetExecutionPolicies configures runtime mode execution policies (overridable by config/request).
func (o *LocalOrchestrator) SetExecutionPolicies(policies map[cognition.ExecutionMode]cognition.ModeExecutionPolicy) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.policies = make(map[cognition.ExecutionMode]cognition.ModeExecutionPolicy, len(policies))
	for k, v := range policies {
		o.policies[k] = v
	}
}

// SetEpisodeRecorder registers an optional callback for recording tool self-correction episodes.
func (o *LocalOrchestrator) SetEpisodeRecorder(fn func(ctx context.Context, ep cognition.Episode)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.episodeRecorder = fn
}

// SetTrajectoryRecorder registers an optional callback for recording structured AgentTrajectory records.
func (o *LocalOrchestrator) SetTrajectoryRecorder(fn func(ctx context.Context, tr *domourtelem.AgentTrajectory)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.trajectoryRecorder = fn
}

func enrichPrivacyContextWithClient(ctx context.Context, cl *proxy.Client) context.Context {
	if cl == nil {
		return ctx
	}
	pc, _ := security.PrivacyContextFromContext(ctx)
	pc.ModelClearance = cl.ClearanceLevel()
	pc.Provider = cl.Provider()
	pc.Model = cl.Model()
	pc.Locality = cl.LocalityZone()
	return security.WithPrivacyContext(ctx, pc)
}

func (o *LocalOrchestrator) effectivePolicy(stage string, reqOverride *cognition.ModeExecutionPolicy, toolTimeoutSec float64) cognition.ModeExecutionPolicy {
	o.mu.RLock()
	rtPolicies := make(map[cognition.ExecutionMode]cognition.ModeExecutionPolicy, len(o.policies))
	for k, v := range o.policies {
		rtPolicies[k] = v
	}
	o.mu.RUnlock()
	cfg, _ := config.LoadDomourConfig()
	return ResolveModeExecutionPolicy(stage, reqOverride, cfg.ExecutionPolicies, rtPolicies, toolTimeoutSec)
}

// CancelWorkflow cancels a running workflow and propagates cancellation to active tool executions.
func (o *LocalOrchestrator) CancelWorkflow(workflowID string) error {
	o.mu.RLock()
	cancel, ok := o.cancels[workflowID]
	o.mu.RUnlock()
	if ok && cancel != nil {
		cancel()
	}
	return nil
}

func (o *LocalOrchestrator) EventBus() eventbus.EventBus {
	return o.eb
}

// StartWorkflow starts a local workflow instance running the specified reasoning strategy.
func (o *LocalOrchestrator) StartWorkflow(ctx context.Context, workflowID string, input any) (string, error) {
	wfInput, ok := input.(AgentWorkflowInput)
	if !ok {
		wfInputPtr, okPtr := input.(*AgentWorkflowInput)
		if !okPtr {
			return "", fmt.Errorf("invalid workflow input type: %T", input)
		}
		wfInput = *wfInputPtr
	}

	orchLog.Info("StartWorkflow",
		"workflow_id", workflowID,
		"provider", wfInput.Provider,
		"model", wfInput.Model,
		"stage", wfInput.Stage,
		"reasoning", wfInput.Reasoning,
		"message_count", len(wfInput.Messages),
	)

	o.mu.Lock()
	o.states[workflowID] = &WorkflowState{Status: "running"}
	done := make(chan struct{})
	o.doneChan[workflowID] = done
	o.mu.Unlock()

	rmeta := providerruntime.RequestMetadataFromContext(ctx)
	if rmeta.SessionID == "" && wfInput.SessionID != "" {
		rmeta.SessionID = wfInput.SessionID
	}
	if rmeta.Workspace == "" && wfInput.Workspace != "" {
		rmeta.Workspace = strings.TrimSpace(wfInput.Workspace)
	}
	if wfInput.Workspace == "" && rmeta.Workspace != "" {
		wfInput.Workspace = strings.TrimSpace(rmeta.Workspace)
	}
	wfBase := providerruntime.WithRequestMetadata(context.WithoutCancel(ctx), rmeta)
	policy := o.effectivePolicy(wfInput.Stage, wfInput.Policy, 0)
	var wfCtx context.Context
	var wfCancel context.CancelFunc
	if policy.WorkflowTimeout > 0 {
		wfCtx, wfCancel = context.WithTimeout(wfBase, policy.WorkflowTimeout)
	} else {
		wfCtx, wfCancel = context.WithCancel(wfBase)
	}
	o.mu.Lock()
	o.cancels[workflowID] = wfCancel
	o.mu.Unlock()

	go func() {
		defer func() {
			wfCancel()
			o.mu.Lock()
			delete(o.cancels, workflowID)
			o.mu.Unlock()
			close(done)
		}()
		res, err := o.runReasoningLoop(wfCtx, workflowID, wfInput)

		o.mu.Lock()
		state := o.states[workflowID]
		if err != nil {
			state.Status = "failed"
			state.Err = err
			orchLog.Error("Workflow failed", "workflow_id", workflowID, "error", err)
		} else {
			state.Status = "completed"
			state.Result = res
			orchLog.Info("Workflow completed", "workflow_id", workflowID)
		}
		o.mu.Unlock()

		var event shared.MotorStreamEvent
		if err != nil {
			event = shared.MotorStreamEvent{
				Stage: wfInput.Stage,
				Done:  true,
				Err:   err,
			}
		} else {
			event = shared.MotorStreamEvent{
				Stage: wfInput.Stage,
				Done:  true,
			}
		}
		eventData, _ := json.Marshal(event)
		_ = o.eb.Publish(context.Background(), fmt.Sprintf("agent/workflow/%s/stream", workflowID), eventData)
	}()

	return workflowID, nil
}

// GetWorkflowStatus retrieves the status and result of a local workflow.
func (o *LocalOrchestrator) GetWorkflowStatus(ctx context.Context, workflowID string) (*WorkflowState, error) {
	o.mu.RLock()
	state, ok := o.states[workflowID]
	o.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("workflow %s not found", workflowID)
	}

	return state, nil
}

// WaitForWorkflow blocks until the specified local workflow completes.
func (o *LocalOrchestrator) WaitForWorkflow(ctx context.Context, workflowID string) (*WorkflowState, error) {
	o.mu.RLock()
	done, ok := o.doneChan[workflowID]
	o.mu.RUnlock()

	if ok && done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return o.GetWorkflowStatus(ctx, workflowID)
}

// runReasoningLoop dispatches workflow execution to the configured reasoning strategy.
func (o *LocalOrchestrator) runReasoningLoop(ctx context.Context, workflowID string, input AgentWorkflowInput) (res *schema.Message, err error) {
	spanCtx, tracker := startTurnTrajectory(ctx, workflowID, input)
	defer func() {
		o.mu.RLock()
		rec := o.trajectoryRecorder
		o.mu.RUnlock()
		tracker.finish(spanCtx, res, err, rec)
	}()

	reasoningMode := strings.ToLower(strings.TrimSpace(input.Reasoning))
	if reqSens := security.NormalizeSensitivity(input.RequiredSensitivity); reqSens != "" {
		pc, _ := security.PrivacyContextFromContext(spanCtx)
		pc.RequiredLevel = security.MaxSensitivityLevel(pc.RequiredLevel, reqSens)
		if pc.Source == "" {
			pc.Source = "workflow"
		}
		spanCtx = security.WithPrivacyContext(spanCtx, pc)
	}
	switch reasoningMode {
	case "simple":
		return o.runSimpleLoop(spanCtx, workflowID, input, tracker)
	case "planner":
		return o.runPlannerLoop(spanCtx, workflowID, input, tracker)
	case "react", "":
		return o.runReActLoop(spanCtx, workflowID, input, tracker)
	default:
		orchLog.Info("runReasoningLoop: using default ReAct loop for reasoning mode", "mode", input.Reasoning)
		return o.runReActLoop(spanCtx, workflowID, input, tracker)
	}
}

// runSimpleLoop executes a single-turn reasoning strategy without multi-turn ReAct tool loops,
// while still streaming response chunks when StreamFinal is enabled.
func (o *LocalOrchestrator) runSimpleLoop(ctx context.Context, workflowID string, input AgentWorkflowInput, tracker *turnTrajectoryTracker) (*schema.Message, error) {
	if o.cognitor == nil {
		return nil, fmt.Errorf("cognitor client unavailable")
	}
	brainClient, err := o.cognitor.GetClientWithOverride(ctx, input.Stage, input.Provider, input.Model)
	if err != nil {
		return nil, fmt.Errorf("get brain client: %w", err)
	}
	ctx = enrichPrivacyContextWithClient(ctx, brainClient)
	if ready, readyErr := brainClient.IsReady(ctx); !ready || readyErr != nil {
		if readyErr != nil {
			return nil, readyErr
		}
		return nil, fmt.Errorf("provider %s is not ready", brainClient.Provider())
	}

	_ = brainClient.BindTools(nil)
	sr, err := brainClient.Chat.Stream(ctx, input.Messages)
	if err != nil {
		return nil, err
	}
	if sr == nil {
		return nil, fmt.Errorf("model client returned nil StreamReader")
	}
	defer sr.Close()

	yield := func(event shared.MotorStreamEvent) error {
		data, err := json.Marshal(event)
		if err != nil {
			return err
		}
		return o.eb.Publish(ctx, fmt.Sprintf("agent/workflow/%s/stream", workflowID), data)
	}

	var chunks []*schema.Message
	thinkParser := proxy.NewThinkTagParser()
	for {
		chunk, recvErr := sr.Recv()
		if recvErr == io.EOF {
			break
		}
		if recvErr != nil {
			return nil, recvErr
		}
		chunks = append(chunks, chunk)
		if input.StreamFinal && len(chunk.ToolCalls) == 0 {
			if chunk.ReasoningContent != "" {
				_ = yield(shared.MotorStreamEvent{
					Stage:   input.Stage,
					Type:    1,
					Content: chunk.ReasoningContent,
					Thinking: &shared.ThinkingDetail{
						Engine: brainClient.Provider(),
						Stage:  "thought",
					},
					Meta: map[string]string{"provider": brainClient.Provider(), "model": brainClient.Model()},
				})
			}
			if chunk.Content != "" {
				if err := thinkParser.Feed(chunk.Content, input.Stage, brainClient, yield); err != nil {
					return nil, err
				}
			}
		}
	}
	if input.StreamFinal {
		_ = thinkParser.Flush(input.Stage, brainClient, yield)
	}
	respMsg, err := schema.ConcatMessages(chunks)
	if err != nil {
		return nil, fmt.Errorf("concat message chunks: %w", err)
	}
	if len(respMsg.ToolCalls) > 0 {
		return o.runReActLoop(ctx, workflowID, input, tracker)
	}
	return respMsg, nil
}

// runPlannerLoop executes a two-stage Plan-and-Execute reasoning strategy:
// 1. Formulate a concise step-by-step tactical plan (emitting a "planning" thinking event).
// 2. Inject the tactical plan into the system instructions and execute runReActLoop with tools.
func (o *LocalOrchestrator) runPlannerLoop(ctx context.Context, workflowID string, input AgentWorkflowInput, tracker *turnTrajectoryTracker) (*schema.Message, error) {
	if o.cognitor == nil {
		return nil, fmt.Errorf("cognitor client unavailable")
	}
	brainClient, err := o.cognitor.GetClientWithOverride(ctx, input.Stage, input.Provider, input.Model)
	if err != nil {
		if errors.Is(err, security.ErrPrivacyClearanceDenied) {
			return nil, fmt.Errorf("get brain client: %w", err)
		}
		return o.runReActLoop(ctx, workflowID, input, tracker)
	}
	ctx = enrichPrivacyContextWithClient(ctx, brainClient)

	_ = brainClient.BindTools(nil)
	planMessages := make([]*schema.Message, 0, len(input.Messages)+1)
	planMessages = append(planMessages, input.Messages...)
	planMessages = append(planMessages, schema.SystemMessage(
		"Before executing tools or writing the final answer, output a concise numbered tactical execution plan (3-5 steps) for solving the user's request. Output ONLY the numbered plan steps.",
	))

	planMsg, planErr := brainClient.Chat.Generate(ctx, planMessages)
	if planErr == nil && planMsg != nil && strings.TrimSpace(planMsg.Content) != "" {
		planText := strings.TrimSpace(planMsg.Content)
		if input.StreamFinal {
			planEvent := shared.MotorStreamEvent{
				Stage:   input.Stage,
				Type:    1, // CHUNK_THINKING
				Content: planText + "\n",
				Thinking: &shared.ThinkingDetail{
					Engine: brainClient.Provider(),
					Stage:  "planning",
				},
				Meta: map[string]string{
					"provider":  brainClient.Provider(),
					"model":     brainClient.Model(),
					"reasoning": "planner",
				},
			}
			if data, mErr := json.Marshal(planEvent); mErr == nil {
				_ = o.eb.Publish(ctx, fmt.Sprintf("agent/workflow/%s/stream", workflowID), data)
			}
		}

		updatedMessages := make([]*schema.Message, len(input.Messages))
		copy(updatedMessages, input.Messages)
		planBlock := "[Execution Plan]\n" + planText
		if o.executor != nil && o.executor.ToolManager() != nil {
			if parsedSteps := parseNumberedPlanSteps(planText); len(parsedSteps) > 0 {
				o.executor.ToolManager().SetSteps(input.SessionID, parsedSteps)
				planBlock += "\nUpdate progress using update_steps as you complete each step."
			}
		}
		injected := false
		for i, msg := range updatedMessages {
			if msg.Role == schema.System {
				updatedMessages[i] = schema.SystemMessage(msg.Content + "\n\n" + planBlock)
				injected = true
				break
			}
		}
		if !injected {
			updatedMessages = append([]*schema.Message{
				schema.SystemMessage(planBlock),
			}, updatedMessages...)
		}
		input.Messages = updatedMessages
	}

	return o.runReActLoop(ctx, workflowID, input, tracker)
}

func parseNumberedPlanSteps(planText string) []tool.PlanStep {
	var steps []tool.PlanStep
	for _, rawLine := range strings.Split(planText, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		i := 0
		for i < len(line) && line[i] >= '0' && line[i] <= '9' {
			i++
		}
		if i == 0 || i >= len(line) || (line[i] != '.' && line[i] != ')') {
			continue
		}
		title := strings.TrimSpace(line[i+1:])
		if title == "" {
			continue
		}
		steps = append(steps, tool.PlanStep{
			Title:  title,
			Status: tool.PlanStepPending,
		})
		if len(steps) >= 12 {
			break
		}
	}
	return steps
}

// runReActLoop executes the standard Reasoning + Acting (ReAct) tool-calling loop.
func (o *LocalOrchestrator) runReActLoop(ctx context.Context, workflowID string, input AgentWorkflowInput, tracker *turnTrajectoryTracker) (*schema.Message, error) {
	orchLog.Info("runReActLoop: resolving brain client",
		"workflow_id", workflowID,
		"requested_provider", input.Provider,
		"requested_model", input.Model,
	)
	if o.cognitor == nil {
		return nil, fmt.Errorf("cognitor client unavailable")
	}
	brainClient, err := o.cognitor.GetClientWithOverride(ctx, input.Stage, input.Provider, input.Model)
	if err != nil {
		orchLog.Error("runReActLoop: failed to get brain client", "workflow_id", workflowID, "error", err)
		return nil, fmt.Errorf("get brain client: %w", err)
	}
	ctx = enrichPrivacyContextWithClient(ctx, brainClient)

	orchLog.Info("runReActLoop: brain client resolved",
		"workflow_id", workflowID,
		"resolved_provider", brainClient.Provider(),
		"resolved_model", brainClient.Model(),
		"base_url", brainClient.BaseURL(),
	)

	if ready, readyErr := brainClient.IsReady(ctx); !ready || readyErr != nil {
		if readyErr != nil {
			orchLog.Error("runReActLoop: brain client not ready", "workflow_id", workflowID, "error", readyErr, "provider", brainClient.Provider())
			return nil, readyErr
		}
		orchLog.Error("runReActLoop: brain client not ready", "workflow_id", workflowID, "provider", brainClient.Provider())
		return nil, fmt.Errorf("provider %s is not ready", brainClient.Provider())
	}
	orchLog.Info("runReActLoop: brain client ready, starting stream", "workflow_id", workflowID)

	yield := func(event shared.MotorStreamEvent) error {
		data, err := json.Marshal(event)
		if err != nil {
			return err
		}
		return o.eb.Publish(ctx, fmt.Sprintf("agent/workflow/%s/stream", workflowID), data)
	}

	messages := input.Messages

	profile := tool.ToolFilterProfile{
		Mode:       input.Stage,
		Role:       input.Meta["role"],
		TargetCore: input.Meta["target_core"],
	}
	var tools []tool.ToolInfo
	if o.executor != nil {
		if toolMgr := o.executor.ToolManager(); toolMgr != nil {
			tools = toolMgr.ListActiveToolsForProfile(ctx, profile)
		} else {
			tools, _ = o.executor.ListTools(ctx)
		}
	}
	toolMapping := make(map[string]string)
	bindActiveTools := func(activeTools []tool.ToolInfo) {
		if len(activeTools) > 0 && modelSupportsTools(brainClient.Provider(), brainClient.Model()) {
			for _, t := range activeTools {
				sanitized := tool.SanitizeToolName(t.Name)
				toolMapping[sanitized] = t.Name
			}
			toolSchemas := tool.GetToolSchemas(activeTools)
			if bindErr := brainClient.BindTools(toolSchemas); bindErr != nil {
				// Log/ignore bind errors
			}
		}
	}
	bindActiveTools(tools)

	const maxLoops = 25
	sameToolTimeouts := make(map[string]int)
	consecutiveToolErrors := 0
	breakerTriggered := false
	breakerReason := ""

	for loop := 0; loop < maxLoops; loop++ {
		tracker.loopCount = loop + 1
		if o.executor != nil {
			if toolMgr := o.executor.ToolManager(); toolMgr != nil {
				if activePrompt := toolMgr.ActiveSkillPromptForContext(ctx); activePrompt != "" {
					for i, msg := range messages {
						if msg.Role == schema.System {
							messages[i] = schema.SystemMessage(msg.Content + "\n\n" + activePrompt)
							break
						}
					}
					toolMgr.ClearActiveSkillPromptForContext(ctx)
					// Re-bind tools now that the newly activated skill's tools are unlocked.
					tools = toolMgr.ListActiveToolsForProfile(ctx, profile)
					bindActiveTools(tools)
				}
			}
		}

		orchLog.Info("runReActLoop: calling Stream", "workflow_id", workflowID, "loop", loop, "message_count", len(messages))
		chatCtx, chatSpan, chatStart := tracker.startChatSpan(ctx, brainClient.Provider(), brainClient.Model())
		sr, err := brainClient.Chat.Stream(chatCtx, messages)
		if err != nil {
			tracker.endChatSpan(chatSpan, loop+1, brainClient.Provider(), brainClient.Model(), chatStart, nil, err)
			orchLog.Error("runReActLoop: Stream call failed", "workflow_id", workflowID, "loop", loop, "error", err)
			if strings.Contains(err.Error(), "model output must contain either output text or tool calls") {
				return nil, fmt.Errorf("本地模型返回了空响应，这通常发生在模型正在加载或上下文过长时。请稍后再试。(model=%s)", brainClient.Model())
			}
			return nil, err
		}
		if sr == nil {
			nilErr := fmt.Errorf("model client returned nil StreamReader")
			tracker.endChatSpan(chatSpan, loop+1, brainClient.Provider(), brainClient.Model(), chatStart, nil, nilErr)
			return nil, nilErr
		}
		orchLog.Info("runReActLoop: Stream started, receiving chunks", "workflow_id", workflowID, "loop", loop)

		var chunks []*schema.Message
		isToolCall := false

		thinkParser := proxy.NewThinkTagParser()

		for {
			chunk, recvErr := sr.Recv()
			if recvErr == io.EOF {
				break
			}
			if recvErr != nil {
				orchLog.Error("runReActLoop: recv error during streaming", "workflow_id", workflowID, "loop", loop, "error", recvErr)
				sr.Close()
				tracker.endChatSpan(chatSpan, loop+1, brainClient.Provider(), brainClient.Model(), chatStart, nil, recvErr)
				return nil, recvErr
			}

			chunks = append(chunks, chunk)

			if len(chunk.ToolCalls) > 0 {
				isToolCall = true
			}

			if input.StreamFinal && !isToolCall {
				if chunk.ReasoningContent != "" {
					meta := map[string]string{"provider": brainClient.Provider(), "model": brainClient.Model()}
					if err := yield(shared.MotorStreamEvent{
						Stage:   input.Stage,
						Type:    1, // CHUNK_THINKING
						Content: chunk.ReasoningContent,
						Thinking: &shared.ThinkingDetail{
							Engine: brainClient.Provider(),
							Stage:  "thought",
						},
						Meta: meta,
					}); err != nil {
						sr.Close()
						tracker.endChatSpan(chatSpan, loop+1, brainClient.Provider(), brainClient.Model(), chatStart, nil, err)
						return nil, err
					}
				}
				if chunk.Content != "" {
					if err := thinkParser.Feed(chunk.Content, input.Stage, brainClient, yield); err != nil {
						sr.Close()
						tracker.endChatSpan(chatSpan, loop+1, brainClient.Provider(), brainClient.Model(), chatStart, nil, err)
						return nil, err
					}
				}
			}
		}
		if input.StreamFinal && !isToolCall {
			if err := thinkParser.Flush(input.Stage, brainClient, yield); err != nil {
				sr.Close()
				tracker.endChatSpan(chatSpan, loop+1, brainClient.Provider(), brainClient.Model(), chatStart, nil, err)
				return nil, err
			}
		}
		sr.Close()
		orchLog.Info("runReActLoop: stream done", "workflow_id", workflowID, "loop", loop, "chunks_received", len(chunks), "is_tool_call", isToolCall)

		respMsg, err := schema.ConcatMessages(chunks)
		if err != nil {
			concatErr := fmt.Errorf("concat message chunks: %w", err)
			tracker.endChatSpan(chatSpan, loop+1, brainClient.Provider(), brainClient.Model(), chatStart, nil, concatErr)
			return nil, concatErr
		}
		tracker.endChatSpan(chatSpan, loop+1, brainClient.Provider(), brainClient.Model(), chatStart, respMsg, nil)

		if len(respMsg.ToolCalls) == 0 {
			return respMsg, nil
		}

		messages = append(messages, respMsg)

		haltEarly := false
		haltContent := ""

		for _, tc := range respMsg.ToolCalls {
			originalName := tc.Function.Name
			if mappedName, ok := toolMapping[tc.Function.Name]; ok {
				originalName = mappedName
			}

			_ = yield(shared.MotorStreamEvent{
				Stage:   "motor",
				Type:    2, // CHUNK_TOOL_CALL
				Content: fmt.Sprintf("Calling tool %q with args: %s\n", originalName, tc.Function.Arguments),
				Done:    false,
				Meta:    map[string]string{"tool": originalName},
				ToolCall: &shared.ToolCallDetail{
					ToolName:  originalName,
					ToolID:    tc.ID,
					Status:    "started",
					Arguments: tc.Function.Arguments,
				},
			})

			var args map[string]interface{}
			var observation string
			var toolErr error
			var isWatchdog bool

			toolSpanCtx, toolSpan, startTime := tracker.startToolSpan(ctx, originalName, tc.ID)
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
				toolErr = err
				observation = fmt.Sprintf("Error parsing tool arguments: %v", err)
			} else {
				cmdMeta := map[string]string{}
				ws := strings.TrimSpace(input.Workspace)
				if ws == "" {
					ws = strings.TrimSpace(providerruntime.RequestMetadataFromContext(ctx).Workspace)
				}
				if ws != "" {
					cmdMeta["workspace"] = ws
				}
				if sid := strings.TrimSpace(input.SessionID); sid != "" {
					cmdMeta["session_id"] = sid
				}
				cmd := tool.Command{
					ID:     tc.ID,
					Action: originalName,
					Input:  args,
					Meta:   cmdMeta,
				}
				var res tool.Result
				var toolTimeoutSec float64
				if rawT, ok := args["timeout"]; ok {
					switch tv := rawT.(type) {
					case float64:
						toolTimeoutSec = tv
					case int:
						toolTimeoutSec = float64(tv)
					case string:
						if parsed, pErr := strconv.ParseFloat(strings.TrimSpace(tv), 64); pErr == nil {
							toolTimeoutSec = parsed
						}
					}
				}
				toolPolicy := o.effectivePolicy(input.Stage, input.Policy, toolTimeoutSec)
				toolCtx := tool.WithCLIWatchdogTimeouts(toolSpanCtx, toolPolicy.ToolIdleTimeout, toolPolicy.ToolHardTimeout)
				toolCtx = enrichPrivacyContextWithClient(toolCtx, brainClient)
				var toolCancel context.CancelFunc
				if toolPolicy.ToolHardTimeout > 0 {
					toolCtx, toolCancel = context.WithTimeout(toolCtx, toolPolicy.ToolHardTimeout)
				}

				if o.executor != nil {
					res, err = o.executor.Execute(toolCtx, cmd)
				} else {
					err = fmt.Errorf("executor client unavailable")
				}
				if toolCancel != nil {
					toolCancel()
				}

				if err != nil {
					toolErr = err
					if ctx.Err() != nil {
						tracker.endToolSpan(toolSpan, loop+1, originalName, tc.ID, tc.Function.Arguments, "", startTime, ctx.Err(), false)
						return nil, ctx.Err()
					}
					var wErr *tool.WatchdogTimeoutError
					isWatchdog = errors.As(err, &wErr) || errors.Is(err, context.DeadlineExceeded)
					if isWatchdog {
						sameToolTimeouts[originalName]++
						consecutiveToolErrors++
						reason := "timeout"
						partial := ""
						elapsed := time.Since(startTime)
						if wErr != nil {
							reason = wErr.Reason
							partial = strings.TrimSpace(wErr.PartialOutput)
							elapsed = wErr.Elapsed
						}
						observation = fmt.Sprintf(
							"[Cerebellum Watchdog] Tool %q was interrupted (%s after %s) to protect responsiveness.\n"+
								"Partial output: %q\n"+
								"Self-correction hint: This command/tool stalled or blocked (e.g. a CLI subcommand without flags like 'cosmos-star version' may start a daemon instead of printing version). Do NOT repeat the exact same blocking call; switch to a non-blocking flag (e.g. '--version'), a shorter command, or a built-in diagnostic tool.",
							originalName, reason, elapsed.Round(time.Millisecond), partial,
						)
						o.mu.RLock()
						rec := o.episodeRecorder
						o.mu.RUnlock()
						if rec != nil {
							pc, _ := security.PrivacyContextFromContext(ctx)
							rec(ctx, cognition.Episode{
								ID:          fmt.Sprintf("ep-%s-%d", workflowID, time.Now().UnixNano()),
								SessionID:   input.SessionID,
								Category:    "tool_self_correction",
								Sensitivity: string(pc.RequiredLevel),
								Summary:     fmt.Sprintf("Tool %s interrupted (%s after %s); args=%s", originalName, reason, elapsed.Round(time.Millisecond), tc.Function.Arguments),
								Outcome:   "watchdog_injected",
								Metadata: map[string]interface{}{
									"tool":    originalName,
									"reason":  reason,
									"elapsed": elapsed.String(),
								},
								CreatedAt: time.Now(),
							})
						}
						if toolPolicy.SameToolTimeoutBreaker > 0 && sameToolTimeouts[originalName] >= toolPolicy.SameToolTimeoutBreaker {
							breakerTriggered = true
							breakerReason = fmt.Sprintf("工具 %q 连续超时 %d 次", originalName, sameToolTimeouts[originalName])
						}
					} else {
						consecutiveToolErrors++
						sameToolTimeouts[originalName] = 0
						observation = fmt.Sprintf("Tool execution failed: %v", err)
					}
					if !breakerTriggered && toolPolicy.ConsecutiveFailureBreaker > 0 && consecutiveToolErrors >= toolPolicy.ConsecutiveFailureBreaker {
						breakerTriggered = true
						breakerReason = fmt.Sprintf("工具连续失败 %d 次", consecutiveToolErrors)
					}
				} else {
					consecutiveToolErrors = 0
					sameToolTimeouts[originalName] = 0
					observation = res.Observation
					if originalName == "update_steps" {
						_ = yield(shared.MotorStreamEvent{
							Stage:   "plan",
							Type:    1, // CHUNK_THINKING
							Content: BoundToolObservation(observation, MaxToolObservationRunes),
							Thinking: &shared.ThinkingDetail{
								Engine: "tool",
								Stage:  "steps",
							},
							Meta: map[string]string{
								"tool":       "update_steps",
								"session_id": input.SessionID,
							},
						})
					}
					if res.Meta["needs_user_input"] == "true" || res.Meta["deferred"] == "true" {
						haltEarly = true
						haltContent = BoundToolObservation(observation, MaxToolObservationRunes)
					}
				}
			}
			duration := time.Since(startTime).Milliseconds()

			boundedObs := BoundToolObservation(observation, MaxToolObservationRunes)
			tracker.endToolSpan(toolSpan, loop+1, originalName, tc.ID, tc.Function.Arguments, boundedObs, startTime, toolErr, isWatchdog)

			_ = yield(shared.MotorStreamEvent{
				Stage:   "motor",
				Type:    2, // CHUNK_TOOL_CALL
				Content: fmt.Sprintf("Tool %q observation:\n%s\n", originalName, boundedObs),
				Done:    false,
				Meta:    map[string]string{"tool": originalName},
				ToolCall: &shared.ToolCallDetail{
					ToolName:    originalName,
					ToolID:      tc.ID,
					Status:      "completed",
					Arguments:   tc.Function.Arguments,
					Observation: boundedObs,
					DurationMs:  duration,
				},
			})

			toolMsg := &schema.Message{
				Role:       schema.Tool,
				Content:    boundedObs,
				ToolCallID: tc.ID,
			}
			messages = append(messages, toolMsg)
		}
		if haltEarly {
			if input.StreamFinal && haltContent != "" {
				_ = yield(shared.MotorStreamEvent{
					Stage:   input.Stage,
					Type:    0,
					Content: haltContent,
					Meta:    map[string]string{"provider": brainClient.Provider(), "model": brainClient.Model()},
				})
			}
			return &schema.Message{Role: schema.Assistant, Content: haltContent}, nil
		}
		if breakerTriggered {
			orchLog.Warn("runReActLoop: circuit breaker triggered, proceeding to synthesis",
				"workflow_id", workflowID, "reason", breakerReason, "session_id", input.SessionID)
			break
		}
	}

	if !breakerTriggered {
		tracker.hitMaxLoops = true
	}

	// When maxLoops or circuit breaker is reached, attempt a graceful final synthesis pass without tools.
	// This ensures the user receives an informative summary rather than an internal loop abort error.
	orchLog.Warn("runReActLoop: performing graceful synthesis turn",
		"workflow_id", workflowID, "breaker_triggered", breakerTriggered, "session_id", input.SessionID)

	// Unbind tools so model is forced to reply with text instead of another tool call
	_ = brainClient.BindTools(nil)

	synthText := "【系统提示】工具执行已达安全上限（25轮）。请根据前面所有工具的调用结果与观察信息，立即对用户的提问进行最终总结性回复，说明目前了解的情况或遇到的问题，严禁再请求任何工具调用。"
	if breakerTriggered {
		synthText = fmt.Sprintf("【小脑熔断保护提示】由于%s，已停止继续重试阻塞/失败工具。请根据前面已获得的观察信息，向用户清晰说明当前进展、遇到的阻塞原因及下一步建议，严禁再请求任何工具调用。", breakerReason)
	}
	synthesisPrompt := &schema.Message{
		Role:    schema.System,
		Content: synthText,
	}
	synthMessages := append(messages, synthesisPrompt)

	sr, err := brainClient.Chat.Stream(ctx, synthMessages)
	if err == nil && sr != nil {
		defer sr.Close()
		var chunks []*schema.Message
		thinkParser := proxy.NewThinkTagParser()
		for {
			chunk, recvErr := sr.Recv()
			if recvErr == io.EOF {
				break
			}
			if recvErr != nil {
				break
			}
			chunks = append(chunks, chunk)
			if input.StreamFinal {
				if chunk.ReasoningContent != "" {
					_ = yield(shared.MotorStreamEvent{
						Stage:   input.Stage,
						Type:    1, // CHUNK_THINKING
						Content: chunk.ReasoningContent,
						Thinking: &shared.ThinkingDetail{
							Engine: brainClient.Provider(),
							Stage:  "thought",
						},
						Meta: map[string]string{"provider": brainClient.Provider(), "model": brainClient.Model()},
					})
				}
				if chunk.Content != "" {
					_ = thinkParser.Feed(chunk.Content, input.Stage, brainClient, yield)
				}
			}
		}
		if input.StreamFinal {
			_ = thinkParser.Flush(input.Stage, brainClient, yield)
		}
		if respMsg, err := schema.ConcatMessages(chunks); err == nil && respMsg != nil && strings.TrimSpace(respMsg.Content) != "" {
			return respMsg, nil
		}
	}

	return nil, fmt.Errorf("执行工具过多已触发保护上限 (%d 次)，且最终总结生成未完成。建议稍后重试或简化指令。(session: %s)", maxLoops, input.SessionID)
}

func modelSupportsTools(provider, model string) bool {
	provider = strings.ToLower(strings.TrimSpace(provider))
	model = strings.ToLower(strings.TrimSpace(model))
	if provider == "llamacpp" || provider == "ollama" {
		if strings.Contains(model, "smollm") ||
			strings.Contains(model, "tinyllama") ||
			strings.Contains(model, "phi-2") ||
			strings.Contains(model, "gemma:2b") ||
			strings.Contains(model, "qwen") && (strings.Contains(model, "0.5b") || strings.Contains(model, "1.5b") || strings.Contains(model, "1_8b")) {
			return false
		}
	}
	return true
}
