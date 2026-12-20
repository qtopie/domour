package tool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/qtopie/domour/ark/schema"
	"github.com/qtopie/domour/ark/spi/security"
	publictool "github.com/qtopie/domour/ark/tool"
	"github.com/qtopie/domour/internal/bionic/skillmgr"
)

type ToolKind string

const (
	ToolKindInternal ToolKind = "internal"
	ToolKindCLI      ToolKind = "cli"
	ToolKindGRPC     ToolKind = "grpc"
	ToolKindMCP      ToolKind = "mcp"

	defaultIdleTTL       = 5 * time.Minute
	defaultCleanupPeriod = 30 * time.Second
)

type ToolCapability string

const (
	ToolCapReadOnly ToolCapability = "read_only"
	ToolCapWrite    ToolCapability = "write"
	ToolCapExec     ToolCapability = "exec"
	ToolCapPlanning ToolCapability = "planning"
	ToolCapDelegate ToolCapability = "delegate"
	ToolCapSchedule ToolCapability = "schedule"
)

type ToolFilterProfile struct {
	Mode       string
	Role       string
	TargetCore string
}

type ToolInfo struct {
	Name         string              `json:"name"`
	Kind         ToolKind            `json:"kind"`
	Description  string              `json:"description,omitempty"`
	Loaded       bool                `json:"loaded"`
	Meta         map[string]string   `json:"meta,omitempty"`
	Capabilities []ToolCapability    `json:"capabilities,omitempty"`
	Params       *schema.ParamsOneOf `json:"-"`
}

type ToolRuntime interface {
	Invoke(ctx context.Context, command Command) (Result, error)
	Close(ctx context.Context) error
}

type ToolLoader func(ctx context.Context) (ToolRuntime, error)

type ToolSpec struct {
	Name         string
	Kind         ToolKind
	Description  string
	IdleTTL      time.Duration
	Meta         map[string]string
	Capabilities []ToolCapability
	Params       *schema.ParamsOneOf
	Load         ToolLoader
}

type toolState struct {
	spec     ToolSpec
	runtime  ToolRuntime
	lastUsed time.Time
	inFlight int
	isPublic bool
	loading  bool
	cond     *sync.Cond
}

type Manager struct {
	mu              sync.Mutex
	tools           map[string]*toolState
	SkillMgr        *skillmgr.SkillManager
	taskMgr         TaskManager
	scheduler       Scheduler
	scheduleHandler ScheduleTriggerHandler
	stepHandler     StepHandler
	sessionSteps    map[string][]PlanStep
	questionAsker   QuestionAsker
	sandboxPolicy   SandboxPolicy
	securityGate    security.SecurityGate
	cleanupInterval time.Duration
	cancel          context.CancelFunc
}

type ManagerOption func(*Manager)

// WithTaskManager injects a custom TaskManager (e.g. cosmos-star's star task)
// to replace the default in-process LocalTaskManager.
func WithTaskManager(tm TaskManager) ManagerOption {
	return func(m *Manager) {
		m.taskMgr = tm
	}
}

func WithCleanupInterval(interval time.Duration) ManagerOption {
	return func(m *Manager) {
		m.cleanupInterval = interval
	}
}

func NewManager(opts ...ManagerOption) *Manager {
	manager := &Manager{
		tools:           make(map[string]*toolState),
		SkillMgr:        skillmgr.NewSkillManager(),
		sandboxPolicy:   DefaultSandboxPolicy(),
		cleanupInterval: defaultCleanupPeriod,
	}
	for _, opt := range opts {
		opt(manager)
	}
	if manager.taskMgr == nil {
		manager.taskMgr = NewLocalTaskManager()
	}
	if manager.scheduler == nil {
		manager.scheduler = NewLocalScheduler(manager.scheduleHandler)
	}

	if manager.cleanupInterval > 0 {
		ctx, cancel := context.WithCancel(context.Background())
		manager.cancel = cancel
		go manager.runJanitor(ctx)
	}
	return manager
}

