package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/qtopie/domour/ark/schema"
	"github.com/qtopie/domour/ark/spi/capability"
)

// ScheduleType indicates whether a schedule is one-shot or recurring cron.
type ScheduleType = capability.ScheduleType

const (
	ScheduleTypeTimer = capability.ScheduleTypeTimer
	ScheduleTypeCron  = capability.ScheduleTypeCron
)

// ScheduleCreateRequest describes a timer or cron schedule to create.
type ScheduleCreateRequest = capability.ScheduleCreateRequest

// ScheduleInfo summarizes an active or completed schedule.
type ScheduleInfo = capability.ScheduleInfo

// ScheduleEvent is emitted whenever a schedule fires.
type ScheduleEvent = capability.ScheduleEvent

// ScheduleTriggerHandler receives notifications when a schedule fires.
type ScheduleTriggerHandler = capability.ScheduleTriggerHandler

// Scheduler abstracts one-shot timers and cron schedules so hosts
// (e.g. cosmos-star) can plug in persistent scheduling.
type Scheduler = capability.Scheduler

type localScheduleEntry struct {
	mu      sync.Mutex
	info    ScheduleInfo
	session string
	cron    *cronSpec
	stopCh  chan struct{}
	stopped bool
}

// LocalScheduler is the default in-process Scheduler implementation.
type LocalScheduler struct {
	mu      sync.Mutex
	seq     atomic.Uint64
	entries map[string]*localScheduleEntry
	closed  bool
	onFire  ScheduleTriggerHandler
}

// NewLocalScheduler creates a new in-process LocalScheduler.
func NewLocalScheduler(onFire ScheduleTriggerHandler) *LocalScheduler {
	return &LocalScheduler{
		entries: make(map[string]*localScheduleEntry),
		onFire:  onFire,
	}
}

// SetTriggerHandler updates the callback invoked when schedules fire.
func (s *LocalScheduler) SetTriggerHandler(onFire ScheduleTriggerHandler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onFire = onFire
}

// HasTriggerHandler reports whether a trigger callback is currently configured.
func (s *LocalScheduler) HasTriggerHandler() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.onFire != nil
}

// WithScheduler injects a custom Scheduler to replace the default LocalScheduler.
func WithScheduler(sched Scheduler) ManagerOption {
	return func(m *Manager) {
		m.scheduler = sched
	}
}

// WithScheduleTriggerHandler sets the trigger callback on the default LocalScheduler.
func WithScheduleTriggerHandler(fn ScheduleTriggerHandler) ManagerOption {
	return func(m *Manager) {
		m.scheduleHandler = fn
	}
}

// Scheduler returns the active Scheduler.
func (m *Manager) Scheduler() Scheduler {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.scheduler
}

// SetScheduler replaces the active Scheduler at runtime.
func (m *Manager) SetScheduler(sched Scheduler) {
	if sched == nil {
		return
	}
	m.mu.Lock()
	old := m.scheduler
	m.scheduler = sched
	m.mu.Unlock()
	if old != nil && old != sched {
		_ = old.Close()
	}
}

// Create creates a one-shot timer or recurring 5-field cron schedule.
func (s *LocalScheduler) Create(_ context.Context, req ScheduleCreateRequest) (ScheduleInfo, error) {
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		return ScheduleInfo{}, fmt.Errorf("prompt is required for schedule")
	}
	cronExpr := strings.TrimSpace(req.CronExpression)
	if req.DurationSeconds > 0 && cronExpr != "" {
		return ScheduleInfo{}, fmt.Errorf("duration_seconds and cron_expression are mutually exclusive")
	}
	if req.DurationSeconds <= 0 && cronExpr == "" {
		return ScheduleInfo{}, fmt.Errorf("either duration_seconds (> 0) or cron_expression is required")
	}

	var parsedCron *cronSpec
	var schedType ScheduleType
	var nextFire time.Time
	now := time.Now()

	if cronExpr != "" {
		var err error
		parsedCron, err = parseCronSpec(cronExpr)
		if err != nil {
			return ScheduleInfo{}, fmt.Errorf("invalid cron_expression %q: %w", cronExpr, err)
		}
		schedType = ScheduleTypeCron
		nextFire = parsedCron.nextAfter(now)
	} else {
		schedType = ScheduleTypeTimer
		nextFire = now.Add(time.Duration(req.DurationSeconds) * time.Second)
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ScheduleInfo{}, fmt.Errorf("scheduler is closed")
	}
	id := fmt.Sprintf("sched-%d", s.seq.Add(1))
	entry := &localScheduleEntry{
		info: ScheduleInfo{
			ID:              id,
			Type:            schedType,
			Prompt:          prompt,
			DurationSeconds: req.DurationSeconds,
			CronExpression:  cronExpr,
			MaxIterations:   req.MaxIterations,
			Active:          true,
			NextFireAt:      nextFire,
			CreatedAt:       now,
		},
		session: req.SessionID,
		cron:    parsedCron,
		stopCh:  make(chan struct{}),
	}
	s.entries[id] = entry
	s.mu.Unlock()

	go s.runEntry(entry)
	return entry.snapshot(), nil
}

