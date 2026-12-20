package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/qtopie/domour/ark/schema"
	"github.com/qtopie/domour/ark/spi/capability"
)

// PlanStepStatus represents a single step's state in update_steps.
type PlanStepStatus = capability.PlanStepStatus

const (
	PlanStepPending    = capability.PlanStepPending
	PlanStepInProgress = capability.PlanStepInProgress
	PlanStepDone       = capability.PlanStepDone
	PlanStepSkipped    = capability.PlanStepSkipped
	PlanStepFailed     = capability.PlanStepFailed
)

// PlanStep represents an item in the agent's live task checklist.
type PlanStep = capability.PlanStep

// StepHandler is invoked whenever update_steps updates a session's checklist.
type StepHandler = capability.StepHandler

// QuestionItem defines a structured multiple-choice question for ask_question.
type QuestionItem = capability.QuestionItem

// AskQuestionRequest is passed to a host-injected QuestionAsker.
type AskQuestionRequest = capability.AskQuestionRequest

// QuestionAnswer holds the user's answer for a single question.
type QuestionAnswer = capability.QuestionAnswer

// AskQuestionResponse is returned by a host-injected QuestionAsker.
type AskQuestionResponse = capability.AskQuestionResponse

// QuestionAsker is the host-replaceable interface for interactive user clarification.
type QuestionAsker = capability.QuestionAsker

// WithStepHandler registers a callback invoked when update_steps updates steps.
func WithStepHandler(fn StepHandler) ManagerOption {
	return func(m *Manager) {
		m.stepHandler = fn
	}
}

// SetStepHandler updates the Manager's step update callback.
func (m *Manager) SetStepHandler(fn StepHandler) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stepHandler = fn
}

// WithQuestionAsker injects a host QuestionAsker for ask_question.
func WithQuestionAsker(qa QuestionAsker) ManagerOption {
	return func(m *Manager) {
		m.questionAsker = qa
	}
}

// SetQuestionAsker updates the Manager's QuestionAsker at runtime.
func (m *Manager) SetQuestionAsker(qa QuestionAsker) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.questionAsker = qa
}

// SetSteps stores steps for a session and notifies any registered StepHandler.
func (m *Manager) SetSteps(sessionID string, steps []PlanStep) {
	key := strings.TrimSpace(sessionID)
	if key == "" {
		key = "default"
	}
	copied := make([]PlanStep, len(steps))
	copy(copied, steps)

	m.mu.Lock()
	if m.sessionSteps == nil {
		m.sessionSteps = make(map[string][]PlanStep)
	}
	m.sessionSteps[key] = copied
	handler := m.stepHandler
	m.mu.Unlock()

	if handler != nil {
		handler(key, steps)
	}
}

