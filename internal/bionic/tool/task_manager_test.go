package tool

import (
	"context"
	"encoding/json"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestRunCommandBackground_And_ManageTask(t *testing.T) {
	manager := NewManager(WithCleanupInterval(0))
	defer manager.Close()

	if err := manager.Register(manager.NewRunCommandTool()); err != nil {
		t.Fatalf("register run_command: %v", err)
	}
	if err := manager.Register(manager.NewManageTaskTool()); err != nil {
		t.Fatalf("register manage_task: %v", err)
	}

	cmdStr := "cat"
	if runtime.GOOS == "windows" {
		cmdStr = "echo win-bg-start & ping -n 15 127.0.0.1 >nul"
	}

	startRes, err := manager.Execute(context.Background(), Command{
		Action: "run_command",
		Input: map[string]interface{}{
			"command":    cmdStr,
			"background": true,
		},
	})
	if err != nil {
		t.Fatalf("run_command background failed: %v", err)
	}
	taskID := startRes.Meta["task_id"]
	if taskID == "" {
		t.Fatalf("expected non-empty task_id in Meta, got %+v", startRes.Meta)
	}

	// 1. List tasks
	listRes, err := manager.Execute(context.Background(), Command{
		Action: "manage_task",
		Input:  map[string]interface{}{"action": "list"},
	})
	if err != nil {
		t.Fatalf("manage_task list failed: %v", err)
	}
	if !strings.Contains(listRes.Observation, taskID) {
		t.Fatalf("expected task %s in list, got: %s", taskID, listRes.Observation)
	}

	// 2. SendInput (on POSIX cat) or check initial output (on Windows)
	if runtime.GOOS != "windows" {
		if _, err := manager.Execute(context.Background(), Command{
			Action: "manage_task",
			Input: map[string]interface{}{
				"action":  "send_input",
				"task_id": taskID,
				"input":   "ping-bg\n",
			},
		}); err != nil {
			t.Fatalf("manage_task send_input failed: %v", err)
		}
	}

	expectedOut := "ping-bg"
	if runtime.GOOS == "windows" {
		expectedOut = "win-bg-start"
	}

	deadline := time.Now().Add(3 * time.Second)
	var lastOut string
	for time.Now().Before(deadline) {
		stRes, err := manager.Execute(context.Background(), Command{
			Action: "manage_task",
			Input: map[string]interface{}{
				"action":  "status",
				"task_id": taskID,
			},
		})
		if err != nil {
			t.Fatalf("manage_task status failed: %v", err)
		}
		var st TaskStatus
		if err := json.Unmarshal([]byte(stRes.Observation), &st); err != nil {
			t.Fatalf("unmarshal status: %v", err)
		}
		lastOut = st.Output
		if strings.Contains(st.Output, expectedOut) {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if !strings.Contains(lastOut, expectedOut) {
		t.Fatalf("expected output to contain %q, got %q", expectedOut, lastOut)
	}

	// 3. Kill task
	killRes, err := manager.Execute(context.Background(), Command{
		Action: "manage_task",
		Input: map[string]interface{}{
			"action":  "kill",
			"task_id": taskID,
		},
	})
	if err != nil {
		t.Fatalf("manage_task kill failed: %v", err)
	}
	if killRes.Meta["state"] != string(TaskStateKilled) {
		t.Fatalf("expected killed state, got %q", killRes.Meta["state"])
	}

	// Verify status reflects killed
	stRes, err := manager.Execute(context.Background(), Command{
		Action: "manage_task",
		Input: map[string]interface{}{
			"action":  "status",
			"task_id": taskID,
		},
	})
	if err != nil {
		t.Fatalf("manage_task status after kill failed: %v", err)
	}
	var st TaskStatus
	if err := json.Unmarshal([]byte(stRes.Observation), &st); err != nil {
		t.Fatalf("unmarshal status after kill: %v", err)
	}
	if st.State != TaskStateKilled {
		t.Fatalf("expected TaskStateKilled, got %q", st.State)
	}
}

type fakeHostTaskManager struct {
	started []TaskStartRequest
	killed  []string
	closed  bool
}

func (f *fakeHostTaskManager) Start(_ context.Context, req TaskStartRequest) (TaskInfo, error) {
	f.started = append(f.started, req)
	return TaskInfo{
		ID:        "star-task-1",
		Command:   req.Display,
		State:     TaskStateRunning,
		StartedAt: time.Now(),
	}, nil
}

func (f *fakeHostTaskManager) List() []TaskInfo {
	return []TaskInfo{{ID: "star-task-1", State: TaskStateRunning}}
}

func (f *fakeHostTaskManager) Status(taskID string) (TaskStatus, error) {
	return TaskStatus{
		TaskInfo: TaskInfo{ID: taskID, State: TaskStateRunning},
		Output:   "from-star-task",
	}, nil
}

func (f *fakeHostTaskManager) SendInput(string, string) error { return nil }

func (f *fakeHostTaskManager) Kill(taskID string) error {
	f.killed = append(f.killed, taskID)
	return nil
}

func (f *fakeHostTaskManager) Close() error {
	f.closed = true
	return nil
}

func TestManager_ReplaceableTaskManager(t *testing.T) {
	hostTM := &fakeHostTaskManager{}
	manager := NewManager(WithCleanupInterval(0), WithTaskManager(hostTM))
	defer manager.Close()

	if err := manager.Register(manager.NewRunCommandTool()); err != nil {
		t.Fatalf("register run_command: %v", err)
	}
	if err := manager.Register(manager.NewManageTaskTool()); err != nil {
		t.Fatalf("register manage_task: %v", err)
	}

	res, err := manager.Execute(context.Background(), Command{
		Action: "run_command",
		Input: map[string]interface{}{
			"command":    "echo hi",
			"background": true,
		},
	})
	if err != nil {
		t.Fatalf("run_command background failed: %v", err)
	}
	if res.Meta["task_id"] != "star-task-1" || len(hostTM.started) != 1 {
		t.Fatalf("expected host TaskManager to handle start, got meta=%+v started=%d", res.Meta, len(hostTM.started))
	}

	stRes, err := manager.Execute(context.Background(), Command{
		Action: "manage_task",
		Input: map[string]interface{}{
			"action":  "status",
			"task_id": "star-task-1",
		},
	})
	if err != nil {
		t.Fatalf("manage_task status failed: %v", err)
	}
	if !strings.Contains(stRes.Observation, "from-star-task") {
		t.Fatalf("expected output from host TaskManager, got %q", stRes.Observation)
	}
}
