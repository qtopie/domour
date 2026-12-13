package capability

import (
	"context"
	"time"
)

// TaskState represents the lifecycle state of a managed background task.
type TaskState string

const (
	TaskStateRunning TaskState = "running"
	TaskStateExited  TaskState = "exited"
	TaskStateKilled  TaskState = "killed"
	TaskStateFailed  TaskState = "failed"
)

// TaskStartRequest describes a command to launch in the background.
type TaskStartRequest struct {
	Command string
	Args    []string
	Dir     string
	Env     []string
	Stdin   string
	Display string
}

// TaskInfo summarizes a managed background task.
type TaskInfo struct {
	ID        string    `json:"id"`
	Command   string    `json:"command"`
	Dir       string    `json:"dir,omitempty"`
	State     TaskState `json:"state"`
	PID       int       `json:"pid,omitempty"`
	ExitCode  *int      `json:"exit_code,omitempty"`
	Error     string    `json:"error,omitempty"`
	StartedAt time.Time `json:"started_at"`
	EndedAt   time.Time `json:"ended_at,omitempty"`
}

// TaskStatus includes TaskInfo plus captured stdout/stderr output.
type TaskStatus struct {
	TaskInfo
	Output string `json:"output"`
}

// TaskManager abstracts background process/task execution so host runtimes
// (e.g. cosmos-star's star task) can replace domour's default LocalTaskManager.
type TaskManager interface {
	Start(ctx context.Context, req TaskStartRequest) (TaskInfo, error)
	List() []TaskInfo
	Status(taskID string) (TaskStatus, error)
	SendInput(taskID string, input string) error
	Kill(taskID string) error
	Close() error
}

// PlanStepStatus represents a single step's state in update_steps.
type PlanStepStatus string

const (
	PlanStepPending    PlanStepStatus = "pending"
	PlanStepInProgress PlanStepStatus = "in_progress"
	PlanStepDone       PlanStepStatus = "done"
	PlanStepSkipped    PlanStepStatus = "skipped"
	PlanStepFailed     PlanStepStatus = "failed"
)

// PlanStep represents an item in the agent's live task checklist.
type PlanStep struct {
	Title  string         `json:"title"`
	Status PlanStepStatus `json:"status"`
}

// StepHandler is invoked whenever update_steps updates a session's checklist.
type StepHandler func(sessionID string, steps []PlanStep)

// QuestionItem defines a structured multiple-choice question for ask_question.
type QuestionItem struct {
	Question      string   `json:"question"`
	Options       []string `json:"options"`
	IsMultiSelect bool     `json:"is_multi_select,omitempty"`
}

// AskQuestionRequest is passed to a host-injected QuestionAsker.
type AskQuestionRequest struct {
	SessionID string         `json:"session_id,omitempty"`
	Questions []QuestionItem `json:"questions"`
}

// QuestionAnswer holds the user's answer for a single question.
type QuestionAnswer struct {
	Question string   `json:"question"`
	Selected []string `json:"selected"`
	FreeText string   `json:"free_text,omitempty"`
}

// AskQuestionResponse is returned by a host-injected QuestionAsker.
type AskQuestionResponse struct {
	Answers []QuestionAnswer `json:"answers"`
}

// QuestionAsker is the host-replaceable interface for interactive user clarification.
type QuestionAsker interface {
	Ask(ctx context.Context, req AskQuestionRequest) (AskQuestionResponse, error)
}

// ScheduleType indicates whether a schedule is one-shot or recurring cron.
type ScheduleType string

const (
	ScheduleTypeTimer ScheduleType = "timer"
	ScheduleTypeCron  ScheduleType = "cron"
)

// ScheduleCreateRequest describes a timer or cron schedule to create.
type ScheduleCreateRequest struct {
	SessionID       string
	Prompt          string
	DurationSeconds int
	CronExpression  string
	MaxIterations   int
}

// ScheduleInfo summarizes an active or completed schedule.
type ScheduleInfo struct {
	ID              string       `json:"id"`
	Type            ScheduleType `json:"type"`
	Prompt          string       `json:"prompt"`
	DurationSeconds int          `json:"duration_seconds,omitempty"`
	CronExpression  string       `json:"cron_expression,omitempty"`
	MaxIterations   int          `json:"max_iterations,omitempty"`
	TriggerCount    int          `json:"trigger_count"`
	Active          bool         `json:"active"`
	NextFireAt      time.Time    `json:"next_fire_at,omitempty"`
	CreatedAt       time.Time    `json:"created_at"`
}

// ScheduleEvent is emitted whenever a schedule fires.
type ScheduleEvent struct {
	ScheduleID   string       `json:"schedule_id"`
	SessionID    string       `json:"session_id,omitempty"`
	Type         ScheduleType `json:"type"`
	Prompt       string       `json:"prompt"`
	TriggerCount int          `json:"trigger_count"`
	FiredAt      time.Time    `json:"fired_at"`
}

// ScheduleTriggerHandler receives notifications when a schedule fires.
type ScheduleTriggerHandler func(ev ScheduleEvent)

// Scheduler abstracts one-shot timers and cron schedules so hosts
// (e.g. cosmos-star) can plug in persistent scheduling.
type Scheduler interface {
	Create(ctx context.Context, req ScheduleCreateRequest) (ScheduleInfo, error)
	List() []ScheduleInfo
	Cancel(scheduleID string) error
	Close() error
}

// SandboxPolicy controls built-in workspace boundary and dangerous-command enforcement.
type SandboxPolicy struct {
	WorkspaceSandbox       bool
	BlockDangerousCommands bool
	DenyCommandPatterns    []string
}

// DefaultSandboxPolicy returns the default sandbox policy with both workspace
// boundary enforcement and dangerous-command blocking enabled.
func DefaultSandboxPolicy() SandboxPolicy {
	return SandboxPolicy{
		WorkspaceSandbox:       true,
		BlockDangerousCommands: true,
	}
}