func (s *LocalScheduler) runEntry(entry *localScheduleEntry) {
	for {
		entry.mu.Lock()
		if entry.stopped {
			entry.mu.Unlock()
			return
		}
		nextAt := entry.info.NextFireAt
		stopCh := entry.stopCh
		entry.mu.Unlock()

		wait := time.Until(nextAt)
		if wait < 0 {
			wait = 0
		}
		timer := time.NewTimer(wait)
		select {
		case <-stopCh:
			timer.Stop()
			return
		case firedAt := <-timer.C:
			entry.mu.Lock()
			if entry.stopped {
				entry.mu.Unlock()
				return
			}
			entry.info.TriggerCount++
			count := entry.info.TriggerCount
			ev := ScheduleEvent{
				ScheduleID:   entry.info.ID,
				SessionID:    entry.session,
				Type:         entry.info.Type,
				Prompt:       entry.info.Prompt,
				TriggerCount: count,
				FiredAt:      firedAt,
			}

			done := false
			if entry.info.Type == ScheduleTypeTimer {
				done = true
			} else if entry.info.MaxIterations > 0 && count >= entry.info.MaxIterations {
				done = true
			} else {
				entry.info.NextFireAt = entry.cron.nextAfter(firedAt)
			}

			if done {
				entry.info.Active = false
				entry.info.NextFireAt = time.Time{}
				entry.stopped = true
			}
			entry.mu.Unlock()

			s.mu.Lock()
			cb := s.onFire
			s.mu.Unlock()
			if cb != nil {
				cb(ev)
			} else {
				slog.Info("Schedule triggered", "schedule_id", ev.ScheduleID, "type", ev.Type, "count", ev.TriggerCount, "prompt", ev.Prompt)
			}

			if done {
				return
			}
		}
	}
}

func (e *localScheduleEntry) snapshot() ScheduleInfo {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.info
}

// List returns all schedules ordered by creation time.
func (s *LocalScheduler) List() []ScheduleInfo {
	s.mu.Lock()
	items := make([]*localScheduleEntry, 0, len(s.entries))
	for _, e := range s.entries {
		items = append(items, e)
	}
	s.mu.Unlock()

	out := make([]ScheduleInfo, 0, len(items))
	for _, e := range items {
		out = append(out, e.snapshot())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

// Cancel stops an active schedule.
func (s *LocalScheduler) Cancel(scheduleID string) error {
	id := strings.TrimSpace(scheduleID)
	if id == "" {
		return fmt.Errorf("schedule_id is required")
	}
	s.mu.Lock()
	entry, ok := s.entries[id]
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("schedule %q not found", id)
	}

	entry.mu.Lock()
	defer entry.mu.Unlock()
	if !entry.stopped {
		entry.stopped = true
		entry.info.Active = false
		entry.info.NextFireAt = time.Time{}
		close(entry.stopCh)
	}
	return nil
}

// Close stops all active schedules.
func (s *LocalScheduler) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	ids := make([]string, 0, len(s.entries))
	for id := range s.entries {
		ids = append(ids, id)
	}
	s.mu.Unlock()

	for _, id := range ids {
		_ = s.Cancel(id)
	}
	return nil
}

// --------------------------------------------------------------------------
// Minimal 5-field Cron parser (minute, hour, day-of-month, month, day-of-week)
// --------------------------------------------------------------------------

type cronSpec struct {
	minutes [60]bool
	hours   [24]bool
	dom     [32]bool
	months  [13]bool
	dow     [7]bool
}

func parseCronSpec(expr string) (*cronSpec, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return nil, fmt.Errorf("expected 5 fields, got %d", len(fields))
	}
	var spec cronSpec
	if err := parseCronField(fields[0], 0, 59, spec.minutes[:]); err != nil {
		return nil, fmt.Errorf("minute field: %w", err)
	}
	if err := parseCronField(fields[1], 0, 23, spec.hours[:]); err != nil {
		return nil, fmt.Errorf("hour field: %w", err)
	}
	if err := parseCronField(fields[2], 1, 31, spec.dom[:]); err != nil {
		return nil, fmt.Errorf("day-of-month field: %w", err)
	}
	if err := parseCronField(fields[3], 1, 12, spec.months[:]); err != nil {
		return nil, fmt.Errorf("month field: %w", err)
	}
	if err := parseCronField(fields[4], 0, 6, spec.dow[:]); err != nil {
		return nil, fmt.Errorf("day-of-week field: %w", err)
	}
	return &spec, nil
}

