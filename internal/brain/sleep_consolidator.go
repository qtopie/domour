package brain

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/qtopie/domour/ark/spi/cognition"
	"github.com/qtopie/domour/ark/spi/security"
)

// SleepConfig configures idle-window / periodic sleep memory consolidation.
type SleepConfig struct {
	Enabled             bool          `json:"enabled"`
	SleepInterval       time.Duration `json:"sleep_interval"`         // Default 6h
	IdleWindow          time.Duration `json:"idle_window"`            // Default 10m
	MaxEpisodesPerBatch int           `json:"max_episodes_per_batch"` // Default 12
	ReflectionTimeout   time.Duration `json:"reflection_timeout"`     // Default 90s
	PruneMinConfidence  float64       `json:"prune_min_confidence"`   // Default 0.25
	PruneMaxAge         time.Duration `json:"prune_max_age"`          // Default 30d
}

// DefaultSleepConfig returns token-frugal defaults for sleep consolidation.
func DefaultSleepConfig() SleepConfig {
	return SleepConfig{
		Enabled:             true,
		SleepInterval:       6 * time.Hour,
		IdleWindow:          10 * time.Minute,
		MaxEpisodesPerBatch: 12,
		ReflectionTimeout:   90 * time.Second,
		PruneMinConfidence:  0.25,
		PruneMaxAge:         30 * 24 * time.Hour,
	}
}

// SleepConsolidator performs Recall -> Reflect -> Consolidate & Prune during idle windows.
// Zero-Episode No-Op guardrail guarantees 0 LLM calls when no pending episodes exist.
type SleepConsolidator struct {
	cfg       SleepConfig
	store     cognition.DeepMemoryStore
	reflector BrainReflector

	mu             sync.Mutex
	lastActivityAt time.Time
	lastSleepAt    time.Time
	cancel         context.CancelFunc
	wg             sync.WaitGroup
}

// NewSleepConsolidator constructs a SleepConsolidator.
func NewSleepConsolidator(cfg SleepConfig, store cognition.DeepMemoryStore, reflector BrainReflector) *SleepConsolidator {
	if cfg.SleepInterval <= 0 {
		cfg.SleepInterval = 6 * time.Hour
	}
	if cfg.IdleWindow <= 0 {
		cfg.IdleWindow = 10 * time.Minute
	}
	if cfg.MaxEpisodesPerBatch <= 0 {
		cfg.MaxEpisodesPerBatch = 12
	}
	if cfg.ReflectionTimeout <= 0 {
		cfg.ReflectionTimeout = 90 * time.Second
	}
	if cfg.PruneMinConfidence <= 0 {
		cfg.PruneMinConfidence = 0.25
	}
	if cfg.PruneMaxAge <= 0 {
		cfg.PruneMaxAge = 30 * 24 * time.Hour
	}
	return &SleepConsolidator{
		cfg:            cfg,
		store:          store,
		reflector:      reflector,
		lastActivityAt: time.Now(),
	}
}

// TouchActivity records foreground user interaction to defer sleep consolidation until idle.
func (s *SleepConsolidator) TouchActivity() {
	s.mu.Lock()
	s.lastActivityAt = time.Now()
	s.mu.Unlock()
}

// Start launches the background sleep scheduler (non-blocking).
func (s *SleepConsolidator) Start(ctx context.Context) error {
	if !s.cfg.Enabled || s.store == nil {
		return nil
	}
	s.mu.Lock()
	if s.cancel != nil {
		s.mu.Unlock()
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.mu.Unlock()

	checkEvery := s.cfg.IdleWindow / 2
	if checkEvery < time.Minute {
		checkEvery = time.Minute
	}
	if checkEvery > 15*time.Minute {
		checkEvery = 15 * time.Minute
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(checkEvery)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				s.mu.Lock()
				idle := time.Since(s.lastActivityAt) >= s.cfg.IdleWindow
				due := s.lastSleepAt.IsZero() || time.Since(s.lastSleepAt) >= s.cfg.SleepInterval
				s.mu.Unlock()
				if idle && due {
					_, _ = s.ConsolidateOnce(runCtx)
				}
			}
		}
	}()
	return nil
}

// Stop terminates the background sleep scheduler cleanly.
func (s *SleepConsolidator) Stop() {
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
}

