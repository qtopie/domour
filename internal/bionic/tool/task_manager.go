package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/qtopie/domour/ark/spi/capability"
)

// TaskState represents the lifecycle state of a managed background task.
type TaskState = capability.TaskState

const (
	TaskStateRunning = capability.TaskStateRunning
	TaskStateExited  = capability.TaskStateExited
	TaskStateKilled  = capability.TaskStateKilled
	TaskStateFailed  = capability.TaskStateFailed
)

// TaskStartRequest describes a command to launch in the background.
type TaskStartRequest = capability.TaskStartRequest

// TaskInfo summarizes a managed background task.
type TaskInfo = capability.TaskInfo

// TaskStatus includes TaskInfo plus captured stdout/stderr output.
type TaskStatus = capability.TaskStatus

// TaskManager abstracts background process/task execution so host runtimes
// (e.g. cosmos-star's star task) can replace domour's default LocalTaskManager.
type TaskManager = capability.TaskManager

type localTask struct {
	mu        sync.Mutex
	info      TaskInfo
	cmd       *exec.Cmd
	stdinPipe io.WriteCloser
	outBuf    *boundedActivityBuffer
	killed    bool
	doneCh    chan struct{}
}

// LocalTaskManager is the default in-process TaskManager implementation.
type LocalTaskManager struct {
	mu      sync.Mutex
	seq     atomic.Uint64
	tasks   map[string]*localTask
	closed  bool
	maxBuf  int
}

// NewLocalTaskManager creates a new in-process LocalTaskManager.
func NewLocalTaskManager() *LocalTaskManager {
	return &LocalTaskManager{
		tasks:  make(map[string]*localTask),
		maxBuf: 64 * 1024,
	}
}

// Start launches a command in the background and tracks its lifecycle.
func (m *LocalTaskManager) Start(_ context.Context, req TaskStartRequest) (TaskInfo, error) {
	if strings.TrimSpace(req.Command) == "" {
		return TaskInfo{}, fmt.Errorf("background task requires a command")
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return TaskInfo{}, fmt.Errorf("task manager is closed")
	}
	id := fmt.Sprintf("task-%d", m.seq.Add(1))
	m.mu.Unlock()

	cmd := exec.Command(req.Command, req.Args...)
	configureCommandProcessGroup(cmd)
	cmd.Dir = strings.TrimSpace(req.Dir)
	if len(req.Env) > 0 {
		cmd.Env = append(os.Environ(), req.Env...)
	}

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return TaskInfo{}, fmt.Errorf("background task stdin pipe: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return TaskInfo{}, fmt.Errorf("background task stdout pipe: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return TaskInfo{}, fmt.Errorf("background task stderr pipe: %w", err)
	}

	outBuf := &boundedActivityBuffer{maxBytes: m.maxBuf}
	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		return TaskInfo{}, fmt.Errorf("background task start failed: %w", err)
	}

	if req.Stdin != "" {
		_, _ = io.WriteString(stdinPipe, req.Stdin)
	}

	display := strings.TrimSpace(req.Display)
	if display == "" {
		display = req.Command
		if len(req.Args) > 0 {
			display += " " + strings.Join(req.Args, " ")
		}
	}

	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
	}

	lt := &localTask{
		info: TaskInfo{
			ID:        id,
			Command:   display,
			Dir:       cmd.Dir,
			State:     TaskStateRunning,
			PID:       pid,
			StartedAt: time.Now(),
		},
		cmd:       cmd,
		stdinPipe: stdinPipe,
		outBuf:    outBuf,
		doneCh:    make(chan struct{}),
	}

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = stdinPipe.Close()
		killCommandProcessGroup(cmd)
		return TaskInfo{}, fmt.Errorf("task manager is closed")
	}
	m.tasks[id] = lt
	m.mu.Unlock()

	var copyWG sync.WaitGroup
	copyWG.Add(2)
	go func() {
		defer copyWG.Done()
		_, _ = io.Copy(outBuf, stdoutPipe)
	}()
	go func() {
		defer copyWG.Done()
		_, _ = io.Copy(outBuf, stderrPipe)
	}()

	go func() {
		copyWG.Wait()
		waitErr := cmd.Wait()

		lt.mu.Lock()
		defer lt.mu.Unlock()
		if lt.stdinPipe != nil {
			_ = lt.stdinPipe.Close()
			lt.stdinPipe = nil
		}
		lt.info.EndedAt = time.Now()
		exitCode := 0
		if waitErr != nil {
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) {
				exitCode = exitErr.ExitCode()
			} else {
				exitCode = -1
			}
			lt.info.ExitCode = &exitCode
			if lt.killed {
				lt.info.State = TaskStateKilled
			} else {
				lt.info.State = TaskStateFailed
				lt.info.Error = waitErr.Error()
			}
		} else {
			lt.info.ExitCode = &exitCode
			if lt.killed {
				lt.info.State = TaskStateKilled
			} else {
				lt.info.State = TaskStateExited
			}
		}
		close(lt.doneCh)
	}()

	return lt.snapshotInfo(), nil
}

