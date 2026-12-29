package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/qtopie/domour/ark/schema"
	"github.com/qtopie/domour/ark/spi/security"
	"github.com/qtopie/domour/internal/app/assistant/shared"
	"github.com/qtopie/domour/internal/cognitor/proxy"
	"github.com/qtopie/domour/internal/engine"
	"github.com/qtopie/domour/internal/infra/llm"
)

func (s *AssistantService) Autopilot(ctx context.Context, req shared.MotorAutopilotRequest, provider, model string, attachments []shared.BrainAttachment) (shared.MotorAutopilotResponse, error) {
	turnStart := time.Now()
	sessionID := req.SessionID
	ctx = ensureSessionContext(ctx, sessionID, req.Workspace)

	sess, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return shared.MotorAutopilotResponse{}, fmt.Errorf("get session: %w", err)
	}
	effectiveWorkspace := s.resolveSessionWorkspace(ctx, sessionID, &sess, req.Workspace)
	ctx = ensureSessionContext(ctx, sessionID, effectiveWorkspace)

	goal := strings.TrimSpace(req.Goal)
	if goal == "" {
		goal = "Clarify the user goal before running automation."
	}

	existingPC, _ := security.PrivacyContextFromContext(ctx)
	effSens := security.MaxSensitivityLevel(existingPC.RequiredLevel, sess.EffectiveSensitivity())
	if effSens != security.SensitivityUnknown {
		existingPC.RequiredLevel = effSens
		if existingPC.Source == "" {
			existingPC.Source = "autopilot"
		}
		ctx = security.WithPrivacyContext(ctx, existingPC)
	}

	routeDec, provider, model := s.routeAndResolveModel(ctx, sessionID, goal, "autopilot", sess, provider, model)

	// Resolve Brain LLM Client
	brainClient, err := s.engine.Cognitor().GetClientWithOverride(ctx, "autopilot", provider, model)
	if err != nil {
		return shared.MotorAutopilotResponse{}, fmt.Errorf("get brain client: %w", err)
	}
	{
		pc, _ := security.PrivacyContextFromContext(ctx)
		pc.ModelClearance = brainClient.ClearanceLevel()
		pc.Provider = brainClient.Provider()
		pc.Model = brainClient.Model()
		pc.Locality = brainClient.LocalityZone()
		ctx = security.WithPrivacyContext(ctx, pc)
	}

	// Check provider readiness
	if ready, readyErr := brainClient.IsReady(ctx); !ready || readyErr != nil {
		if readyErr != nil {
			return shared.MotorAutopilotResponse{}, readyErr
		}
		return shared.MotorAutopilotResponse{}, fmt.Errorf("provider %s is not ready", brainClient.Provider())
	}

	_ = s.AppendHistory(ctx, sessionID, "user", goal)

	// Safety Check / Veto on the goal
	if s.engine.Executor().Veto(ctx, goal) {
		return shared.MotorAutopilotResponse{
			Status: "refused",
			Result: "Motor refused to execute or return this result because it appears unsafe.",
			Meta: map[string]string{
				"policy":   "safety",
				"provider": "local-motor",
			},
		}, nil
	}

	// If it's a simple info check task, run simple direct response
	if isSimpleAutopilot(goal, req.Constraints, req.MaxSteps) {
		resultText := buildSimpleAutopilotResult(goal, effectiveWorkspace, req.Constraints, req.MaxSteps)
		_ = s.AppendHistoryWithMeta(ctx, sessionID, "assistant", resultText, "local-motor", "direct")
		return shared.MotorAutopilotResponse{
			Status: "completed",
			Result: resultText,
			Meta: map[string]string{
				"provider": "local-motor",
				"mode":     "direct",
			},
		}, nil
	}

	// Dynamic cognitive reasoning execution
	sysPrompt := "You are Domour Autopilot. Design and execute the target goals step-by-step using tools. Do not hesitate to check system logs or files to confirm state before concluding."
	if s.engine != nil && s.engine.Executor() != nil {
		sysPrompt = AppendSkillPrompts(ctx, s.engine.Executor().ToolManager(), sysPrompt, goal)
	}
	if recalled := s.applyPreTurnHooks(ctx, sessionID, goal); recalled != "" {
		sysPrompt += "\n\n[Recalled Experience / Deep Memory]\n" + recalled
	}
	messages := []*schema.Message{
		schema.SystemMessage(sysPrompt),
	}
	messages = append(messages, llm.HistoryToSchemaForClearance(sess.History, sess.MemorySummary, brainClient.ClearanceLevel())...)
	userMsg, err := llm.BuildUserInputMessage(
		BuildAutopilotPrompt(goal, effectiveWorkspace, req.Constraints, req.MaxSteps),
		attachments,
	)
	if err != nil {
		return shared.MotorAutopilotResponse{}, fmt.Errorf("build autopilot prompt: %w", err)
	}
	messages = append(messages, userMsg)

	workflowID := fmt.Sprintf("autopilot-%s-%d", sessionID, req.Seq)
	topic := fmt.Sprintf("agent/workflow/%s/stream", workflowID)
	doneChan := make(chan struct{})
	var finalErr error

	sub, err := s.eb.Subscribe(ctx, topic, func(data []byte) {
		var event shared.MotorStreamEvent
		if err := json.Unmarshal(data, &event); err != nil {
			return
		}
		if event.Done {
			if event.Err != nil {
				finalErr = event.Err
			}
			close(doneChan)
		}
	})
	if err != nil {
		return shared.MotorAutopilotResponse{}, fmt.Errorf("subscribe stream: %w", err)
	}

	autopilotReasoning := "react"
	if routeDec.Mode == "planner" {
		autopilotReasoning = "planner"
	}

	wfMeta := map[string]string{
		"target_core": string(routeDec.TargetCore),
	}
	if role := strings.TrimSpace(routeDec.Meta["role"]); role != "" {
		wfMeta["role"] = role
	}

	input := engine.AgentWorkflowInput{
		SessionID:           sessionID,
		Workspace:           effectiveWorkspace,
		Messages:            messages,
		Provider:            brainClient.Provider(),
		Model:               brainClient.Model(),
		StreamFinal:         false,
		Stage:               "autopilot",
		Reasoning:           autopilotReasoning,
		RequiredSensitivity: string(effSens),
		Meta:                wfMeta,
	}

	var turnMu sync.Mutex
	var turnMaxSens security.SensitivityLevel
	wfCtx := security.WithTaintObserver(ctx, func(lvl security.SensitivityLevel) {
		turnMu.Lock()
		turnMaxSens = security.MaxSensitivityLevel(turnMaxSens, lvl)
		turnMu.Unlock()
	})
	_, err = s.orchestrator.StartWorkflow(wfCtx, workflowID, input)
	if err != nil {
		sub.Unsubscribe()
		return shared.MotorAutopilotResponse{}, fmt.Errorf("start agent workflow: %w", err)
	}

	waitErr := s.waitForWorkflowStream(ctx, workflowID, "autopilot", doneChan)
	sub.Unsubscribe()
	if waitErr != nil {
		return shared.MotorAutopilotResponse{}, waitErr
	}

	if finalErr != nil {
		return shared.MotorAutopilotResponse{}, fmt.Errorf("workflow execution failed: %w", finalErr)
	}

	wfStatus, err := s.orchestrator.GetWorkflowStatus(ctx, workflowID)
	if err != nil {
		return shared.MotorAutopilotResponse{}, fmt.Errorf("get workflow status: %w", err)
	}

	resp := proxy.Response{
		Content:  wfStatus.Result.Content,
		Provider: brainClient.Provider(),
		Model:    brainClient.Model(),
	}

	// Safety check / Veto on generated plan/response
	if s.engine.Executor().Veto(ctx, resp.Content) {
		return shared.MotorAutopilotResponse{
			Status: "refused",
			Result: "Motor refused to execute or return this result because it appears unsafe.",
			Meta: map[string]string{
				"policy":   "safety",
				"provider": resp.Provider,
				"model":    resp.Model,
			},
		}, nil
	}

	turnMu.Lock()
	msgSens := string(turnMaxSens)
	turnMu.Unlock()
	_ = s.AppendHistoryWithSensitivity(ctx, sessionID, "assistant", resp.Content, resp.Provider, resp.Model, !isTemporaryRouteDecision(routeDec), msgSens)

	policy := s.resolveModePolicy("autopilot")
	turns := 0
	if s.store != nil {
		if updatedSess, gErr := s.GetSession(ctx, sessionID); gErr == nil {
			turns = len(updatedSess.History)
		}
	}
	if triggered, cpReason := shouldTriggerSessionCheckpoint(policy, turns, time.Since(turnStart)); triggered {
		if cpPath, cpErr := s.checkpointAndResetSessionUnlocked(ctx, sessionID, effectiveWorkspace, goal, resp.Content, cpReason); cpErr == nil {
			return shared.MotorAutopilotResponse{
				Status: "checkpointed",
				Result: resp.Content,
				Meta: map[string]string{
					"provider":          resp.Provider,
					"model":             resp.Model,
					"mode":              "brain-assisted",
					"checkpoint_path":   cpPath,
					"checkpoint_reason": cpReason,
					"workspace":         effectiveWorkspace,
				},
			}, nil
		}
	}

	return shared.MotorAutopilotResponse{
		Status: "completed",
		Result: resp.Content,
		Meta: map[string]string{
			"provider": resp.Provider,
			"model":    resp.Model,
			"mode":     "brain-assisted",
		},
	}, nil
}

