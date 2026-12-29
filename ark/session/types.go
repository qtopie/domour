package session

import (
	"context"
	"time"

	"github.com/qtopie/domour/ark/spi/security"
)

// Message represents a single message in the conversation history.
type Message struct {
	Role        string `json:"role"` // "user" or "assistant"
	Content     string `json:"content"`
	Time        int64  `json:"time"`
	Seq         int32  `json:"seq,omitempty"`
	Provider    string `json:"provider,omitempty"`
	Model       string `json:"model,omitempty"`
	Sensitivity string `json:"sensitivity,omitempty"`
}

// ProviderStat tracks per-provider usage metrics for a session.
type ProviderStat struct {
	TokenUsed      int64 `json:"token_used"`
	CallCount      int   `json:"call_count"`
	QuotaExhausted bool  `json:"quota_exhausted"`
}

// Session represents a conversation session, including its history and metadata.
type Session struct {
	ID               string                   `json:"id"`
	UserID           string                   `json:"user_id"`
	Workspace        string                   `json:"workspace,omitempty"`
	ActiveProvider     string                   `json:"active_provider,omitempty"`
	ActiveModel        string                   `json:"active_model,omitempty"`
	PrivacyLevel       string                   `json:"privacy_level,omitempty"`
	MaxSensitivitySeen string                   `json:"max_sensitivity_seen,omitempty"`
	MemorySummary      string                   `json:"memory_summary,omitempty"`
	CompressedSeqMax int32                    `json:"compressed_seq_max,omitempty"`
	History          []Message                `json:"history"` // Active conversation history
	ProviderStats    map[string]*ProviderStat `json:"provider_stats,omitempty"`
	CreatedAt        time.Time                `json:"created_at"`
	UpdatedAt        time.Time                `json:"updated_at"`
}

// EffectiveSensitivity returns the user's explicit session PrivacyLevel only.
// Per-tool / per-data-access sensitivity is enforced dynamically per turn and tagged on individual messages
// rather than permanently locking the entire session via MaxSensitivitySeen.
func (s Session) EffectiveSensitivity() security.SensitivityLevel {
	return security.NormalizeSensitivity(s.PrivacyLevel)
}

// TaintSensitivity monotonically raises MaxSensitivitySeen when level exceeds the current taint.
// It never downgrades an existing taint. Returns true iff MaxSensitivitySeen was raised.
func (s *Session) TaintSensitivity(level security.SensitivityLevel) bool {
	if s == nil {
		return false
	}
	norm := security.NormalizeSensitivity(string(level))
	if norm == security.SensitivityUnknown {
		return false
	}
	cur := security.NormalizeSensitivity(s.MaxSensitivitySeen)
	if norm.Rank() > cur.Rank() {
		s.MaxSensitivitySeen = string(norm)
		return true
	}
	return false
}

// SessionStore handles session persistence and conversation history lookup.
type SessionStore interface {
	GetSession(ctx context.Context, sessionID string) (Session, error)
	SaveSession(ctx context.Context, sess Session) error
	AppendHistory(ctx context.Context, sessionID string, msg Message) error
	GetHistory(ctx context.Context, sessionID string) ([]Message, error)
	ListSessions(ctx context.Context) ([]Session, error)
	Close() error
}

// Store is an alias for SessionStore to keep usages clean.
type Store = SessionStore

// SessionLocker provides a lock interface for session-based request serialization.
type SessionLocker interface {
	Lock(ctx context.Context, sessionID string) (unlock func(), err error)
}
