package brain

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/qtopie/domour/ark/spi/cognition"
)

type memorySnapshot struct {
	Episodes []cognition.Episode        `json:"episodes,omitempty"`
	Memories []cognition.DeepMemoryItem `json:"memories,omitempty"`
}

// InMemoryDeepMemoryStore is a zero-dependency standalone implementation of cognition.DeepMemoryStore,
// optionally backed by an atomic JSON snapshot file.
type InMemoryDeepMemoryStore struct {
	mu       sync.RWMutex
	episodes map[string]cognition.Episode
	epOrder  []string
	memories map[string]cognition.DeepMemoryItem
	filePath string
}

// NewInMemoryDeepMemoryStore creates an in-memory DeepMemoryStore.
func NewInMemoryDeepMemoryStore() *InMemoryDeepMemoryStore {
	return &InMemoryDeepMemoryStore{
		episodes: make(map[string]cognition.Episode),
		memories: make(map[string]cognition.DeepMemoryItem),
	}
}

// NewFileDeepMemoryStore creates a DeepMemoryStore persisted to path (loaded if present).
func NewFileDeepMemoryStore(path string) *InMemoryDeepMemoryStore {
	s := NewInMemoryDeepMemoryStore()
	s.filePath = path
	s.loadFromFile()
	return s
}

func (s *InMemoryDeepMemoryStore) loadFromFile() {
	if s.filePath == "" {
		return
	}
	data, err := os.ReadFile(s.filePath)
	if err != nil || len(data) == 0 {
		return
	}
	var snap memorySnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return
	}
	for _, ep := range snap.Episodes {
		if ep.ID != "" {
			s.episodes[ep.ID] = ep
			s.epOrder = append(s.epOrder, ep.ID)
		}
	}
	for _, m := range snap.Memories {
		if m.ID != "" {
			s.memories[m.ID] = m
		}
	}
}

func (s *InMemoryDeepMemoryStore) saveToFileLocked() {
	if s.filePath == "" {
		return
	}
	snap := memorySnapshot{
		Episodes: make([]cognition.Episode, 0, len(s.epOrder)),
		Memories: make([]cognition.DeepMemoryItem, 0, len(s.memories)),
	}
	for _, id := range s.epOrder {
		if ep, ok := s.episodes[id]; ok {
			snap.Episodes = append(snap.Episodes, ep)
		}
	}
	for _, m := range s.memories {
		snap.Memories = append(snap.Memories, m)
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(s.filePath), 0o755)
	tmp := s.filePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err == nil {
		_ = os.Rename(tmp, s.filePath)
	}
}

func (s *InMemoryDeepMemoryStore) SaveEpisode(_ context.Context, ep cognition.Episode) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ep.ID == "" {
		ep.ID = time.Now().Format("20060102150405.000000000")
	}
	if ep.CreatedAt.IsZero() {
		ep.CreatedAt = time.Now()
	}
	if _, exists := s.episodes[ep.ID]; !exists {
		s.epOrder = append(s.epOrder, ep.ID)
	}
	s.episodes[ep.ID] = ep
	s.saveToFileLocked()
	return nil
}