func isSimpleAutopilot(goal string, constraints []string, maxSteps int32) bool {
	goal = strings.ToLower(strings.TrimSpace(goal))
	if len(constraints) > 2 {
		return false
	}
	if maxSteps > 0 && maxSteps <= 3 {
		return true
	}

	for _, marker := range []string{
		"列出",
		"总结",
		"总结一下",
		"检查",
		"查看",
		"explain",
		"summarize",
		"list",
		"inspect",
		"check",
	} {
		if strings.Contains(goal, marker) {
			return true
		}
	}
	return false
}

func buildSimpleAutopilotResult(goal, workspace string, constraints []string, maxSteps int32) string {
	steps := []string{
		fmt.Sprintf("Goal: %s", goal),
		fmt.Sprintf("Workspace: %s", FirstNonEmpty(strings.TrimSpace(workspace), "not provided")),
	}
	if len(constraints) == 0 {
		steps = append(steps, "Constraints: none provided")
	} else {
		steps = append(steps, "Constraints: "+strings.Join(constraints, "; "))
	}

	plan := []string{
		"1. Clarify the expected deliverable and success criteria.",
		"2. Inspect the most relevant files, services, or runtime state.",
		"3. Return the minimal result directly without escalating to deeper planning.",
	}
	if maxSteps > 0 && int(maxSteps) < len(plan) {
		plan = plan[:maxSteps]
	}
	return strings.Join(append(steps, plan...), "\n")
}
