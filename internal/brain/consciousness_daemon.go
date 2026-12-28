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

// BrainReflector executes bounded cognitive reflection on an isolated session.
type BrainReflector interface {
	Reflect(ctx context.Context, sessionID string, prompt string) (string, error)
}

// ConsciousnessConfig configures the awake introspection patrol loop.
type ConsciousnessConfig struct {
	Enabled           bool          `json:"enabled"`
	PatrolInterval    time.Duration `json:"patrol_interval"`    // Default 30s
	FailureThreshold  int           `json:"failure_threshold"`  // Default 2
	Cooldown          time.Duration `json:"cooldown"`           // Default 15m
	ReflectionTimeout time.Duration `json:"reflection_timeout"` // Default 60s
}

// DefaultConsciousnessConfig returns recommended defaults for awake introspection.
func DefaultConsciousnessConfig() ConsciousnessConfig {
	return ConsciousnessConfig{
		Enabled:           true,
		PatrolInterval:    30 * time.Second,
		FailureThreshold:  2,
		Cooldown:          15 * time.Minute,
		ReflectionTimeout: 60 * time.Second,
	}
}

type incidentState struct {
	ConsecutiveFail int
	FirstSeenAt     time.Time
	LastTriggeredAt time.Time
	InFlight        bool
}

// ConsciousnessDaemon implements Domour's native awake introspection loop:
// SensorProbes -> Edge-Triggered State Machine -> Cerebellum ReflexHandlers -> Cerebrum Slow Reflection.
type ConsciousnessDaemon struct {
	cfg cfgHolder

	mu        sync.RWMutex
	probes    []cognition.SensorProbe
	reflexes  []cognition.ReflexHandler
	sink      cognition.NotificationSink
	gate      cognition.ApprovalGate
	reflector BrainReflector
	memory    cognition.DeepMemoryStore

	stateMu   sync.Mutex
	incidents map[string]*incidentState

	runMu  sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type cfgHolder struct {
	mu  sync.RWMutex
	val ConsciousnessConfig
}

// NewConsciousnessDaemon creates an awake introspection daemon.
func NewConsciousnessDaemon(cfg ConsciousnessConfig) *ConsciousnessDaemon {
	if cfg.PatrolInterval <= 0 {
		cfg.PatrolInterval = 30 * time.Second
	}
	if cfg.FailureThreshold <= 0 {
		cfg.FailureThreshold = 2
	}
	if cfg.Cooldown <= 0 {
		cfg.Cooldown = 15 * time.Minute
	}
	if cfg.ReflectionTimeout <= 0 {
		cfg.ReflectionTimeout = 60 * time.Second
	}
	d := &ConsciousnessDaemon{
		incidents: make(map[string]*incidentState),
	}
	d.cfg.val = cfg
	return d
}

func (d *ConsciousnessDaemon) AddProbe(p cognition.SensorProbe) {
	if p == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.probes = append(d.probes, p)
}

func (d *ConsciousnessDaemon) AddReflexHandler(h cognition.ReflexHandler) {
	if h == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reflexes = append(d.reflexes, h)
}

func (d *ConsciousnessDaemon) SetNotificationSink(s cognition.NotificationSink) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sink = s
}

func (d *ConsciousnessDaemon) SetApprovalGate(g cognition.ApprovalGate) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.gate = g
}

func (d *ConsciousnessDaemon) SetReflector(r BrainReflector) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reflector = r
}

func (d *ConsciousnessDaemon) SetMemoryStore(m cognition.DeepMemoryStore) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.memory = m
}

// Start launches the background periodic patrol loop.
func (d *ConsciousnessDaemon) Start(ctx context.Context) error {
	d.cfg.mu.RLock()
	cfg := d.cfg.val
	d.cfg.mu.RUnlock()
	if !cfg.Enabled {
		return nil
	}

	d.runMu.Lock()
	if d.cancel != nil {
		d.runMu.Unlock()
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	d.cancel = cancel
	d.runMu.Unlock()

	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		ticker := time.NewTicker(cfg.PatrolInterval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				d.PatrolOnce(runCtx)
			}
		}
	}()
	return nil
}