// TaskManager returns the active TaskManager used for background tasks.
func (m *Manager) TaskManager() TaskManager {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.taskMgr
}

// SetTaskManager replaces the active TaskManager at runtime (e.g. from host).
func (m *Manager) SetTaskManager(tm TaskManager) {
	if tm == nil {
		return
	}
	m.mu.Lock()
	old := m.taskMgr
	m.taskMgr = tm
	m.mu.Unlock()
	if old != nil && old != tm {
		_ = old.Close()
	}
}

func NewDefaultManager() (*Manager, error) {
	manager := NewManager()
	if err := manager.Register(manager.NewRunCommandTool()); err != nil {
		manager.Close()
		return nil, err
	}
	if err := manager.Register(manager.NewManageTaskTool()); err != nil {
		manager.Close()
		return nil, err
	}
	if err := manager.Register(NewSearchGrepTool()); err != nil {
		manager.Close()
		return nil, err
	}
	if err := manager.Register(NewReadFileTool()); err != nil {
		manager.Close()
		return nil, err
	}
	if err := manager.Register(NewWriteFileTool()); err != nil {
		manager.Close()
		return nil, err
	}
	if err := manager.Register(NewListDirTool()); err != nil {
		manager.Close()
		return nil, err
	}
	if err := manager.Register(NewFindFilesTool()); err != nil {
		manager.Close()
		return nil, err
	}
	if err := manager.Register(NewFileEditLinesTool()); err != nil {
		manager.Close()
		return nil, err
	}
	if err := manager.Register(NewEditFileTool()); err != nil {
		manager.Close()
		return nil, err
	}
	if err := manager.Register(NewRuntimeInfoTool()); err != nil {
		manager.Close()
		return nil, err
	}
	if err := manager.Register(NewCopilotDelegateTool()); err != nil {
		manager.Close()
		return nil, err
	}
	if err := manager.Register(NewAgenticCLITool()); err != nil {
		manager.Close()
		return nil, err
	}
	if err := manager.Register(manager.NewActivateSkillTool()); err != nil {
		manager.Close()
		return nil, err
	}
	if err := manager.Register(manager.NewUpdateStepsTool()); err != nil {
		manager.Close()
		return nil, err
	}
	if err := manager.Register(manager.NewAskQuestionTool()); err != nil {
		manager.Close()
		return nil, err
	}
	if err := manager.Register(manager.NewScheduleTool()); err != nil {
		manager.Close()
		return nil, err
	}
	// Load registered public tools
	manager.SyncPublicTools()
	if err := manager.SkillMgr.LoadDefaultSkillSources(); err != nil {
		manager.Close()
		return nil, err
	}
	if err := manager.LoadMCPServers(context.Background()); err != nil {
		slog.Warn("Failed to load configured MCP servers", "error", err)
	}
	return manager, nil
}