func (s *InMemoryDeepMemoryStore) ListPendingEpisodes(_ context.Context, limit int) ([]cognition.Episode, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []cognition.Episode
	for _, id := range s.epOrder {
		ep, ok := s.episodes[id]
		if !ok || ep.Consolidated {
			continue
		}
		out = append(out, ep)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (s *InMemoryDeepMemoryStore) MarkEpisodesConsolidated(_ context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		if ep, ok := s.episodes[id]; ok {
			ep.Consolidated = true
			s.episodes[id] = ep
		}
	}
	s.saveToFileLocked()
	return nil
}

func (s *InMemoryDeepMemoryStore) UpsertMemory(_ context.Context, item cognition.DeepMemoryItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if item.ID == "" {
		item.ID = time.Now().Format("mem-20060102150405.000000000")
	}
	if item.Scope == "" {
		item.Scope = "global"
	}
	if item.UpdatedAt.IsZero() {
		item.UpdatedAt = time.Now()
	}
	// Deduplicate by normalized content within the same scope if a different ID is supplied.
	norm := strings.ToLower(strings.TrimSpace(item.Content))
	for existingID, existing := range s.memories {
		if existing.Scope == item.Scope && strings.ToLower(strings.TrimSpace(existing.Content)) == norm && existingID != item.ID {
			if item.Confidence > existing.Confidence {
				existing.Confidence = item.Confidence
			}
			if item.Status != "" {
				existing.Status = item.Status
			}
			if !item.ExpiresAt.IsZero() {
				existing.ExpiresAt = item.ExpiresAt
			}
			existing.UpdatedAt = item.UpdatedAt
			existing.SourceIDs = append(existing.SourceIDs, item.SourceIDs...)
			s.memories[existingID] = existing
			s.saveToFileLocked()
			return nil
		}
	}
	s.memories[item.ID] = item
	s.saveToFileLocked()
	return nil
}

func (s *InMemoryDeepMemoryStore) Recall(_ context.Context, query string, scope string, topK int) ([]cognition.DeepMemoryItem, error) {
	if topK <= 0 {
		topK = 3
	}
	qTokens := tokenizeMemoryText(query)
	if len(qTokens) == 0 {
		return nil, nil
	}

	type scored struct {
		item  cognition.DeepMemoryItem
		score float64
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	var matches []scored
	for _, m := range s.memories {
		if m.Status == cognition.MemoryStatusRejected {
			continue
		}
		if !m.ExpiresAt.IsZero() && now.After(m.ExpiresAt) {
			continue
		}
		if m.Scope != "" && m.Scope != "global" && scope != "" && m.Scope != scope {
			continue
		}
		sc := scoreMemoryMatch(qTokens, m)
		if sc <= 0 {
			continue
		}
		matches = append(matches, scored{item: m, score: sc})
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score != matches[j].score {
			return matches[i].score > matches[j].score
		}
		return matches[i].item.UpdatedAt.After(matches[j].item.UpdatedAt)
	})

	if len(matches) > topK {
		matches = matches[:topK]
	}

	out := make([]cognition.DeepMemoryItem, 0, len(matches))
	for _, m := range matches {
		item := m.item
		item.HitCount++
		item.LastRecalled = now
		s.memories[item.ID] = item
		out = append(out, item)
	}
	if len(out) > 0 {
		s.saveToFileLocked()
	}
	return out, nil
}

func (s *InMemoryDeepMemoryStore) Prune(_ context.Context, minConfidence float64, maxAge time.Duration) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	pruned := 0
	for id, m := range s.memories {
		isRejected := m.Status == cognition.MemoryStatusRejected
		isExpired := !m.ExpiresAt.IsZero() && now.After(m.ExpiresAt)
		tooLow := m.Confidence < minConfidence
		tooOld := maxAge > 0 && now.Sub(m.UpdatedAt) > maxAge && m.HitCount == 0
		if isRejected || isExpired || tooLow || tooOld {
			delete(s.memories, id)
			pruned++
		}
	}
	if pruned > 0 {
		s.saveToFileLocked()
	}
	return pruned, nil
}

func tokenizeMemoryText(text string) map[string]struct{} {
	tokens := make(map[string]struct{})
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return tokens
	}
	fields := strings.FieldsFunc(lower, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '-' && r != '_' && r != '.'
	})
	for _, f := range fields {
		if len(f) >= 2 {
			tokens[f] = struct{}{}
		}
	}
	// Also add CJK bigrams for Chinese queries/content without spaces.
	var cjk []rune
	for _, r := range lower {
		if unicode.Is(unicode.Han, r) {
			cjk = append(cjk, r)
		}
	}
	for i := 0; i+1 < len(cjk); i++ {
		tokens[string(cjk[i:i+2])] = struct{}{}
	}
	return tokens
}

func scoreMemoryMatch(qTokens map[string]struct{}, item cognition.DeepMemoryItem) float64 {
	itemTokens := tokenizeMemoryText(item.Content + " " + strings.Join(item.Keywords, " "))
	if len(itemTokens) == 0 {
		return 0
	}
	overlap := 0
	for qt := range qTokens {
		if _, ok := itemTokens[qt]; ok {
			overlap++
		}
	}
	if overlap == 0 {
		return 0
	}
	conf := item.Confidence
	if conf <= 0 {
		conf = 0.5
	}
	score := float64(overlap) * conf
	if item.Status == cognition.MemoryStatusVerified {
		score *= 1.15
	}
	return score
}
