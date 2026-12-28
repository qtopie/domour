package cognition

import (
	"context"
	"time"
)

// Severity classifies the urgency of a perceived sensory anomaly or notification.
type Severity string

const (
	SeverityInfo     Severity = "info"
	SeverityDegraded Severity = "degraded"
	SeverityCritical Severity = "critical"
)

// ExecutionMode identifies the operational mode for synchronous calls and watchdog tuning.
type ExecutionMode string

const (
	ModeChat      ExecutionMode = "chat"
	ModeCopilot   ExecutionMode = "copilot"
	ModeAutopilot ExecutionMode = "autopilot"
)

// ModeExecutionPolicy defines mode-aware watchdog and circuit-breaker thresholds.
// A duration <= 0 disables that specific timer rather than imposing an arbitrary cap.
type ModeExecutionPolicy struct {
	Mode                      ExecutionMode `json:"mode,omitempty"`
	ToolIdleTimeout           time.Duration `json:"tool_idle_timeout,omitempty"`
	ToolHardTimeout           time.Duration `json:"tool_hard_timeout,omitempty"`
	WorkflowTimeout           time.Duration `json:"workflow_timeout,omitempty"`
	SameToolTimeoutBreaker    int           `json:"same_tool_timeout_breaker,omitempty"`
	ConsecutiveFailureBreaker int           `json:"consecutive_failure_breaker,omitempty"`
	SessionResetDuration      time.Duration `json:"session_reset_duration,omitempty"`
	MaxTurnsBeforeReset       int           `json:"max_turns_before_reset,omitempty"`
}

// SensoryAnomaly represents an abnormal signal perceived by a SensorProbe during awake introspection.
type SensoryAnomaly struct {
	ID         string                 `json:"id"`
	Source     string                 `json:"source"`
	Severity   Severity               `json:"severity"`
	Summary    string                 `json:"summary"`
	Details    map[string]interface{} `json:"details,omitempty"`
	ObservedAt time.Time              `json:"observed_at"`
}

// ReflexOutcome represents the result of a fast Cerebellum ReflexHandler attempt.
type ReflexOutcome struct {
	Handled     bool   `json:"handled"`
	Resolved    bool   `json:"resolved"`
	ActionTaken string `json:"action_taken"`
	Notes       string `json:"notes,omitempty"`
}

// SensorProbe observes runtime, host, or external world signals for awake introspection.
type SensorProbe interface {
	Name() string
	Probe(ctx context.Context) ([]SensoryAnomaly, error)
}

// ReflexHandler executes deterministic, low-latency self-healing without LLM invocation (Cerebellum).
type ReflexHandler interface {
	Name() string
	CanHandle(anomaly SensoryAnomaly) bool
	Handle(ctx context.Context, anomaly SensoryAnomaly) (*ReflexOutcome, error)
}

// Episode captures a short-term trace (tool timeout, self-correction, anomaly, or interaction insight)
// to be recalled and consolidated during sleep.
type Episode struct {
	ID           string                 `json:"id"`
	SessionID    string                 `json:"session_id,omitempty"`
	Category     string                 `json:"category"` // "tool_self_correction" | "anomaly" | "interaction"
	Sensitivity  string                 `json:"sensitivity,omitempty"`
	Summary      string                 `json:"summary"`
	Outcome      string                 `json:"outcome,omitempty"`
	Metadata     map[string]interface{} `json:"metadata,omitempty"`
	Consolidated bool                   `json:"consolidated"`
	CreatedAt    time.Time              `json:"created_at"`
}

// MemoryStatus classifies the verification state of a DeepMemoryItem.
type MemoryStatus string

const (
	MemoryStatusVerified   MemoryStatus = "verified"
	MemoryStatusUnverified MemoryStatus = "unverified"
	MemoryStatusRejected   MemoryStatus = "rejected"
)

// DeepMemoryItem represents a distilled long-term lesson, semantic fact, or procedural rule.
type DeepMemoryItem struct {
	ID           string       `json:"id"`
	Scope        string       `json:"scope"` // "global" | "session:<id>" | "tool:<name>"
	Kind         string       `json:"kind"`  // "lesson" | "fact" | "rule" | "preference"
	Sensitivity  string       `json:"sensitivity,omitempty"`
	Content      string       `json:"content"`
	Keywords     []string     `json:"keywords,omitempty"`
	Confidence   float64      `json:"confidence"` // 0.0 ~ 1.0
	Status       MemoryStatus `json:"status,omitempty"`
	ExpiresAt    time.Time    `json:"expires_at,omitempty"`
	HitCount     int          `json:"hit_count"`
	SourceIDs    []string     `json:"source_ids,omitempty"`
	UpdatedAt    time.Time    `json:"updated_at"`
	LastRecalled time.Time    `json:"last_recalled_at,omitempty"`
}

// DeepMemoryStore persists episodic traces and consolidated long-term memories.
type DeepMemoryStore interface {
	SaveEpisode(ctx context.Context, ep Episode) error
	ListPendingEpisodes(ctx context.Context, limit int) ([]Episode, error)
	MarkEpisodesConsolidated(ctx context.Context, ids []string) error
	UpsertMemory(ctx context.Context, item DeepMemoryItem) error
	Recall(ctx context.Context, query string, scope string, topK int) ([]DeepMemoryItem, error)
	Prune(ctx context.Context, minConfidence float64, maxAge time.Duration) (int, error)
}

// NotificationEvent emits concise introspection/self-heal/sleep digests to registered sinks.
type NotificationEvent struct {
	IncidentID     string   `json:"incident_id,omitempty"`
	Title          string   `json:"title"`
	Severity       Severity `json:"severity"`
	Pathway        string   `json:"pathway"` // "cerebellum_reflex" | "cerebrum_reflection" | "sleep_consolidation"
	Summary        string   `json:"summary"`
	ApprovalTaskID string   `json:"approval_task_id,omitempty"`
}

// NotificationSink pushes concise incident/self-heal notifications to external operators.
type NotificationSink interface {
	Notify(ctx context.Context, event NotificationEvent) error
}

// RemediationProposal describes a high-risk corrective action that requires human approval.
type RemediationProposal struct {
	IncidentID  string                 `json:"incident_id"`
	Title       string                 `json:"title"`
	Description string                 `json:"description"`
	Action      string                 `json:"action"`
	Params      map[string]interface{} `json:"params,omitempty"`
}

// ApprovalGate gates high-risk cognitive remediation proposals behind human approval.
type ApprovalGate interface {
	RequestApproval(ctx context.Context, proposal RemediationProposal) (taskID string, err error)
}
