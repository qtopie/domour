package telemetry

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"time"
)

// ExitReason describes why an Agent workflow turn terminated.
type ExitReason string

const (
	ExitReasonCompleted ExitReason = "completed"
	ExitReasonMaxLoops  ExitReason = "max_loops"
	ExitReasonTimeout   ExitReason = "timeout"
	ExitReasonCancelled ExitReason = "cancelled"
	ExitReasonError     ExitReason = "error"
)

// StepKind categorizes an individual step in an AgentTrajectory.
type StepKind string

const (
	StepKindLLMChat       StepKind = "llm_chat"
	StepKindToolCall      StepKind = "tool_call"
	StepKindSecurityCheck StepKind = "security_check"
	StepKindWatchdog      StepKind = "watchdog"
)

// ContentCaptureMode controls privacy redaction for stored trajectories.
type ContentCaptureMode string

const (
	CaptureModeMetadataOnly ContentCaptureMode = "metadata_only"
	CaptureModeRedacted     ContentCaptureMode = "redacted"
	CaptureModeFull         ContentCaptureMode = "full"
)

// TrajectoryMetrics summarizes resource usage and error counts for a turn.
type TrajectoryMetrics struct {
	TotalInputTokens  int64 `json:"total_input_tokens"`
	TotalOutputTokens int64 `json:"total_output_tokens"`
	ToolCallCount     int   `json:"tool_call_count"`
	ToolErrorCount    int   `json:"tool_error_count"`
	WatchdogCount     int   `json:"watchdog_count"`
}

// TrajectoryStep records a single atomic event within a ReAct turn.
type TrajectoryStep struct {
	Index            int       `json:"index"`
	Iteration        int       `json:"iteration"`
	Kind             StepKind  `json:"kind"`
	SpanID           string    `json:"span_id,omitempty"`
	Model            string    `json:"model,omitempty"`
	ToolName         string    `json:"tool_name,omitempty"`
	ToolCallID       string    `json:"tool_call_id,omitempty"`
	Input            string    `json:"input,omitempty"`
	Output           string    `json:"output,omitempty"`
	InputTokens      int64     `json:"input_tokens,omitempty"`
	OutputTokens     int64     `json:"output_tokens,omitempty"`
	FinishReason     string    `json:"finish_reason,omitempty"`
	RiskLevel        string    `json:"risk_level,omitempty"`
	Sensitivity      string    `json:"sensitivity,omitempty"`
	SecurityDecision string    `json:"security_decision,omitempty"`
	Error            string    `json:"error,omitempty"`
	DurationMs       int64     `json:"duration_ms"`
	Timestamp        time.Time `json:"timestamp"`
}

// AgentTrajectory is the structured end-to-end execution record of one Agent turn.
type AgentTrajectory struct {
	ID              string             `json:"id"`
	TraceID         string             `json:"trace_id,omitempty"`
	SessionID       string             `json:"session_id,omitempty"`
	TurnID          string             `json:"turn_id,omitempty"`
	AgentName       string             `json:"agent_name,omitempty"`
	TriggerSource   string             `json:"trigger_source,omitempty"`
	Provider        string             `json:"provider,omitempty"`
	Model           string             `json:"model,omitempty"`
	Stage           string             `json:"stage,omitempty"`
	UserInput       string             `json:"user_input,omitempty"`
	UserInputHash   string             `json:"user_input_hash,omitempty"`
	UserInputLen    int                `json:"user_input_len"`
	FinalOutput     string             `json:"final_output,omitempty"`
	FinalOutputHash string             `json:"final_output_hash,omitempty"`
	FinalOutputLen  int                `json:"final_output_len"`
	ExitReason      ExitReason         `json:"exit_reason"`
	LoopCount       int                `json:"loop_count"`
	Steps           []TrajectoryStep   `json:"steps,omitempty"`
	Metrics         TrajectoryMetrics  `json:"metrics"`
	StartedAt       time.Time          `json:"started_at"`
	CompletedAt     time.Time          `json:"completed_at"`
	DurationMs      int64              `json:"duration_ms"`
	CaptureMode     ContentCaptureMode `json:"capture_mode"`
}

// TrajectoryFilter narrows ListAgentTrajectories queries.
type TrajectoryFilter struct {
	SessionID  string     `json:"session_id,omitempty"`
	TraceID    string     `json:"trace_id,omitempty"`
	ExitReason ExitReason `json:"exit_reason,omitempty"`
	Limit      int        `json:"limit,omitempty"`
}

var (
	reBearerToken = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9\-._~+/]+=*`)
	reSKToken     = regexp.MustCompile(`\bsk-[A-Za-z0-9\-_]{8,}`)
	reKeyValueSec = regexp.MustCompile(`(?i)\b(api[_-]?key|token|secret|password)\s*[:=]\s*[^\s,"'&;]+`)
)

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func maskInlineSecrets(s string) string {
	if s == "" {
		return ""
	}
	s = reBearerToken.ReplaceAllString(s, "Bearer [REDACTED:S3]")
	s = reSKToken.ReplaceAllString(s, "[REDACTED:S3]")
	s = reKeyValueSec.ReplaceAllString(s, "$1=[REDACTED:S3]")
	return s
}

// SanitizeTrajectory returns a deep copy of tr with content redacted according to mode.
// It never mutates the input trajectory.
func SanitizeTrajectory(tr *AgentTrajectory, mode ContentCaptureMode) *AgentTrajectory {
	if tr == nil {
		return nil
	}
	if mode == "" {
		mode = CaptureModeMetadataOnly
	}

	cp := *tr
	cp.CaptureMode = mode

	if cp.UserInputLen == 0 && len(tr.UserInput) > 0 {
		cp.UserInputLen = len(tr.UserInput)
	}
	if cp.UserInputHash == "" && len(tr.UserInput) > 0 {
		cp.UserInputHash = sha256Hex(tr.UserInput)
	}
	if cp.FinalOutputLen == 0 && len(tr.FinalOutput) > 0 {
		cp.FinalOutputLen = len(tr.FinalOutput)
	}
	if cp.FinalOutputHash == "" && len(tr.FinalOutput) > 0 {
		cp.FinalOutputHash = sha256Hex(tr.FinalOutput)
	}

	if len(tr.Steps) > 0 {
		cp.Steps = make([]TrajectoryStep, len(tr.Steps))
		copy(cp.Steps, tr.Steps)
	}

	switch mode {
	case CaptureModeMetadataOnly:
		cp.UserInput = ""
		cp.FinalOutput = ""
		for i := range cp.Steps {
			cp.Steps[i].Input = ""
			cp.Steps[i].Output = ""
		}
	case CaptureModeRedacted:
		cp.UserInput = maskInlineSecrets(cp.UserInput)
		cp.FinalOutput = maskInlineSecrets(cp.FinalOutput)
		for i := range cp.Steps {
			sens := strings.ToUpper(strings.TrimSpace(cp.Steps[i].Sensitivity))
			if sens == "S2" || sens == "S3" {
				marker := "[REDACTED:" + sens + "]"
				if cp.Steps[i].Input != "" {
					cp.Steps[i].Input = marker
				}
				if cp.Steps[i].Output != "" {
					cp.Steps[i].Output = marker
				}
			} else {
				cp.Steps[i].Input = maskInlineSecrets(cp.Steps[i].Input)
				cp.Steps[i].Output = maskInlineSecrets(cp.Steps[i].Output)
			}
		}
	case CaptureModeFull:
		// Keep full content as-is; hashes and lengths are already populated above.
	}

	return &cp
}