// ConsolidateOnce executes one Recall -> Reflect -> Consolidate & Prune cycle.
// Returns the number of episodes consolidated.
func (s *SleepConsolidator) ConsolidateOnce(ctx context.Context) (int, error) {
	if s.store == nil {
		return 0, nil
	}

	// Token-saving guardrail 1: Zero-Episode No-Op (0 LLM calls when nothing pending).
	episodes, err := s.store.ListPendingEpisodes(ctx, s.cfg.MaxEpisodesPerBatch)
	if err != nil {
		return 0, err
	}
	if len(episodes) == 0 {
		_, _ = s.store.Prune(ctx, s.cfg.PruneMinConfidence, s.cfg.PruneMaxAge)
		s.mu.Lock()
		s.lastSleepAt = time.Now()
		s.mu.Unlock()
		return 0, nil
	}

	var b strings.Builder
	b.WriteString("你是 Domour 睡眠记忆整理引擎。请从以下近期异常/纠偏经历中提炼出简短、可执行的长期经验规则（JSON 数组格式：`[{\"kind\":\"lesson\",\"scope\":\"global\",\"content\":\"...\",\"keywords\":[\"...\"],\"confidence\":0.85}]`，最多 5 条，每条不超过 120 字）：\n\n")
	epIDs := make([]string, 0, len(episodes))
	maxSens := security.SensitivityUnknown
	for _, ep := range episodes {
		epIDs = append(epIDs, ep.ID)
		maxSens = security.MaxSensitivityLevel(maxSens, security.NormalizeSensitivity(ep.Sensitivity))
		b.WriteString(fmt.Sprintf("- [%s] %s (outcome=%s)\n", ep.Category, ep.Summary, ep.Outcome))
	}

	var items []cognition.DeepMemoryItem
	if s.reflector != nil {
		refBase := ctx
		if maxSens != security.SensitivityUnknown {
			pc, _ := security.PrivacyContextFromContext(refBase)
			pc.RequiredLevel = security.MaxSensitivityLevel(pc.RequiredLevel, maxSens)
			if pc.Source == "" {
				pc.Source = "sleep_consolidator"
			}
			refBase = security.WithPrivacyContext(refBase, pc)
		}
		refCtx, cancel := context.WithTimeout(refBase, s.cfg.ReflectionTimeout)
		raw, refErr := s.reflector.Reflect(refCtx, "domour-sleep-consolidate", b.String())
		cancel()
		if refErr != nil {
			slog.WarnContext(ctx, "[SleepConsolidator] reflection failed", "error", refErr)
			return 0, refErr
		}
		items = parseSleepMemories(raw, epIDs)
	}

	now := time.Now()
	for _, item := range items {
		if strings.TrimSpace(item.Content) == "" {
			continue
		}
		if item.Kind == "" {
			item.Kind = "lesson"
		}
		if item.Scope == "" {
			item.Scope = "global"
		}
		if item.Confidence <= 0 {
			item.Confidence = 0.75
		}
		if maxSens != security.SensitivityUnknown {
			itemSens := security.NormalizeSensitivity(item.Sensitivity)
			item.Sensitivity = string(security.MaxSensitivityLevel(itemSens, maxSens))
		}
		item.UpdatedAt = now
		item.SourceIDs = epIDs
		_ = s.store.UpsertMemory(ctx, item)
	}

	if err := s.store.MarkEpisodesConsolidated(ctx, epIDs); err != nil {
		return 0, err
	}
	_, _ = s.store.Prune(ctx, s.cfg.PruneMinConfidence, s.cfg.PruneMaxAge)

	s.mu.Lock()
	s.lastSleepAt = now
	s.mu.Unlock()
	return len(epIDs), nil
}

func parseSleepMemories(raw string, sourceIDs []string) []cognition.DeepMemoryItem {
	start := strings.Index(raw, "[")
	end := strings.LastIndex(raw, "]")
	if start >= 0 && end > start {
		var parsed []cognition.DeepMemoryItem
		if err := json.Unmarshal([]byte(raw[start:end+1]), &parsed); err == nil && len(parsed) > 0 {
			return parsed
		}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	return []cognition.DeepMemoryItem{{
		Kind:       "lesson",
		Scope:      "global",
		Content:    trimmed,
		Confidence: 0.7,
		SourceIDs:  sourceIDs,
	}}
}
