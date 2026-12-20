package flow

import (
	"sync"
	"time"
)

const defaultEventHistoryLimit = 256

// WorkflowEventType identifies events emitted during workflow execution.
type WorkflowEventType string

const (
	EventRunStatus    WorkflowEventType = "run_status"
	EventNodeStatus   WorkflowEventType = "node_status"
	EventEdgeTaken    WorkflowEventType = "edge_taken"
	EventNodeChunk    WorkflowEventType = "node_chunk"
	EventGraphPatched WorkflowEventType = "graph_patched"
	EventLog          WorkflowEventType = "log"
	EventDebug        WorkflowEventType = "debug"
	EventInteraction  WorkflowEventType = "interaction_required"
	EventPing         WorkflowEventType = "ping"
	EventDone         WorkflowEventType = "done"
)

// WorkflowEvent represents a real-time lifecycle, streaming, or diagnostic event emitted for a run.
type WorkflowEvent struct {
	Seq       uint64            `json:"seq,omitempty"`
	RunID     string            `json:"run_id"`
	NodeID    string            `json:"node_id,omitempty"`
	Type      WorkflowEventType `json:"type"`
	Level     string            `json:"level,omitempty"`
	Message   string            `json:"message,omitempty"`
	Category  string            `json:"category,omitempty"`
	Data      map[string]any    `json:"data,omitempty"`
	IsDebug   bool              `json:"is_debug"`
	Timestamp time.Time         `json:"timestamp"`
}

// EventListener is a callback invoked for workflow events.
type EventListener func(evt WorkflowEvent)

// EventEmitter provides non-blocking per-run pub/sub event delivery with bounded ring history replay.
type EventEmitter struct {
	mu           sync.RWMutex
	subscribers  map[string][]chan WorkflowEvent
	history      map[string][]WorkflowEvent
	nextSeq      map[string]uint64
	historyLimit int
}

// NewEventEmitter constructs an EventEmitter retaining up to 256 recent events per run.
func NewEventEmitter() *EventEmitter {
	return NewEventEmitterWithHistory(defaultEventHistoryLimit)
}

// NewEventEmitterWithHistory constructs an EventEmitter with a custom per-run history ring limit.
// Passing a negative limit uses the default (256); 0 disables retention.
func NewEventEmitterWithHistory(limit int) *EventEmitter {
	if limit < 0 {
		limit = defaultEventHistoryLimit
	}
	return &EventEmitter{
		subscribers:  make(map[string][]chan WorkflowEvent),
		history:      make(map[string][]WorkflowEvent),
		nextSeq:      make(map[string]uint64),
		historyLimit: limit,
	}
}

// Subscribe registers a live listener channel for runID and returns an idempotent unsubscribe closure.
func (e *EventEmitter) Subscribe(runID string, bufSize int) (<-chan WorkflowEvent, func()) {
	if bufSize <= 0 {
		bufSize = 64
	}
	ch := make(chan WorkflowEvent, bufSize)

	e.mu.Lock()
	e.subscribers[runID] = append(e.subscribers[runID], ch)
	e.mu.Unlock()

	return ch, e.makeUnsubscribe(runID, ch)
}

// SubscribeWithReplay atomically replays buffered events with Seq > afterSeq into the channel
// and subscribes to all subsequent live events without gaps or duplicates.
func (e *EventEmitter) SubscribeWithReplay(runID string, afterSeq uint64, bufSize int) (<-chan WorkflowEvent, func()) {
	if bufSize <= 0 {
		bufSize = 64
	}

	e.mu.Lock()
	replay := e.historyLocked(runID, afterSeq)
	capNeeded := bufSize
	if need := len(replay) + 16; need > capNeeded {
		capNeeded = need
	}
	ch := make(chan WorkflowEvent, capNeeded)
	for _, evt := range replay {
		ch <- evt
	}
	e.subscribers[runID] = append(e.subscribers[runID], ch)
	e.mu.Unlock()

	return ch, e.makeUnsubscribe(runID, ch)
}

// History returns deep-copied buffered events for runID with Seq > afterSeq.
func (e *EventEmitter) History(runID string, afterSeq uint64) []WorkflowEvent {
	if e == nil {
		return nil
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.historyLocked(runID, afterSeq)
}

func (e *EventEmitter) historyLocked(runID string, afterSeq uint64) []WorkflowEvent {
	events := e.history[runID]
	if len(events) == 0 {
		return nil
	}
	var out []WorkflowEvent
	for _, evt := range events {
		if evt.Seq > afterSeq {
			out = append(out, cloneWorkflowEvent(evt))
		}
	}
	return out
}

func (e *EventEmitter) makeUnsubscribe(runID string, ch chan WorkflowEvent) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			subs := e.subscribers[runID]
			for i, sub := range subs {
				if sub == ch {
					e.subscribers[runID] = append(subs[:i], subs[i+1:]...)
					close(ch)
					break
				}
			}
			if len(e.subscribers[runID]) == 0 {
				delete(e.subscribers, runID)
			}
		})
	}
}

// Emit assigns a per-run monotonic Seq, appends to the bounded ring buffer, and broadcasts to subscribers.
func (e *EventEmitter) Emit(evt WorkflowEvent) {
	if e == nil {
		return
	}
	if evt.Timestamp.IsZero() {
		evt.Timestamp = time.Now().UTC()
	}
	if evt.Data != nil {
		evt.Data = cloneAnyMap(evt.Data)
	}

	e.mu.Lock()
	seq := e.nextSeq[evt.RunID] + 1
	e.nextSeq[evt.RunID] = seq
	evt.Seq = seq

	if e.historyLimit > 0 {
		ring := append(e.history[evt.RunID], cloneWorkflowEvent(evt))
		if len(ring) > e.historyLimit {
			ring = append([]WorkflowEvent(nil), ring[len(ring)-e.historyLimit:]...)
		}
		e.history[evt.RunID] = ring
	}

	for _, ch := range e.subscribers[evt.RunID] {
		select {
		case ch <- cloneWorkflowEvent(evt):
		default:
		}
	}
	e.mu.Unlock()
}

func cloneWorkflowEvent(evt WorkflowEvent) WorkflowEvent {
	cp := evt
	if evt.Data != nil {
		cp.Data = cloneAnyMap(evt.Data)
	}
	return cp
}