// SyncPublicTools synchronizes any newly registered, updated, or removed public tools from ark/tool into Manager,
// including parsing their JSON Schema parameters into schema.ParamsOneOf.
func (m *Manager) SyncPublicTools() {
	pubList := publictool.List()
	seenPublic := make(map[string]bool, len(pubList))

	for _, pubTool := range pubList {
		t := pubTool
		if t.Act == nil {
			continue
		}
		toolName := strings.TrimSpace(t.Name)
		if toolName == "" {
			continue
		}
		seenPublic[toolName] = true
		spec := NewInternalTool(toolName, t.Description, func(ctx context.Context, cmd Command) (Result, error) {
			res, err := publictool.InvokeWithGate(ctx, publictool.InvokeRequest{
				Name:  toolName,
				Input: cmd.Input,
				Actor: "agent",
			})
			if err != nil {
				return Result{}, err
			}
			switch res.Decision {
			case publictool.GateDenied:
				return Result{}, fmt.Errorf("security authorization denied for %s: %s", toolName, res.Reason)
			case publictool.GateDeferred:
				return Result{
					Observation: fmt.Sprintf("操作已提交异步审批（TaskID: %s），等待人工批准后执行。", res.TaskID),
					Done:        true,
					Meta: map[string]string{
						"deferred": "true",
						"task_id":  res.TaskID,
					},
				}, nil
			case publictool.GateNeedsCalibration:
				predSummary := "未知等级"
				rationale := res.Reason
				if res.Estimate != nil {
					predSummary = fmt.Sprintf("数据敏感度 %s / 动作风险 %s (%s)", res.Estimate.Sensitivity, res.Estimate.RiskLevel.Code(), res.Estimate.RiskLevel)
					if res.Estimate.Rationale != "" {
						rationale = res.Estimate.Rationale
					}
				}
				return Result{
					Observation: fmt.Sprintf("工具 %s 尚未完成安全分级标定，系统预测：%s。依据：%s。请先向用户确认合适的数据敏感度(S0~S3)、动作风险(R0~R3)与授权策略并校准保存后再重试。", toolName, predSummary, rationale),
					Done:        true,
				}, nil
			}
			return Result{
				Observation: res.Output,
				Done:        true,
			}, nil
		})
		if strings.TrimSpace(t.Parameters) != "" {
			var schemaMap map[string]interface{}
			if err := json.Unmarshal([]byte(t.Parameters), &schemaMap); err == nil {
				spec.Params = ConvertJSONSchemaToParams(schemaMap)
			}
		}
		if err := m.Register(spec); err != nil {
			// Already registered: update Description and Params in case the tool was replaced.
			m.mu.Lock()
			if state, exists := m.tools[spec.Name]; exists {
				state.isPublic = true
				state.spec.Description = spec.Description
				if spec.Params != nil {
					state.spec.Params = spec.Params
				}
			}
			m.mu.Unlock()
		} else {
			m.mu.Lock()
			if state, exists := m.tools[spec.Name]; exists {
				state.isPublic = true
			}
			m.mu.Unlock()
		}
	}

	// Prune public tools that were unregistered from ark/tool
	m.mu.Lock()
	for name, state := range m.tools {
		if state.isPublic && !seenPublic[name] && state.inFlight == 0 {
			delete(m.tools, name)
		}
	}
	m.mu.Unlock()
}

func (m *Manager) Register(spec ToolSpec) error {
	if err := validateToolSpec(spec); err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.tools[spec.Name]; exists {
		return fmt.Errorf("tool %q already registered", spec.Name)
	}

	state := &toolState{spec: normalizeToolSpec(spec)}
	state.cond = sync.NewCond(&m.mu)
	m.tools[state.spec.Name] = state
	return nil
}

func (m *Manager) List() []ToolInfo {
	m.SyncPublicTools()

	m.mu.Lock()
	defer m.mu.Unlock()

	tools := make([]ToolInfo, 0, len(m.tools))
	for _, state := range m.tools {
		var caps []ToolCapability
		if len(state.spec.Capabilities) > 0 {
			caps = append([]ToolCapability(nil), state.spec.Capabilities...)
		}
		tools = append(tools, ToolInfo{
			Name:         state.spec.Name,
			Kind:         state.spec.Kind,
			Description:  state.spec.Description,
			Loaded:       state.runtime != nil,
			Meta:         cloneMeta(state.spec.Meta),
			Capabilities: caps,
			Params:       state.spec.Params,
		})
	}
	return tools
}

// ListActiveTools returns only core/base tools (tools not claimed by any skill)
// plus the tools belonging to currently active skills. This prevents inactive
// skills from bloating the LLM tool context.
func (m *Manager) ListActiveTools(ctx context.Context) []ToolInfo {
	all := m.List()
	if m.SkillMgr == nil {
		return all
	}
	claimed, unlocked := m.SkillMgr.FilterToolNames(ctx)
	if len(claimed) == 0 {
		return all
	}
	filtered := make([]ToolInfo, 0, len(all))
	for _, ti := range all {
		if len(ti.Capabilities) > 0 || !claimed[ti.Name] || unlocked[ti.Name] {
			filtered = append(filtered, ti)
		}
	}
	return filtered
}