// GetSteps returns a copy of the latest recorded steps for a session.
func (m *Manager) GetSteps(sessionID string) []PlanStep {
	key := strings.TrimSpace(sessionID)
	if key == "" {
		key = "default"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessionSteps == nil {
		return nil
	}
	src := m.sessionSteps[key]
	if len(src) == 0 {
		return nil
	}
	out := make([]PlanStep, len(src))
	copy(out, src)
	return out
}

func isValidPlanStepStatus(st PlanStepStatus) bool {
	switch st {
	case PlanStepPending, PlanStepInProgress, PlanStepDone, PlanStepSkipped, PlanStepFailed:
		return true
	default:
		return false
	}
}

func parsePlanSteps(raw interface{}) ([]PlanStep, error) {
	if raw == nil {
		return nil, fmt.Errorf("steps is required for update_steps")
	}
	var rawList []map[string]interface{}
	switch v := raw.(type) {
	case []interface{}:
		for i, item := range v {
			m, ok := item.(map[string]interface{})
			if !ok {
				return nil, fmt.Errorf("steps[%d] must be an object with title and status", i)
			}
			rawList = append(rawList, m)
		}
	case []map[string]interface{}:
		rawList = v
	case []PlanStep:
		if len(v) == 0 || len(v) > 12 {
			return nil, fmt.Errorf("steps must contain between 1 and 12 items")
		}
		for i, s := range v {
			if strings.TrimSpace(s.Title) == "" {
				return nil, fmt.Errorf("steps[%d].title is required", i)
			}
			if !isValidPlanStepStatus(s.Status) {
				return nil, fmt.Errorf("steps[%d].status %q is invalid", i, s.Status)
			}
		}
		return append([]PlanStep(nil), v...), nil
	default:
		return nil, fmt.Errorf("steps must be an array of {title, status}")
	}

	if len(rawList) == 0 || len(rawList) > 12 {
		return nil, fmt.Errorf("steps must contain between 1 and 12 items")
	}

	out := make([]PlanStep, 0, len(rawList))
	for i, m := range rawList {
		title, _ := m["title"].(string)
		title = strings.TrimSpace(title)
		if title == "" {
			return nil, fmt.Errorf("steps[%d].title is required", i)
		}
		statusStr, _ := m["status"].(string)
		st := PlanStepStatus(strings.TrimSpace(statusStr))
		if !isValidPlanStepStatus(st) {
			return nil, fmt.Errorf("steps[%d].status %q must be one of pending, in_progress, done, skipped, failed", i, statusStr)
		}
		out = append(out, PlanStep{Title: title, Status: st})
	}
	return out, nil
}

// NewUpdateStepsTool returns the 'update_steps' ToolSpec for tracking task progress.
func (m *Manager) NewUpdateStepsTool() ToolSpec {
	spec := NewInternalTool("update_steps", "Update and display the live ordered checklist of steps for the current task (1-12 items)", func(ctx context.Context, command Command) (Result, error) {
		steps, err := parsePlanSteps(command.Input["steps"])
		if err != nil {
			return Result{}, err
		}

		sessionID := strings.TrimSpace(command.Meta["session_id"])
		if sessionID == "" {
			sessionID = "default"
		}

		m.mu.Lock()
		if m.sessionSteps == nil {
			m.sessionSteps = make(map[string][]PlanStep)
		}
		copied := make([]PlanStep, len(steps))
		copy(copied, steps)
		m.sessionSteps[sessionID] = copied
		handler := m.stepHandler
		m.mu.Unlock()

		if handler != nil {
			handler(sessionID, steps)
		}

		var doneCount, inProgressCount int
		var sb strings.Builder
		for i, s := range steps {
			switch s.Status {
			case PlanStepDone:
				doneCount++
			case PlanStepInProgress:
				inProgressCount++
			}
			fmt.Fprintf(&sb, "%d. [%s] %s\n", i+1, s.Status, s.Title)
		}

		return Result{
			Observation: fmt.Sprintf("Updated %d steps (%d done, %d in_progress):\n%s", len(steps), doneCount, inProgressCount, strings.TrimSuffix(sb.String(), "\n")),
			Done:        true,
			Meta: map[string]string{
				"session_id":  sessionID,
				"count":       fmt.Sprintf("%d", len(steps)),
				"done":        fmt.Sprintf("%d", doneCount),
				"in_progress": fmt.Sprintf("%d", inProgressCount),
			},
		}, nil
	})

	spec.Params = schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
		"steps": {
			Type:     schema.Array,
			Desc:     "Full ordered list of steps (1-12 items)",
			Required: true,
			ElemInfo: &schema.ParameterInfo{
				Type: schema.Object,
				SubParams: map[string]*schema.ParameterInfo{
					"title": {
						Type:     schema.String,
						Desc:     "Short imperative title of the step",
						Required: true,
					},
					"status": {
						Type:     schema.String,
						Desc:     "Step status: pending, in_progress, done, skipped, or failed",
						Enum:     []string{"pending", "in_progress", "done", "skipped", "failed"},
						Required: true,
					},
				},
			},
		},
	})
	spec.Capabilities = []ToolCapability{ToolCapPlanning}
	return spec
}