func parseCronField(field string, minVal, maxVal int, dst []bool) error {
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return fmt.Errorf("empty token")
		}
		step := 1
		rangePart := part
		if idx := strings.Index(part, "/"); idx >= 0 {
			rangePart = part[:idx]
			s, err := strconv.Atoi(part[idx+1:])
			if err != nil || s <= 0 {
				return fmt.Errorf("invalid step %q", part)
			}
			step = s
		}
		start, end := minVal, maxVal
		if rangePart != "*" {
			if idx := strings.Index(rangePart, "-"); idx >= 0 {
				s, err1 := strconv.Atoi(rangePart[:idx])
				e, err2 := strconv.Atoi(rangePart[idx+1:])
				if err1 != nil || err2 != nil || s < minVal || e > maxVal || s > e {
					return fmt.Errorf("invalid range %q", part)
				}
				start, end = s, e
			} else {
				v, err := strconv.Atoi(rangePart)
				if err != nil || v < minVal || v > maxVal {
					return fmt.Errorf("value out of range %q", part)
				}
				start, end = v, v
			}
		}
		for v := start; v <= end; v += step {
			dst[v] = true
		}
	}
	return nil
}

func (c *cronSpec) nextAfter(after time.Time) time.Time {
	t := after.Truncate(time.Minute).Add(time.Minute)
	limit := t.Add(366 * 24 * time.Hour)
	for t.Before(limit) {
		if c.months[int(t.Month())] &&
			c.dom[t.Day()] &&
			c.dow[int(t.Weekday())] &&
			c.hours[t.Hour()] &&
			c.minutes[t.Minute()] {
			return t
		}
		t = t.Add(time.Minute)
	}
	return t
}

// NewScheduleTool returns the 'schedule' ToolSpec backed by this Manager's Scheduler.
func (m *Manager) NewScheduleTool() ToolSpec {
	spec := NewInternalTool("schedule", "Create, list, or cancel a one-shot timer (duration_seconds) or recurring 5-field cron schedule (cron_expression)", func(ctx context.Context, command Command) (Result, error) {
		sched := m.Scheduler()
		if sched == nil {
			return Result{}, fmt.Errorf("no Scheduler configured")
		}

		action, _ := command.Input["action"].(string)
		action = strings.ToLower(strings.TrimSpace(action))
		if action == "" {
			action = "create"
		}

		switch action {
		case "create":
			prompt, _ := command.Input["prompt"].(string)
			durSec := toInt(command.Input["duration_seconds"])
			cronExpr, _ := command.Input["cron_expression"].(string)
			maxIter := toInt(command.Input["max_iterations"])

			info, err := sched.Create(ctx, ScheduleCreateRequest{
				SessionID:       strings.TrimSpace(command.Meta["session_id"]),
				Prompt:          prompt,
				DurationSeconds: durSec,
				CronExpression:  cronExpr,
				MaxIterations:   maxIter,
			})
			if err != nil {
				return Result{}, err
			}
			payload, _ := json.MarshalIndent(info, "", "  ")
			return Result{
				Observation: string(payload),
				Done:        true,
				Meta: map[string]string{
					"schedule_id": info.ID,
					"type":        string(info.Type),
				},
			}, nil

		case "list":
			items := sched.List()
			payload, err := json.MarshalIndent(items, "", "  ")
			if err != nil {
				return Result{}, fmt.Errorf("marshal schedule list: %w", err)
			}
			return Result{
				Observation: string(payload),
				Done:        true,
				Meta: map[string]string{
					"count": fmt.Sprintf("%d", len(items)),
				},
			}, nil

		case "cancel":
			id, _ := command.Input["schedule_id"].(string)
			if err := sched.Cancel(id); err != nil {
				return Result{}, err
			}
			return Result{
				Observation: fmt.Sprintf("Cancelled schedule %s.", id),
				Done:        true,
				Meta: map[string]string{
					"schedule_id": strings.TrimSpace(id),
				},
			}, nil

		default:
			return Result{}, fmt.Errorf("invalid action %q: must be one of create, list, cancel", action)
		}
	})

	spec.Params = schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
		"action": {
			Type:     schema.String,
			Desc:     "Operation: create (default), list, or cancel",
			Enum:     []string{"create", "list", "cancel"},
			Required: false,
		},
		"prompt": {
			Type:     schema.String,
			Desc:     "Notification or task prompt emitted when the schedule fires (required for create)",
			Required: false,
		},
		"duration_seconds": {
			Type:     schema.Integer,
			Desc:     "Delay in seconds for a one-shot timer (mutually exclusive with cron_expression)",
			Required: false,
		},
		"cron_expression": {
			Type:     schema.String,
			Desc:     "Standard 5-field cron expression (e.g. '*/5 * * * *', mutually exclusive with duration_seconds)",
			Required: false,
		},
		"max_iterations": {
			Type:     schema.Integer,
			Desc:     "Optional maximum number of triggers for a cron schedule",
			Required: false,
		},
		"schedule_id": {
			Type:     schema.String,
			Desc:     "Target schedule ID (required for cancel)",
			Required: false,
		},
	})
	spec.Capabilities = []ToolCapability{ToolCapSchedule}
	return spec
}