func hasAnyCapability(caps []ToolCapability, targets ...ToolCapability) bool {
	for _, c := range caps {
		for _, t := range targets {
			if c == t {
				return true
			}
		}
	}
	return false
}

// ListActiveToolsForProfile filters active tools based on execution mode, role, and Router target core.
func (m *Manager) ListActiveToolsForProfile(ctx context.Context, profile ToolFilterProfile) []ToolInfo {
	active := m.ListActiveTools(ctx)
	isReviewer := strings.EqualFold(strings.TrimSpace(profile.Role), "reviewer")
	mode := strings.ToLower(strings.TrimSpace(profile.Mode))
	isSecondaryChat := (mode == "reply" || mode == "chat") && strings.EqualFold(strings.TrimSpace(profile.TargetCore), "secondary")

	if !isReviewer && !isSecondaryChat {
		return active
	}

	filtered := make([]ToolInfo, 0, len(active))
	for _, ti := range active {
		if isReviewer && hasAnyCapability(ti.Capabilities, ToolCapWrite, ToolCapExec, ToolCapDelegate, ToolCapSchedule) {
			continue
		}
		if isSecondaryChat && hasAnyCapability(ti.Capabilities, ToolCapDelegate, ToolCapSchedule) {
			continue
		}
		filtered = append(filtered, ti)
	}
	return filtered
}

func (m *Manager) Execute(ctx context.Context, command Command) (Result, error) {
	if strings.TrimSpace(command.Action) == "" {
		return Result{}, fmt.Errorf("motor command action is required")
	}
	m.SyncPublicTools()

	state, runtime, err := m.acquire(ctx, command.Action)
	if err != nil {
		return Result{}, err
	}
	defer m.release(state)

	if !state.isPublic {
		if err := m.enforceSandbox(command); err != nil {
			return Result{}, err
		}
		early, auditFn, authErr := m.authorizeBuiltinWithGate(ctx, state, command)
		if authErr != nil {
			return Result{}, authErr
		}
		if early != nil {
			return *early, nil
		}
		if auditFn != nil {
			defer func() {
				auditFn(err)
			}()
		}
	}

	result, err := runtime.Invoke(ctx, command)
	if err != nil {
		return Result{}, err
	}
	if result.CommandID == "" {
		result.CommandID = firstNonEmpty(strings.TrimSpace(command.ID), command.Action)
	}
	if result.Meta == nil {
		result.Meta = map[string]string{}
	}
	if result.Meta["tool"] == "" {
		result.Meta["tool"] = command.Action
	}
	if result.Meta["kind"] == "" {
		result.Meta["kind"] = string(state.spec.Kind)
	}
	return result, nil
}

func (m *Manager) Unload(name string) error {
	runtime, err := m.detachRuntime(name, false)
	if err != nil {
		return err
	}
	if runtime == nil {
		return nil
	}
	return runtime.Close(context.Background())
}