func (lt *localTask) snapshotInfo() TaskInfo {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	cp := lt.info
	if lt.info.ExitCode != nil {
		code := *lt.info.ExitCode
		cp.ExitCode = &code
	}
	return cp
}

// List returns snapshots of all tracked tasks ordered by start time.
func (m *LocalTaskManager) List() []TaskInfo {
	m.mu.Lock()
	items := make([]*localTask, 0, len(m.tasks))
	for _, lt := range m.tasks {
		items = append(items, lt)
	}
	m.mu.Unlock()

	out := make([]TaskInfo, 0, len(items))
	for _, lt := range items {
		out = append(out, lt.snapshotInfo())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].ID < out[j].ID
		}
		return out[i].StartedAt.Before(out[j].StartedAt)
	})
	return out
}

// Status returns the current info and captured output of a task.
func (m *LocalTaskManager) Status(taskID string) (TaskStatus, error) {
	lt, err := m.get(taskID)
	if err != nil {
		return TaskStatus{}, err
	}
	return TaskStatus{
		TaskInfo: lt.snapshotInfo(),
		Output:   lt.outBuf.String(),
	}, nil
}

// SendInput writes input to the stdin pipe of a running task.
func (m *LocalTaskManager) SendInput(taskID string, input string) error {
	lt, err := m.get(taskID)
	if err != nil {
		return err
	}
	lt.mu.Lock()
	defer lt.mu.Unlock()
	if lt.info.State != TaskStateRunning || lt.stdinPipe == nil {
		return fmt.Errorf("task %s is not running (state=%s)", taskID, lt.info.State)
	}
	if _, err := io.WriteString(lt.stdinPipe, input); err != nil {
		return fmt.Errorf("failed to write input to task %s: %w", taskID, err)
	}
	return nil
}

// Kill terminates a running task's process group/tree.
func (m *LocalTaskManager) Kill(taskID string) error {
	lt, err := m.get(taskID)
	if err != nil {
		return err
	}
	lt.mu.Lock()
	if lt.info.State != TaskStateRunning {
		lt.mu.Unlock()
		return nil
	}
	lt.killed = true
	if lt.stdinPipe != nil {
		_ = lt.stdinPipe.Close()
		lt.stdinPipe = nil
	}
	cmd := lt.cmd
	doneCh := lt.doneCh
	lt.mu.Unlock()

	killCommandProcessGroup(cmd)
	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
	}
	return nil
}

// Close terminates all running background tasks.
func (m *LocalTaskManager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	ids := make([]string, 0, len(m.tasks))
	for id := range m.tasks {
		ids = append(ids, id)
	}
	m.mu.Unlock()

	for _, id := range ids {
		_ = m.Kill(id)
	}
	return nil
}

func (m *LocalTaskManager) get(taskID string) (*localTask, error) {
	id := strings.TrimSpace(taskID)
	if id == "" {
		return nil, fmt.Errorf("task_id is required")
	}
	m.mu.Lock()
	lt, ok := m.tasks[id]
	m.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("task %q not found", id)
	}
	return lt, nil
}