func parseQuestions(raw interface{}) ([]QuestionItem, error) {
	if raw == nil {
		return nil, fmt.Errorf("questions is required for ask_question")
	}
	list, ok := raw.([]interface{})
	if !ok {
		if typed, ok2 := raw.([]QuestionItem); ok2 {
			if len(typed) == 0 {
				return nil, fmt.Errorf("questions cannot be empty")
			}
			for i, q := range typed {
				if strings.TrimSpace(q.Question) == "" {
					return nil, fmt.Errorf("questions[%d].question is required", i)
				}
				if len(q.Options) < 2 {
					return nil, fmt.Errorf("questions[%d].options must have at least 2 choices", i)
				}
			}
			return typed, nil
		}
		return nil, fmt.Errorf("questions must be an array")
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("questions cannot be empty")
	}

	out := make([]QuestionItem, 0, len(list))
	for i, item := range list {
		m, ok := item.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("questions[%d] must be an object", i)
		}
		qText, _ := m["question"].(string)
		qText = strings.TrimSpace(qText)
		if qText == "" {
			return nil, fmt.Errorf("questions[%d].question is required", i)
		}

		var opts []string
		switch rawOpts := m["options"].(type) {
		case []interface{}:
			for _, o := range rawOpts {
				if s, ok := o.(string); ok && strings.TrimSpace(s) != "" {
					opts = append(opts, strings.TrimSpace(s))
				}
			}
		case []string:
			for _, s := range rawOpts {
				if strings.TrimSpace(s) != "" {
					opts = append(opts, strings.TrimSpace(s))
				}
			}
		}
		if len(opts) < 2 {
			return nil, fmt.Errorf("questions[%d].options must have at least 2 non-empty choices", i)
		}

		multi, _ := m["is_multi_select"].(bool)
		out = append(out, QuestionItem{
			Question:      qText,
			Options:       opts,
			IsMultiSelect: multi,
		})
	}
	return out, nil
}

// NewAskQuestionTool returns the 'ask_question' ToolSpec for structured user clarification.
func (m *Manager) NewAskQuestionTool() ToolSpec {
	spec := NewInternalTool("ask_question", "Ask the user one or more structured multiple-choice questions to clarify requirements", func(ctx context.Context, command Command) (Result, error) {
		questions, err := parseQuestions(command.Input["questions"])
		if err != nil {
			return Result{}, err
		}

		sessionID := strings.TrimSpace(command.Meta["session_id"])

		m.mu.Lock()
		asker := m.questionAsker
		m.mu.Unlock()

		if asker != nil {
			resp, askErr := asker.Ask(ctx, AskQuestionRequest{
				SessionID: sessionID,
				Questions: questions,
			})
			if askErr != nil {
				return Result{}, fmt.Errorf("ask_question failed: %w", askErr)
			}
			payload, err := json.MarshalIndent(resp, "", "  ")
			if err != nil {
				return Result{}, fmt.Errorf("marshal ask_question response: %w", err)
			}
			return Result{
				Observation: string(payload),
				Done:        true,
				Meta: map[string]string{
					"count": fmt.Sprintf("%d", len(questions)),
				},
			}, nil
		}

		// Standalone fallback when no interactive UI QuestionAsker is attached:
		// format the questions clearly so the model can relay them to the user.
		var sb strings.Builder
		sb.WriteString("User clarification required (no interactive QuestionAsker attached; present these options to the user and wait for their reply):\n")
		for i, q := range questions {
			mode := "single-select"
			if q.IsMultiSelect {
				mode = "multi-select"
			}
			fmt.Fprintf(&sb, "%d. %s (%s)\n", i+1, q.Question, mode)
			for j, opt := range q.Options {
				fmt.Fprintf(&sb, "   - [%d] %s\n", j+1, opt)
			}
		}

		return Result{
			Observation: strings.TrimSuffix(sb.String(), "\n"),
			Done:        true,
			Meta: map[string]string{
				"count":            fmt.Sprintf("%d", len(questions)),
				"needs_user_input": "true",
			},
		}, nil
	})

	spec.Params = schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
		"questions": {
			Type:     schema.Array,
			Desc:     "List of multiple-choice questions to ask the user",
			Required: true,
			ElemInfo: &schema.ParameterInfo{
				Type: schema.Object,
				SubParams: map[string]*schema.ParameterInfo{
					"question": {
						Type:     schema.String,
						Desc:     "The question text",
						Required: true,
					},
					"options": {
						Type:     schema.Array,
						Desc:     "Available choices (at least 2)",
						Required: true,
						ElemInfo: &schema.ParameterInfo{
							Type: schema.String,
						},
					},
					"is_multi_select": {
						Type:     schema.Boolean,
						Desc:     "Whether the user can select multiple options",
						Required: false,
					},
				},
			},
		},
	})
	spec.Capabilities = []ToolCapability{ToolCapPlanning}
	return spec
}

// Keep sync import used if needed in future; ensure no unused import error.
var _ = sync.Mutex{}