// Stop stops the background patrol loop and waits for completion.
func (d *ConsciousnessDaemon) Stop() {
	d.runMu.Lock()
	cancel := d.cancel
	d.cancel = nil
	d.runMu.Unlock()
	if cancel != nil {
		cancel()
	}
	d.wg.Wait()
}

// PatrolOnce runs one synchronous sweep across all registered SensorProbes.
func (d *ConsciousnessDaemon) PatrolOnce(ctx context.Context) {
	d.mu.RLock()
	probes := append([]cognition.SensorProbe(nil), d.probes...)
	d.mu.RUnlock()

	if len(probes) == 0 {
		return
	}

	d.cfg.mu.RLock()
	cfg := d.cfg.val
	d.cfg.mu.RUnlock()

	seen := make(map[string]cognition.SensoryAnomaly)
	for _, p := range probes {
		if ctx.Err() != nil {
			return
		}
		anomalies, err := p.Probe(ctx)
		if err != nil {
			slog.WarnContext(ctx, "[Consciousness] sensor probe error", "probe", p.Name(), "error", err)
			continue
		}
		for _, a := range anomalies {
			if a.ID == "" {
				continue
			}
			if a.ObservedAt.IsZero() {
				a.ObservedAt = time.Now()
			}
			seen[a.ID] = a
		}
	}

	now := time.Now()
	var toHandle []cognition.SensoryAnomaly

	d.stateMu.Lock()
	// Reset cleared incidents (edge-trigger re-arm)
	for id, st := range d.incidents {
		if _, stillActive := seen[id]; !stillActive && !st.InFlight {
			delete(d.incidents, id)
		}
	}
	// Advance failure counters and select eligible incidents
	for id, anomaly := range seen {
		st, ok := d.incidents[id]
		if !ok {
			st = &incidentState{FirstSeenAt: now}
			d.incidents[id] = st
		}
		st.ConsecutiveFail++
		if st.ConsecutiveFail < cfg.FailureThreshold {
			continue
		}
		if st.InFlight {
			continue
		}
		if !st.LastTriggeredAt.IsZero() && now.Sub(st.LastTriggeredAt) < cfg.Cooldown {
			continue
		}
		st.InFlight = true
		st.LastTriggeredAt = now
		toHandle = append(toHandle, anomaly)
	}
	d.stateMu.Unlock()

	for _, anomaly := range toHandle {
		d.handleAnomaly(ctx, anomaly, cfg)
		d.stateMu.Lock()
		if st, ok := d.incidents[anomaly.ID]; ok {
			st.InFlight = false
		}
		d.stateMu.Unlock()
	}
}