func (m *Manager) UnloadIdle(ctx context.Context) error {
	runtimes := m.collectExpired(time.Now())
	for _, runtime := range runtimes {
		if err := runtime.Close(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) Close() error {
	if m.cancel != nil {
		m.cancel()
	}

	m.mu.Lock()
	runtimes := make([]ToolRuntime, 0, len(m.tools))
	for _, state := range m.tools {
		if state.runtime != nil {
			runtimes = append(runtimes, state.runtime)
			state.runtime = nil
			state.lastUsed = time.Time{}
		}
	}
	taskMgr := m.taskMgr
	scheduler := m.scheduler
	m.mu.Unlock()

	var firstErr error
	for _, runtime := range runtimes {
		if err := runtime.Close(context.Background()); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if taskMgr != nil {
		if err := taskMgr.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if scheduler != nil {
		if err := scheduler.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (m *Manager) acquire(ctx context.Context, name string) (*toolState, ToolRuntime, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	state, ok := m.tools[name]
	if !ok {
		return nil, nil, fmt.Errorf("tool %q is not registered", name)
	}

	for state.loading {
		state.cond.Wait()
	}

	if state.runtime != nil {
		state.inFlight++
		state.lastUsed = time.Now()
		return state, state.runtime, nil
	}

	state.loading = true
	load := state.spec.Load
	m.mu.Unlock()
	runtime, err := load(ctx)
	m.mu.Lock()
	state.loading = false
	state.cond.Broadcast()
	if err != nil {
		return nil, nil, err
	}

	state.runtime = runtime
	state.inFlight++
	state.lastUsed = time.Now()
	return state, runtime, nil
}

func (m *Manager) release(state *toolState) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if state.inFlight > 0 {
		state.inFlight--
	}
	state.lastUsed = time.Now()
}

func (m *Manager) detachRuntime(name string, force bool) (ToolRuntime, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	state, ok := m.tools[name]
	if !ok {
		return nil, fmt.Errorf("tool %q is not registered", name)
	}
	if state.runtime == nil {
		return nil, nil
	}
	if !force && state.inFlight > 0 {
		return nil, nil
	}
	runtime := state.runtime
	state.runtime = nil
	state.lastUsed = time.Time{}
	return runtime, nil
}

func (m *Manager) collectExpired(now time.Time) []ToolRuntime {
	m.mu.Lock()
	defer m.mu.Unlock()

	var runtimes []ToolRuntime
	for _, state := range m.tools {
		if state.runtime == nil || state.inFlight > 0 {
			continue
		}
		if now.Sub(state.lastUsed) < state.spec.IdleTTL {
			continue
		}
		runtimes = append(runtimes, state.runtime)
		state.runtime = nil
		state.lastUsed = time.Time{}
	}
	return runtimes
}

func (m *Manager) runJanitor(ctx context.Context) {
	ticker := time.NewTicker(m.cleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = m.UnloadIdle(context.Background())
			m.SkillMgr.UnloadIdleSkills()
		}
	}
}

func validateToolSpec(spec ToolSpec) error {
	if strings.TrimSpace(spec.Name) == "" {
		return fmt.Errorf("tool name is required")
	}
	if spec.Load == nil {
		return fmt.Errorf("tool %q loader is required", spec.Name)
	}
	switch spec.Kind {
	case ToolKindInternal, ToolKindCLI, ToolKindGRPC, ToolKindMCP:
	default:
		return fmt.Errorf("tool %q has unsupported kind %q", spec.Name, spec.Kind)
	}
	return nil
}

func normalizeToolSpec(spec ToolSpec) ToolSpec {
	spec.Name = strings.TrimSpace(spec.Name)
	spec.Description = strings.TrimSpace(spec.Description)
	if spec.IdleTTL <= 0 {
		spec.IdleTTL = defaultIdleTTL
	}
	spec.Meta = cloneMeta(spec.Meta)
	return spec
}

func cloneMeta(input map[string]string) map[string]string {
	if len(input) == 0 {
		return map[string]string{}
	}
	cloned := make(map[string]string, len(input))
	for key, value := range input {
		cloned[key] = value
	}
	return cloned
}

type InternalToolHandler func(ctx context.Context, command Command) (Result, error)

func NewInternalTool(name, description string, handler InternalToolHandler) ToolSpec {
	return ToolSpec{
		Name:        name,
		Kind:        ToolKindInternal,
		Description: description,
		Load: func(context.Context) (ToolRuntime, error) {
			return internalToolRuntime{handler: handler}, nil
		},
	}
}

type internalToolRuntime struct {
	handler InternalToolHandler
}

func (r internalToolRuntime) Invoke(ctx context.Context, command Command) (Result, error) {
	return r.handler(ctx, command)
}

func (r internalToolRuntime) Close(context.Context) error {
	return nil
}

type CLIInvocation struct {
	Command string
	Args    []string
	Dir     string
	Env     []string
	Stdin   string
}

type CLIInvocationBuilder func(ctx context.Context, command Command) (CLIInvocation, error)

func NewCLITool(name, description string, builder CLIInvocationBuilder) ToolSpec {
	return ToolSpec{
		Name:        name,
		Kind:        ToolKindCLI,
		Description: description,
		Load: func(context.Context) (ToolRuntime, error) {
			return cliToolRuntime{builder: builder}, nil
		},
	}
}

func buildShellInvocation(name string, command Command) (CLIInvocation, error) {
	raw, _ := command.Input["command"].(string)
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return CLIInvocation{}, fmt.Errorf("%s requires input.command", name)
	}

	dir, _ := command.Input["dir"].(string)
	dir = strings.TrimSpace(dir)
	if dir == "" {
		dir = strings.TrimSpace(command.Meta["workspace"])
	}
	stdin, _ := command.Input["stdin"].(string)

	if runtime.GOOS == "windows" {
		return CLIInvocation{
			Command: resolveWindowsShell(),
			Args:    []string{"/C", raw},
			Dir:     dir,
			Stdin:   stdin,
		}, nil
	}
	return CLIInvocation{
		Command: "sh",
		Args:    []string{"-lc", raw},
		Dir:     dir,
		Stdin:   stdin,
	}, nil
}

func NewShellTool(name, description string) ToolSpec {
	return NewCLITool(name, description, func(ctx context.Context, command Command) (CLIInvocation, error) {
		return buildShellInvocation(name, command)
	})
}

func resolveWindowsShell() string {
	if comspec := strings.TrimSpace(os.Getenv("COMSPEC")); comspec != "" {
		return comspec
	}
	if sysRoot := strings.TrimSpace(os.Getenv("SystemRoot")); sysRoot != "" {
		return filepath.Join(sysRoot, "System32", "cmd.exe")
	}
	return "cmd.exe"
}

type cliWatchdogKey struct{}

// CLIWatchdogTimeouts carries progress-aware idle and hard timeouts through context.
type CLIWatchdogTimeouts struct {
	IdleTimeout time.Duration
	HardTimeout time.Duration
}

// WithCLIWatchdogTimeouts attaches progress-aware CLI watchdog timeouts to ctx.
func WithCLIWatchdogTimeouts(ctx context.Context, idleTimeout, hardTimeout time.Duration) context.Context {
	return context.WithValue(ctx, cliWatchdogKey{}, CLIWatchdogTimeouts{
		IdleTimeout: idleTimeout,
		HardTimeout: hardTimeout,
	})
}

// WatchdogTimeoutError indicates a CLI tool was interrupted by idle/hard timeout or cancellation.
type WatchdogTimeoutError struct {
	Reason        string
	Elapsed       time.Duration
	PartialOutput string
	Err           error
}

func (e *WatchdogTimeoutError) Error() string {
	msg := fmt.Sprintf("cli tool interrupted (%s after %s)", e.Reason, e.Elapsed.Round(time.Millisecond))
	if strings.TrimSpace(e.PartialOutput) != "" {
		msg += ": partial output:\n" + strings.TrimSpace(e.PartialOutput)
	}
	return msg
}

func (e *WatchdogTimeoutError) Unwrap() error { return e.Err }

type boundedActivityBuffer struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	maxBytes int
	onWrite  func()
}

func (b *boundedActivityBuffer) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	b.mu.Lock()
	if b.maxBytes <= 0 || b.buf.Len() < b.maxBytes {
		rem := len(p)
		if b.maxBytes > 0 && b.buf.Len()+rem > b.maxBytes {
			rem = b.maxBytes - b.buf.Len()
		}
		if rem > 0 {
			_, _ = b.buf.Write(p[:rem])
		}
	}
	b.mu.Unlock()
	if b.onWrite != nil {
		b.onWrite()
	}
	return len(p), nil
}

func (b *boundedActivityBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func parseCommandTimeoutSeconds(input map[string]interface{}) (time.Duration, bool) {
	if input == nil {
		return 0, false
	}
	raw, exists := input["timeout"]
	if !exists || raw == nil {
		return 0, false
	}
	switch v := raw.(type) {
	case float64:
		if v > 0 {
			return time.Duration(v * float64(time.Second)), true
		}
	case int:
		if v > 0 {
			return time.Duration(v) * time.Second, true
		}
	case int64:
		if v > 0 {
			return time.Duration(v) * time.Second, true
		}
	case string:
		s := strings.TrimSpace(v)
		if sec, err := strconv.ParseFloat(s, 64); err == nil && sec > 0 {
			return time.Duration(sec * float64(time.Second)), true
		}
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			return d, true
		}
	}
	return 0, false
}

type cliToolRuntime struct {
	builder CLIInvocationBuilder
}

func (r cliToolRuntime) Invoke(ctx context.Context, command Command) (Result, error) {
	invocation, err := r.builder(ctx, command)
	if err != nil {
		return Result{}, err
	}
	if strings.TrimSpace(invocation.Command) == "" {
		return Result{}, fmt.Errorf("cli tool requires a command")
	}

	var idleTimeout, hardTimeout time.Duration
	if wt, ok := ctx.Value(cliWatchdogKey{}).(CLIWatchdogTimeouts); ok {
		idleTimeout = wt.IdleTimeout
		hardTimeout = wt.HardTimeout
	}
	if explicitTimeout, ok := parseCommandTimeoutSeconds(command.Input); ok {
		hardTimeout = explicitTimeout
		if idleTimeout > explicitTimeout {
			idleTimeout = explicitTimeout
		}
	}

	start := time.Now()
	cmd := exec.Command(invocation.Command, invocation.Args...)
	configureCommandProcessGroup(cmd)
	cmd.Dir = strings.TrimSpace(invocation.Dir)
	if len(invocation.Env) > 0 {
		cmd.Env = append(os.Environ(), invocation.Env...)
	}
	if invocation.Stdin != "" {
		cmd.Stdin = strings.NewReader(invocation.Stdin)
	}

	activityCh := make(chan struct{}, 1)
	outBuf := &boundedActivityBuffer{
		maxBytes: 16 * 1024,
		onWrite: func() {
			select {
			case activityCh <- struct{}{}:
			default:
			}
		},
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return Result{}, fmt.Errorf("cli tool stdout pipe: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return Result{}, fmt.Errorf("cli tool stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return Result{}, fmt.Errorf("cli tool start failed: %w", err)
	}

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

	waitDone := make(chan error, 1)
	go func() {
		copyWG.Wait()
		waitDone <- cmd.Wait()
	}()

	var idleTimer *time.Timer
	var idleCh <-chan time.Time
	if idleTimeout > 0 {
		idleTimer = time.NewTimer(idleTimeout)
		defer idleTimer.Stop()
		idleCh = idleTimer.C
	}

	var hardTimer *time.Timer
	var hardCh <-chan time.Time
	if hardTimeout > 0 {
		hardTimer = time.NewTimer(hardTimeout)
		defer hardTimer.Stop()
		hardCh = hardTimer.C
	}

	for {
		select {
		case waitErr := <-waitDone:
			output := outBuf.String()
			if waitErr != nil {
				return Result{}, fmt.Errorf("cli tool failed: %w: %s", waitErr, strings.TrimSpace(output))
			}
			return Result{
				CommandID:   firstNonEmpty(strings.TrimSpace(command.ID), command.Action),
				Observation: output,
				Done:        true,
				Meta: map[string]string{
					"command": invocation.Command,
				},
			}, nil

		case <-activityCh:
			if idleTimer != nil {
				if !idleTimer.Stop() {
					select {
					case <-idleTimer.C:
					default:
					}
				}
				idleTimer.Reset(idleTimeout)
			}

		case <-idleCh:
			killCommandProcessGroup(cmd)
			select {
			case <-waitDone:
			case <-time.After(500 * time.Millisecond):
			}
			return Result{}, &WatchdogTimeoutError{
				Reason:        "idle_timeout",
				Elapsed:       time.Since(start),
				PartialOutput: outBuf.String(),
				Err:           context.DeadlineExceeded,
			}

		case <-hardCh:
			killCommandProcessGroup(cmd)
			select {
			case <-waitDone:
			case <-time.After(500 * time.Millisecond):
			}
			return Result{}, &WatchdogTimeoutError{
				Reason:        "hard_timeout",
				Elapsed:       time.Since(start),
				PartialOutput: outBuf.String(),
				Err:           context.DeadlineExceeded,
			}

		case <-ctx.Done():
			killCommandProcessGroup(cmd)
			select {
			case <-waitDone:
			case <-time.After(500 * time.Millisecond):
			}
			errCause := ctx.Err()
			reason := "canceled"
			if errors.Is(errCause, context.DeadlineExceeded) {
				reason = "context_deadline"
			}
			return Result{}, &WatchdogTimeoutError{
				Reason:        reason,
				Elapsed:       time.Since(start),
				PartialOutput: outBuf.String(),
				Err:           errCause,
			}
		}
	}
}

func (r cliToolRuntime) Close(context.Context) error {
	return nil
}

type GRPCToolClient interface {
	Invoke(ctx context.Context, command Command) (Result, error)
	Close(ctx context.Context) error
}

type GRPCToolClientFactory func(ctx context.Context) (GRPCToolClient, error)

func NewGRPCTool(name, description string, factory GRPCToolClientFactory) ToolSpec {
	return ToolSpec{
		Name:        name,
		Kind:        ToolKindGRPC,
		Description: description,
		Load: func(ctx context.Context) (ToolRuntime, error) {
			client, err := factory(ctx)
			if err != nil {
				return nil, err
			}
			return grpcToolRuntime{client: client}, nil
		},
	}
}

type grpcToolRuntime struct {
	client GRPCToolClient
}

func (r grpcToolRuntime) Invoke(ctx context.Context, command Command) (Result, error) {
	return r.client.Invoke(ctx, command)
}

func (r grpcToolRuntime) Close(ctx context.Context) error {
	return r.client.Close(ctx)
}

type MCPCallResult struct {
	Content string
	Meta    map[string]string
}

type MCPToolClient interface {
	CallTool(ctx context.Context, name string, args map[string]interface{}) (MCPCallResult, error)
	Close(ctx context.Context) error
}

type MCPToolClientFactory func(ctx context.Context) (MCPToolClient, error)

func NewMCPTool(name, remoteName, description string, factory MCPToolClientFactory) ToolSpec {
	remoteName = firstNonEmpty(strings.TrimSpace(remoteName), strings.TrimSpace(name))
	return ToolSpec{
		Name:        name,
		Kind:        ToolKindMCP,
		Description: description,
		Load: func(ctx context.Context) (ToolRuntime, error) {
			client, err := factory(ctx)
			if err != nil {
				return nil, err
			}
			return &mcpToolRuntime{
				client:     client,
				remoteName: remoteName,
			}, nil
		},
	}
}

func NewMCPToolWithParams(name, remoteName, description string, params *schema.ParamsOneOf, factory MCPToolClientFactory) ToolSpec {
	spec := NewMCPTool(name, remoteName, description, factory)
	spec.Params = params
	return spec
}

type mcpToolRuntime struct {
	client     MCPToolClient
	remoteName string
}

func (r *mcpToolRuntime) Invoke(ctx context.Context, command Command) (Result, error) {
	args := make(map[string]interface{}, len(command.Input))
	for key, value := range command.Input {
		args[key] = value
	}
	reply, err := r.client.CallTool(ctx, r.remoteName, args)
	if err != nil {
		return Result{}, err
	}
	return Result{
		CommandID:   firstNonEmpty(strings.TrimSpace(command.ID), command.Action),
		Observation: reply.Content,
		Done:        true,
		Meta:        cloneMeta(reply.Meta),
	}, nil
}

func (r *mcpToolRuntime) Close(ctx context.Context) error {
	return r.client.Close(ctx)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
