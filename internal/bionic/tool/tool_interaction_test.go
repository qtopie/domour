package tool

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestUpdateStepsTool(t *testing.T) {
	var callbackSession string
	var callbackSteps []PlanStep
	mgr := NewManager(WithCleanupInterval(0), WithStepHandler(func(sessionID string, steps []PlanStep) {
		callbackSession = sessionID
		callbackSteps = append([]PlanStep(nil), steps...)
	}))
	defer mgr.Close()
	if err := mgr.Register(mgr.NewUpdateStepsTool()); err != nil {
		t.Fatalf("register update_steps: %v", err)
	}

	res, err := mgr.Execute(context.Background(), Command{
		Action: "update_steps",
		Input: map[string]interface{}{
			"steps": []interface{}{
				map[string]interface{}{"title": "Read codebase", "status": "done"},
				map[string]interface{}{"title": "Implement feature", "status": "in_progress"},
				map[string]interface{}{"title": "Run tests", "status": "pending"},
			},
		},
		Meta: map[string]string{"session_id": "sess-plan-1"},
	})
	if err != nil {
		t.Fatalf("update_steps failed: %v", err)
	}
	if res.Meta["done"] != "1" || res.Meta["in_progress"] != "1" || res.Meta["count"] != "3" {
		t.Fatalf("unexpected meta: %+v", res.Meta)
	}
	if callbackSession != "sess-plan-1" || len(callbackSteps) != 3 {
		t.Fatalf("expected step callback for sess-plan-1 with 3 steps, got %q (%d)", callbackSession, len(callbackSteps))
	}
	stored := mgr.GetSteps("sess-plan-1")
	if len(stored) != 3 || stored[1].Status != PlanStepInProgress {
		t.Fatalf("unexpected stored steps: %+v", stored)
	}

	// Invalid status must fail
	if _, err := mgr.Execute(context.Background(), Command{
		Action: "update_steps",
		Input: map[string]interface{}{
			"steps": []interface{}{
				map[string]interface{}{"title": "Bad", "status": "unknown"},
			},
		},
	}); err == nil {
		t.Fatal("expected error for invalid step status")
	}
}

type stubQuestionAsker struct {
	gotReq AskQuestionRequest
	resp   AskQuestionResponse
}

func (s *stubQuestionAsker) Ask(_ context.Context, req AskQuestionRequest) (AskQuestionResponse, error) {
	s.gotReq = req
	return s.resp, nil
}

func TestAskQuestionTool(t *testing.T) {
	// 1. Standalone fallback without QuestionAsker
	mgr := NewManager(WithCleanupInterval(0))
	defer mgr.Close()
	if err := mgr.Register(mgr.NewAskQuestionTool()); err != nil {
		t.Fatalf("register ask_question: %v", err)
	}

	res, err := mgr.Execute(context.Background(), Command{
		Action: "ask_question",
		Input: map[string]interface{}{
			"questions": []interface{}{
				map[string]interface{}{
					"question": "Which database?",
					"options":  []interface{}{"SQLite", "PostgreSQL"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("ask_question standalone failed: %v", err)
	}
	if res.Meta["needs_user_input"] != "true" || !strings.Contains(res.Observation, "SQLite") {
		t.Fatalf("expected needs_user_input fallback with options, got %+v", res)
	}

	// 2. Host-injected QuestionAsker
	asker := &stubQuestionAsker{
		resp: AskQuestionResponse{
			Answers: []QuestionAnswer{{Question: "Which database?", Selected: []string{"PostgreSQL"}}},
		},
	}
	mgr.SetQuestionAsker(asker)
	res, err = mgr.Execute(context.Background(), Command{
		Action: "ask_question",
		Input: map[string]interface{}{
			"questions": []interface{}{
				map[string]interface{}{
					"question": "Which database?",
					"options":  []interface{}{"SQLite", "PostgreSQL"},
				},
			},
		},
		Meta: map[string]string{"session_id": "sess-ask-1"},
	})
	if err != nil {
		t.Fatalf("ask_question with asker failed: %v", err)
	}
	if asker.gotReq.SessionID != "sess-ask-1" || !strings.Contains(res.Observation, "PostgreSQL") {
		t.Fatalf("expected structured answer from QuestionAsker, got %+v", res)
	}
}

func TestScheduleTool_TimerCronAndCancel(t *testing.T) {
	var mu sync.Mutex
	var fired []ScheduleEvent
	mgr := NewManager(WithCleanupInterval(0), WithScheduleTriggerHandler(func(ev ScheduleEvent) {
		mu.Lock()
		fired = append(fired, ev)
		mu.Unlock()
	}))
	defer mgr.Close()
	if err := mgr.Register(mgr.NewScheduleTool()); err != nil {
		t.Fatalf("register schedule: %v", err)
	}

	// 1. One-shot timer (1s)
	res, err := mgr.Execute(context.Background(), Command{
		Action: "schedule",
		Input: map[string]interface{}{
			"prompt":           "check build",
			"duration_seconds": 1,
		},
		Meta: map[string]string{"session_id": "sess-sched-1"},
	})
	if err != nil {
		t.Fatalf("create timer schedule failed: %v", err)
	}
	timerID := res.Meta["schedule_id"]
	if timerID == "" || res.Meta["type"] != "timer" {
		t.Fatalf("unexpected timer meta: %+v", res.Meta)
	}

	// 2. Cron schedule + list + cancel
	cronRes, err := mgr.Execute(context.Background(), Command{
		Action: "schedule",
		Input: map[string]interface{}{
			"prompt":          "periodic check",
			"cron_expression": "*/5 * * * *",
			"max_iterations":  3,
		},
	})
	if err != nil {
		t.Fatalf("create cron schedule failed: %v", err)
	}
	cronID := cronRes.Meta["schedule_id"]

	listRes, err := mgr.Execute(context.Background(), Command{
		Action: "schedule",
		Input:  map[string]interface{}{"action": "list"},
	})
	if err != nil || !strings.Contains(listRes.Observation, timerID) || !strings.Contains(listRes.Observation, cronID) {
		t.Fatalf("expected both schedules in list, got res=%+v err=%v", listRes, err)
	}

	if _, err := mgr.Execute(context.Background(), Command{
		Action: "schedule",
		Input:  map[string]interface{}{"action": "cancel", "schedule_id": cronID},
	}); err != nil {
		t.Fatalf("cancel cron failed: %v", err)
	}

	// Wait for 1s timer to fire
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(fired)
		mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(fired) != 1 || fired[0].ScheduleID != timerID || fired[0].SessionID != "sess-sched-1" {
		t.Fatalf("expected 1 fired event for timer %s, got %+v", timerID, fired)
	}

	// 3. Mutually exclusive duration_seconds and cron_expression
	if _, err := mgr.Execute(context.Background(), Command{
		Action: "schedule",
		Input: map[string]interface{}{
			"prompt":           "invalid",
			"duration_seconds": 5,
			"cron_expression":  "* * * * *",
		},
	}); err == nil {
		t.Fatal("expected error when both duration_seconds and cron_expression are set")
	}
}