func (d *ConsciousnessDaemon) handleAnomaly(ctx context.Context, anomaly cognition.SensoryAnomaly, cfg ConsciousnessConfig) {
	d.mu.RLock()
	reflexes := append([]cognition.ReflexHandler(nil), d.reflexes...)
	sink := d.sink
	gate := d.gate
	reflector := d.reflector
	mem := d.memory
	d.mu.RUnlock()

	// 1. Cerebellum Fast Reflex pathway
	var lastAction string
	for _, rh := range reflexes {
		if !rh.CanHandle(anomaly) {
			continue
		}
		out, err := rh.Handle(ctx, anomaly)
		if err != nil {
			slog.WarnContext(ctx, "[Consciousness] reflex handler error", "handler", rh.Name(), "anomaly_id", anomaly.ID, "error", err)
			continue
		}
		if out != nil && out.Handled {
			lastAction = out.ActionTaken
			if out.Resolved {
				d.recordEpisode(ctx, mem, anomaly, "cerebellum_reflex", out.ActionTaken)
				d.emitNotification(ctx, sink, cognition.NotificationEvent{
					IncidentID: anomaly.ID,
					Title:      fmt.Sprintf("小脑自愈成功: %s", anomaly.ID),
					Severity:   anomaly.Severity,
					Pathway:    "cerebellum_reflex",
					Summary:    fmt.Sprintf("%s -> 已自动处置: %s", anomaly.Summary, out.ActionTaken),
				})
				return
			}
		}
	}

	// 2. Escalate unresolved Critical anomalies to Cerebrum Slow Reflection (isolated session)
	if anomaly.Severity != cognition.SeverityCritical || reflector == nil {
		return
	}

	refCtx, cancel := context.WithTimeout(ctx, cfg.ReflectionTimeout)
	defer cancel()
	if rawSens, ok := anomaly.Details["sensitivity"].(string); ok {
		if sens := security.NormalizeSensitivity(rawSens); sens != security.SensitivityUnknown {
			pc, _ := security.PrivacyContextFromContext(refCtx)
			pc.RequiredLevel = security.MaxSensitivityLevel(pc.RequiredLevel, sens)
			if pc.Source == "" {
				pc.Source = "consciousness_daemon"
			}
			refCtx = security.WithPrivacyContext(refCtx, pc)
		}
	}

	prompt := fmt.Sprintf(
		"系统自省巡检发现严重异常且快反射未能解决。\n异常ID: %s\n来源: %s\n摘要: %s\n已尝试动作: %s\n"+
			"请简明给出根因判断与安全建议。若必须执行高危变更（如重启服务/清理数据），请附带一行 JSON：`{\"proposal\":{\"title\":\"...\",\"description\":\"...\",\"action\":\"...\"}}`。",
		anomaly.ID, anomaly.Source, anomaly.Summary, lastAction,
	)
	sessionID := "domour-introspect-" + sanitizeSessionToken(anomaly.ID)
	analysis, err := reflector.Reflect(refCtx, sessionID, prompt)
	if err != nil {
		slog.WarnContext(ctx, "[Consciousness] cerebrum reflection failed", "anomaly_id", anomaly.ID, "error", err)
		return
	}

	approvalTaskID := ""
	if gate != nil {
		if prop := extractProposal(anomaly.ID, analysis); prop != nil {
			if tid, gateErr := gate.RequestApproval(refCtx, *prop); gateErr == nil {
				approvalTaskID = tid
			} else {
				slog.WarnContext(ctx, "[Consciousness] approval gate failed", "anomaly_id", anomaly.ID, "error", gateErr)
			}
		}
	}

	d.recordEpisode(ctx, mem, anomaly, "cerebrum_reflection", analysis)
	d.emitNotification(ctx, sink, cognition.NotificationEvent{
		IncidentID:     anomaly.ID,
		Title:          fmt.Sprintf("系统异常诊断: %s", anomaly.ID),
		Severity:       anomaly.Severity,
		Pathway:        "cerebrum_reflection",
		Summary:        strings.TrimSpace(analysis),
		ApprovalTaskID: approvalTaskID,
	})
}

func (d *ConsciousnessDaemon) recordEpisode(ctx context.Context, mem cognition.DeepMemoryStore, anomaly cognition.SensoryAnomaly, pathway, outcome string) {
	if mem == nil {
		return
	}
	_ = mem.SaveEpisode(ctx, cognition.Episode{
		ID:       fmt.Sprintf("ep-anom-%s-%d", sanitizeSessionToken(anomaly.ID), time.Now().UnixNano()),
		Category: "anomaly",
		Summary:  fmt.Sprintf("[%s] %s: %s", anomaly.Severity, anomaly.ID, anomaly.Summary),
		Outcome:  fmt.Sprintf("%s: %s", pathway, outcome),
		Metadata: map[string]interface{}{
			"pathway":  pathway,
			"severity": string(anomaly.Severity),
		},
		CreatedAt: time.Now(),
	})
}

func (d *ConsciousnessDaemon) emitNotification(ctx context.Context, sink cognition.NotificationSink, ev cognition.NotificationEvent) {
	if sink == nil {
		return
	}
	nCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := sink.Notify(nCtx, ev); err != nil {
		slog.WarnContext(ctx, "[Consciousness] notification failed", "incident_id", ev.IncidentID, "error", err)
	}
}

func extractProposal(incidentID, text string) *cognition.RemediationProposal {
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start < 0 || end <= start {
		return nil
	}
	var wrapper struct {
		Proposal *cognition.RemediationProposal `json:"proposal"`
	}
	if err := json.Unmarshal([]byte(text[start:end+1]), &wrapper); err != nil || wrapper.Proposal == nil {
		return nil
	}
	if wrapper.Proposal.Action == "" {
		return nil
	}
	wrapper.Proposal.IncidentID = incidentID
	return wrapper.Proposal
}

func sanitizeSessionToken(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}