// NewRunCommandTool returns the 'run_command' ToolSpec bound to this Manager's TaskManager
// so background=true launches tasks into the active TaskManager (LocalTaskManager or host override).
func (m *Manager) NewRunCommandTool() ToolSpec {
	const toolName = "run_command"
	const toolDesc = "Execute a local shell command synchronously or in the background (background=true)"

	syncRuntime := cliToolRuntime{
		builder: func(ctx context.Context, command Command) (CLIInvocation, error) {
			return buildShellInvocation(toolName, command)
		},
	}

	spec := NewInternalTool(toolName, toolDesc, func(ctx context.Context, command Command) (Result, error) {
		bg, _ := command.Input["background"].(bool)
		if !bg {
			return syncRuntime.Invoke(ctx, command)
		}

		inv, err := buildShellInvocation(toolName, command)
		if err != nil {
			return Result{}, err
		}
		tm := m.TaskManager()
		if tm == nil {
			return Result{}, fmt.Errorf("no TaskManager configured for background execution")
		}

		rawCmd, _ := command.Input["command"].(string)
		info, err := tm.Start(ctx, TaskStartRequest{
			Command: inv.Command,
			Args:    inv.Args,
			Dir:     inv.Dir,
			Env:     inv.Env,
			Stdin:   inv.Stdin,
			Display: strings.TrimSpace(rawCmd),
		})
		if err != nil {
			return Result{}, err
		}

		payload, _ := json.MarshalIndent(info, "", "  ")
		return Result{
			CommandID:   firstNonEmpty(strings.TrimSpace(command.ID), command.Action),
			Observation: string(payload),
			Done:        true,
			Meta: map[string]string{
				"task_id": info.ID,
				"state":   string(info.State),
			},
		}, nil
	})
	spec.Kind = ToolKindCLI
	spec.Capabilities = []ToolCapability{ToolCapExec}
	return spec
}

// NewManageTaskTool returns the 'manage_task' ToolSpec backed by this Manager's TaskManager.
func (m *Manager) NewManageTaskTool() ToolSpec {
	spec := NewInternalTool("manage_task", "Manage background tasks launched by run_command(background=true): list, status, send_input, or kill", func(ctx context.Context, command Command) (Result, error) {
		tm := m.TaskManager()
		if tm == nil {
			return Result{}, fmt.Errorf("no TaskManager configured")
		}

		action, _ := command.Input["action"].(string)
		action = strings.ToLower(strings.TrimSpace(action))
		taskID, _ := command.Input["task_id"].(string)
		taskID = strings.TrimSpace(taskID)

		switch action {
		case "list":
			tasks := tm.List()
			payload, err := json.MarshalIndent(tasks, "", "  ")
			if err != nil {
				return Result{}, fmt.Errorf("marshal task list: %w", err)
			}
			return Result{
				Observation: string(payload),
				Done:        true,
				Meta: map[string]string{
					"count": fmt.Sprintf("%d", len(tasks)),
				},
			}, nil

		case "status":
			st, err := tm.Status(taskID)
			if err != nil {
				return Result{}, err
			}
			payload, err := json.MarshalIndent(st, "", "  ")
			if err != nil {
				return Result{}, fmt.Errorf("marshal task status: %w", err)
			}
			return Result{
				Observation: string(payload),
				Done:        true,
				Meta: map[string]string{
					"task_id": st.ID,
					"state":   string(st.State),
				},
			}, nil

		case "send_input":
			inputStr, ok := command.Input["input"].(string)
			if !ok {
				return Result{}, fmt.Errorf("input is required for manage_task(action=send_input)")
			}
			if err := tm.SendInput(taskID, inputStr); err != nil {
				return Result{}, err
			}
			return Result{
				Observation: fmt.Sprintf("Sent %d bytes to task %s.", len(inputStr), taskID),
				Done:        true,
				Meta: map[string]string{
					"task_id": taskID,
				},
			}, nil

		case "kill":
			if err := tm.Kill(taskID); err != nil {
				return Result{}, err
			}
			return Result{
				Observation: fmt.Sprintf("Killed task %s.", taskID),
				Done:        true,
				Meta: map[string]string{
					"task_id": taskID,
					"state":   string(TaskStateKilled),
				},
			}, nil

		default:
			return Result{}, fmt.Errorf("invalid action %q: must be one of list, status, send_input, kill", action)
		}
	})

	spec.Params = schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
		"action": {
			Type:     schema.String,
			Desc:     "Operation to perform: list, status, send_input, or kill",
			Enum:     []string{"list", "status", "send_input", "kill"},
			Required: true,
		},
		"task_id": {
			Type:     schema.String,
			Desc:     "Target task ID (required for status, send_input, kill)",
			Required: false,
		},
		"input": {
			Type:     schema.String,
			Desc:     "Text input to write to stdin (required for send_input)",
			Required: false,
		},
	})
	spec.Capabilities = []ToolCapability{ToolCapExec}
	return spec
}
