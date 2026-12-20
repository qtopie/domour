package db

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/qtopie/domour/ark/session"
)

const (
	defaultFileStorePath = "sessions"
	defaultSessionTTL    = 7 * 24 * time.Hour
)

// FileStore persists each session as an atomic JSON file on disk, surviving restarts
// without mmap/SIGBUS risks or single-process database locks.
type FileStore struct {
	mu  sync.RWMutex
	dir string
	ttl time.Duration
}

// NewFileStore opens or creates a file-backed JSON session store.
// If dir is empty, defaults to ~/.domour/data/sessions.
func NewFileStore(dir string) (*FileStore, error) {
	if strings.TrimSpace(dir) == "" {
		homeDir, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("get home dir: %w", err)
		}
		dir = filepath.Join(homeDir, ".domour", "data", defaultFileStorePath)
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir session store: %w", err)
	}

	s := &FileStore{
		dir: dir,
		ttl: defaultSessionTTL,
	}
	s.cleanupExpired()
	return s, nil
}

func (s *FileStore) sessionPath(sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	return filepath.Join(s.dir, hex.EncodeToString(sum[:])+".json")
}

func (s *FileStore) isExpired(sess session.Session) bool {
	return s.ttl > 0 && !sess.UpdatedAt.IsZero() && time.Since(sess.UpdatedAt) > s.ttl
}

func (s *FileStore) readSessionLocked(sessionID string) (session.Session, bool, error) {
	path := s.sessionPath(sessionID)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return emptySession(sessionID), false, nil
		}
		return session.Session{}, false, fmt.Errorf("read session %s: %w", sessionID, err)
	}

	var sess session.Session
	if err := json.Unmarshal(data, &sess); err != nil {
		return session.Session{}, false, fmt.Errorf("decode session %s: %w", sessionID, err)
	}
	if s.isExpired(sess) {
		_ = os.Remove(path)
		return emptySession(sessionID), false, nil
	}
	return sess, true, nil
}

func (s *FileStore) writeSessionLocked(sess session.Session) error {
	sess.UpdatedAt = time.Now()
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = sess.UpdatedAt
	}
	data, err := json.Marshal(sess)
	if err != nil {
		return fmt.Errorf("encode session %s: %w", sess.ID, err)
	}

	tmp, err := os.CreateTemp(s.dir, ".tmp-session-*.json")
	if err != nil {
		return fmt.Errorf("create temp session file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp session file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp session file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp session file: %w", err)
	}

	if err := os.Rename(tmpPath, s.sessionPath(sess.ID)); err != nil {
		return fmt.Errorf("rename session file: %w", err)
	}
	cleanup = false
	return nil
}

func (s *FileStore) GetSession(_ context.Context, sessionID string) (session.Session, error) {
	if s == nil {
		return emptySession(sessionID), nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	sess, _, err := s.readSessionLocked(sessionID)
	if err != nil {
		return session.Session{}, err
	}
	return sess, nil
}

func (s *FileStore) SaveSession(_ context.Context, sess session.Session) error {
	if s == nil {
		return fmt.Errorf("file store not initialized")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeSessionLocked(sess)
}

func (s *FileStore) AppendHistory(_ context.Context, sessionID string, msg session.Message) error {
	if s == nil {
		return fmt.Errorf("file store not initialized")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	sess, _, err := s.readSessionLocked(sessionID)
	if err != nil {
		return err
	}
	if sess.ID == "" {
		sess.ID = sessionID
	}

	if msg.Seq == 0 {
		var maxSeq int32
		for _, m := range sess.History {
			if m.Seq > maxSeq {
				maxSeq = m.Seq
			}
		}
		if sess.CompressedSeqMax > maxSeq {
			maxSeq = sess.CompressedSeqMax
		}
		msg.Seq = maxSeq + 1
	}

	sess.History = append(sess.History, msg)
	return s.writeSessionLocked(sess)
}

func (s *FileStore) GetHistory(ctx context.Context, sessionID string) ([]session.Message, error) {
	sess, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	result := make([]session.Message, len(sess.History))
	copy(result, sess.History)
	return result, nil
}

func (s *FileStore) ListSessions(_ context.Context) ([]session.Session, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("read session dir: %w", err)
	}

	var list []session.Session
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || strings.HasPrefix(entry.Name(), ".tmp-") {
			continue
		}
		path := filepath.Join(s.dir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var sess session.Session
		if err := json.Unmarshal(data, &sess); err != nil {
			continue
		}
		if s.isExpired(sess) {
			_ = os.Remove(path)
			continue
		}
		list = append(list, sess)
	}
	return list, nil
}

func (s *FileStore) Close() error {
	return nil
}

func (s *FileStore) cleanupExpired() {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(s.dir, entry.Name())
		if strings.HasPrefix(entry.Name(), ".tmp-") {
			_ = os.Remove(path)
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var sess session.Session
		if err := json.Unmarshal(data, &sess); err != nil {
			continue
		}
		if s.isExpired(sess) {
			_ = os.Remove(path)
		}
	}
}

func emptySession(sessionID string) session.Session {
	return session.Session{
		ID:        sessionID,
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
}
