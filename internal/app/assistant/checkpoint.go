package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/qtopie/domour/ark/session"
	"github.com/qtopie/domour/ark/spi/cognition"
	appconfig "github.com/qtopie/domour/internal/config"
	"github.com/qtopie/domour/internal/engine"
)

// SessionCheckpoint captures persisted progress before resetting redundant conversation history.
type SessionCheckpoint struct {
	SessionID string    `json:"session_id"`
	Workspace string    `json:"workspace,omitempty"`
	Goal      string    `json:"goal"`
	Reason    string    `json:"reason"`
	Summary   string    `json:"summary"`
	Turns     int       `json:"turns"`
	CreatedAt time.Time `json:"created_at"`
}

func shouldTriggerSessionCheckpoint(policy cognition.ModeExecutionPolicy, turns int, elapsed time.Duration) (bool, string) {
	if policy.MaxTurnsBeforeReset > 0 && turns >= policy.MaxTurnsBeforeReset {
		return true, "max_turns_reached"
	}
	if policy.SessionResetDuration > 0 && elapsed >= policy.SessionResetDuration {
		return true, "reset_duration_reached"
	}
	return false, ""
}

func sanitizeCheckpointID(id string) string {
	s := strings.TrimSpace(id)
	if s == "" {
		return "session"
	}
	replacer := strings.NewReplacer("/", "_", "\\", "_", " ", "_", "..", "_")
	return replacer.Replace(s)
}

func writeSessionCheckpoint(workspace string, cp SessionCheckpoint) (string, error) {
	ws := strings.TrimSpace(workspace)
	var dir string
	if ws != "" {
		dir = filepath.Join(ws, ".domour", "checkpoints")
	} else {
		dir = filepath.Join(os.TempDir(), "domour-checkpoints")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create checkpoint dir: %w", err)
	}

	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}
	name := fmt.Sprintf("%s-%d.json", sanitizeCheckpointID(cp.SessionID), cp.CreatedAt.UnixNano())
	targetPath := filepath.Join(dir, name)
	tmpPath := targetPath + ".tmp"

	data, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal checkpoint: %w", err)
	}
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		return "", fmt.Errorf("write checkpoint temp file: %w", err)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", fmt.Errorf("rename checkpoint file: %w", err)
	}
	return targetPath, nil
}

func truncateRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "..."
}

func (s *AssistantService) resolveModePolicy(stage string) cognition.ModeExecutionPolicy {
	cfg, _ := appconfig.LoadDomourConfig()
	return engine.ResolveModeExecutionPolicy(stage, nil, cfg.ExecutionPolicies, s.executionPolicies, 0)
}

// CheckpointAndResetSession persists a checkpoint artifact and resets session history under SessionLocker.
// Callers already holding Locker() for sessionID (such as gRPC Autopilot) must use checkpointAndResetSessionUnlocked.
func (s *AssistantService) CheckpointAndResetSession(ctx context.Context, sessionID, workspace, goal, summary, reason string) (string, error) {
	unlock, err := s.Locker().Lock(ctx, sessionID)
	if err != nil {
		return "", err
	}
	defer unlock()
	return s.checkpointAndResetSessionUnlocked(ctx, sessionID, workspace, goal, summary, reason)
}

func (s *AssistantService) checkpointAndResetSessionUnlocked(ctx context.Context, sessionID, workspace, goal, summary, reason string) (string, error) {
	var sess session.Session
	if s.store != nil {
		loaded, err := s.GetSession(ctx, sessionID)
		if err != nil {
			return "", fmt.Errorf("get session for checkpoint: %w", err)
		}
		sess = loaded
	} else {
		sess = session.Session{
			ID:        sessionID,
			Workspace: strings.TrimSpace(workspace),
		}
	}

	effectiveWS := strings.TrimSpace(workspace)
	if effectiveWS == "" {
		effectiveWS = strings.TrimSpace(sess.Workspace)
	}

	cp := SessionCheckpoint{
		SessionID: sessionID,
		Workspace: effectiveWS,
		Goal:      strings.TrimSpace(goal),
		Reason:    strings.TrimSpace(reason),
		Summary:   truncateRunes(summary, 1000),
		Turns:     len(sess.History),
		CreatedAt: time.Now().UTC(),
	}

	cpPath, err := writeSessionCheckpoint(effectiveWS, cp)
	if err != nil {
		return "", err
	}

	handoff := fmt.Sprintf("[Checkpoint %s | reason=%s] Goal: %s\nSummary: %s", cpPath, cp.Reason, truncateRunes(cp.Goal, 200), cp.Summary)
	sess.History = nil
	sess.MemorySummary = handoff
	sess.Workspace = effectiveWS

	if s.store != nil {
		if err := s.store.SaveSession(ctx, sess); err != nil {
			return "", fmt.Errorf("save reset session: %w", err)
		}
	}
	return cpPath, nil
}
