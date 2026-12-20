package tool

import (
	"context"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	publicskill "github.com/qtopie/domour/ark/skill"
	publictool "github.com/qtopie/domour/ark/tool"
)

func TestManagerExecutesInternalTool(t *testing.T) {
	manager := NewManager(WithCleanupInterval(0))
	defer manager.Close()

	if err := manager.Register(NewInternalTool("internal.echo", "echo", func(ctx context.Context, command Command) (Result, error) {
		return Result{Observation: command.Input["value"].(string), Done: true}, nil
	})); err != nil {
		t.Fatalf("register internal tool: %v", err)
	}

	result, err := manager.Execute(context.Background(), Command{
		ID:     "cmd-1",
		Action: "internal.echo",
		Input: map[string]interface{}{
			"value": "hello",
		},
	})
	if err != nil {
		t.Fatalf("execute internal tool: %v", err)
	}
	if result.Observation != "hello" {
		t.Fatalf("unexpected observation: %q", result.Observation)
	}
	if result.Meta["kind"] != string(ToolKindInternal) {
		t.Fatalf("unexpected kind meta: %#v", result.Meta)
	}
}

func TestManagerExecutesCLITool(t *testing.T) {
	manager := NewManager(WithCleanupInterval(0))
	defer manager.Close()

	if err := manager.Register(NewShellTool("run_command", "shell")); err != nil {
		t.Fatalf("register shell tool: %v", err)
	}

	command := "printf cli-ok"
	if runtime.GOOS == "windows" {
		command = "echo cli-ok"
	}

	result, err := manager.Execute(context.Background(), Command{
		Action: "run_command",
		Input: map[string]interface{}{
			"command": command,
		},
	})
	if err != nil {
		t.Fatalf("execute shell tool: %v", err)
	}
	if got := result.Observation; got == "" {
		t.Fatalf("expected shell output, got empty string")
	}
}

func TestManagerUnloadsIdleGRPCTool(t *testing.T) {
	manager := NewManager(WithCleanupInterval(0))
	defer manager.Close()

	var closed atomic.Int32
	spec := NewGRPCTool("grpc.echo", "grpc", func(context.Context) (GRPCToolClient, error) {
		return &fakeGRPCClient{closed: &closed}, nil
	})
	spec.IdleTTL = time.Millisecond
	if err := manager.Register(spec); err != nil {
		t.Fatalf("register grpc tool: %v", err)
	}

	result, err := manager.Execute(context.Background(), Command{Action: "grpc.echo"})
	if err != nil {
		t.Fatalf("execute grpc tool: %v", err)
	}
	if result.Observation != "grpc-ok" {
		t.Fatalf("unexpected grpc observation: %q", result.Observation)
	}

	time.Sleep(5 * time.Millisecond)
	if err := manager.UnloadIdle(context.Background()); err != nil {
		t.Fatalf("unload idle: %v", err)
	}
	if closed.Load() != 1 {
		t.Fatalf("expected grpc client to close once, got %d", closed.Load())
	}
}

func TestManagerExecutesMCPTool(t *testing.T) {
	manager := NewManager(WithCleanupInterval(0))
	defer manager.Close()

	if err := manager.Register(NewMCPTool("mcp.todo.list", "todo.list", "mcp", func(context.Context) (MCPToolClient, error) {
		return fakeMCPClient{}, nil
	})); err != nil {
		t.Fatalf("register mcp tool: %v", err)
	}

	result, err := manager.Execute(context.Background(), Command{
		Action: "mcp.todo.list",
		Input: map[string]interface{}{
			"status": "open",
		},
	})
	if err != nil {
		t.Fatalf("execute mcp tool: %v", err)
	}
	if result.Observation != "mcp:todo.list" {
		t.Fatalf("unexpected mcp observation: %q", result.Observation)
	}
}

type fakeGRPCClient struct {
	closed *atomic.Int32
}

func (f *fakeGRPCClient) Invoke(context.Context, Command) (Result, error) {
	return Result{Observation: "grpc-ok", Done: true}, nil
}

func (f *fakeGRPCClient) Close(context.Context) error {
	f.closed.Add(1)
	return nil
}

type fakeMCPClient struct{}

func (fakeMCPClient) CallTool(_ context.Context, name string, _ map[string]interface{}) (MCPCallResult, error) {
	return MCPCallResult{
		Content: "mcp:" + name,
		Meta: map[string]string{
			"remote_tool": name,
		},
	}, nil
}

func (fakeMCPClient) Close(context.Context) error {
	return nil
}

func TestManagerExecutesRuntimeInfoTool(t *testing.T) {
	manager, err := NewDefaultManager()
	if err != nil {
		t.Fatalf("failed to create default manager: %v", err)
	}
	defer manager.Close()

	result, err := manager.Execute(context.Background(), Command{
		Action: "get_runtime_info",
	})
	if err != nil {
		t.Fatalf("failed to execute get_runtime_info tool: %v", err)
	}

	if result.Observation == "" {
		t.Fatalf("expected non-empty observation from get_runtime_info")
	}

	if !strings.Contains(result.Observation, "go_version") {
		t.Fatalf("expected observation to contain 'go_version'")
	}
}

func TestLazySkillToolFiltering(t *testing.T) {
	rawSkill := `---
id: "plugin:sample"
name: "SamplePlugin"
description: "Sample plugin skill for lazy tool gating"
intent_tags:
  - "sample_tag"
  - "专属标签"
tools:
  - name: "sample.do_work"
    description: "Perform sample plugin work"
    parameters:
      type: object
      properties:
        project:
          type: string
---
# Sample Skill Instructions
Use sample.do_work to handle tasks.
`
	parsed, err := publicskill.ParseSkill(rawSkill)
	if err != nil {
		t.Fatalf("ParseSkill failed: %v", err)
	}
	if len(parsed.Tools) != 1 || parsed.Tools[0].Name != "sample.do_work" {
		t.Fatalf("expected parsed skill to preserve tool definition, got %+v", parsed.Tools)
	}
	publicskill.ReplaceByName(parsed)
	publictool.Register(publictool.Tool{
		Name:        "sample.do_work",
		Description: "Perform sample plugin work",
		Parameters:  string(parsed.Tools[0].Parameters),
		Act: func(ctx context.Context, input map[string]any) (string, error) {
			return "work-done", nil
		},
	})

	manager, err := NewDefaultManager()
	if err != nil {
		t.Fatalf("NewDefaultManager: %v", err)
	}
	defer manager.Close()

	ctx := context.Background()

	// 1. Before skill activation, List() contains sample.do_work, but ListActiveTools hides it.
	allTools := manager.List()
	hasSampleInAll := false
	for _, ti := range allTools {
		if ti.Name == "sample.do_work" {
			hasSampleInAll = true
			if ti.Params == nil {
				t.Fatalf("expected JSON schema parameters to be converted into ParamsOneOf")
			}
		}
	}
	if !hasSampleInAll {
		t.Fatalf("expected sample.do_work in List()")
	}

	activeTools := manager.ListActiveTools(ctx)
	for _, ti := range activeTools {
		if ti.Name == "sample.do_work" {
			t.Fatalf("expected sample.do_work to be gated (excluded) when SamplePlugin skill is inactive")
		}
	}

	// 2. Calling activate_skill unlocks sample.do_work and sets ActiveSkillPrompt.
	res, err := manager.Execute(ctx, Command{
		Action: "activate_skill",
		Input:  map[string]interface{}{"skill_name": "SamplePlugin"},
	})
	if err != nil {
		t.Fatalf("execute activate_skill: %v", err)
	}
	if !strings.Contains(res.Observation, "activated") {
		t.Fatalf("unexpected activate_skill observation: %q", res.Observation)
	}
	if !strings.Contains(manager.ActiveSkillPrompt(), "Sample Skill Instructions") {
		t.Fatalf("expected ActiveSkillPrompt to contain skill instructions, got %q", manager.ActiveSkillPrompt())
	}

	activeToolsAfter := manager.ListActiveTools(ctx)
	unlocked := false
	for _, ti := range activeToolsAfter {
		if ti.Name == "sample.do_work" {
			unlocked = true
			break
		}
	}
	if !unlocked {
		t.Fatalf("expected sample.do_work to be unlocked in ListActiveTools after activate_skill")
	}

	// 3. Clearing active skills gates it again, and DetectActiveSkill unlocks it on intent match.
	manager.ClearActiveSkills()
	for _, ti := range manager.ListActiveTools(ctx) {
		if ti.Name == "sample.do_work" {
			t.Fatalf("expected sample.do_work to be gated again after ClearActiveSkills()")
		}
	}

	matched := manager.DetectActiveSkill(ctx, "请帮我处理一下专属标签任务")
	if matched != "SamplePlugin" {
		t.Fatalf("expected DetectActiveSkill to match SamplePlugin, got %q", matched)
	}
	unlockedByIntent := false
	for _, ti := range manager.ListActiveTools(ctx) {
		if ti.Name == "sample.do_work" {
			unlockedByIntent = true
			break
		}
	}
	if !unlockedByIntent {
		t.Fatalf("expected sample.do_work to be unlocked after DetectActiveSkill match")
	}

	publicskill.Unregister("SamplePlugin")
	publictool.Unregister("sample.do_work")
}

func TestSyncPublicTools_UnregisterReconciliation(t *testing.T) {
	manager := NewManager(WithCleanupInterval(0))
	defer manager.Close()

	toolName := "ephemeral.cluster.tool"
	defer publictool.Unregister(toolName)

	publictool.Register(publictool.Tool{
		Name:        toolName,
		Description: "v1 cluster tool",
		Parameters:  `{"type":"object"}`,
		Act: func(ctx context.Context, input map[string]any) (string, error) {
			return "v1-ok", nil
		},
	})

	found := false
	for _, ti := range manager.List() {
		if ti.Name == toolName {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected %s to appear in manager.List() after registration", toolName)
	}

	// Unregister from publictool -> should be pruned on next List()/SyncPublicTools()
	publictool.Unregister(toolName)
	for _, ti := range manager.List() {
		if ti.Name == toolName {
			t.Fatalf("expected unregistered public tool %s to be pruned from manager.List()", toolName)
		}
	}
}

func TestNewDefaultManager_CanonicalToolNames(t *testing.T) {
	manager, err := NewDefaultManager()
	if err != nil {
		t.Fatalf("NewDefaultManager failed: %v", err)
	}
	defer manager.Close()

	expected := []string{
		"run_command",
		"manage_task",
		"grep_search",
		"read_file",
		"write_file",
		"list_dir",
		"find_files",
		"edit_file_lines",
		"edit_file",
		"get_runtime_info",
		"delegate_copilot",
		"run_agentic_cli",
		"activate_skill",
		"update_steps",
		"ask_question",
		"schedule",
	}
	legacy := []string{
		"shell.exec",
		"search.grep",
		"file.edit_lines",
		"file.replace",
		"runtime.info",
		"delegate.copilot",
		"agentic_cli",
	}

	nameRe := regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	listed := manager.List()
	found := make(map[string]ToolInfo, len(listed))
	for _, ti := range listed {
		found[ti.Name] = ti
	}

	for _, name := range expected {
		ti, ok := found[name]
		if !ok {
			t.Fatalf("expected canonical builtin tool %q to be registered", name)
		}
		if !nameRe.MatchString(ti.Name) {
			t.Fatalf("canonical tool %q does not match ^[a-z][a-z0-9_]*$", ti.Name)
		}
		if got := SanitizeToolName(ti.Name); got != ti.Name {
			t.Fatalf("SanitizeToolName(%q) = %q, want unchanged", ti.Name, got)
		}
	}

	for _, oldName := range legacy {
		if _, ok := found[oldName]; ok {
			t.Fatalf("legacy tool name %q should not be registered", oldName)
		}
		if _, err := manager.Execute(context.Background(), Command{Action: oldName}); err == nil {
			t.Fatalf("expected error executing removed legacy tool %q", oldName)
		}
	}
}

func TestRunCommand_SchemaAndStdin(t *testing.T) {
	info := GetToolSchema("run_command")
	if info == nil || info.ParamsOneOf == nil {
		t.Fatal("expected run_command schema to be defined")
	}
	js, err := info.ParamsOneOf.ToJSONSchema()
	if err != nil {
		t.Fatalf("ToJSONSchema failed: %v", err)
	}
	props, _ := js["properties"].(map[string]any)
	for _, field := range []string{"command", "dir", "timeout", "stdin", "background"} {
		if _, ok := props[field]; !ok {
			t.Fatalf("expected %q property in run_command schema", field)
		}
	}

	if runtime.GOOS == "windows" {
		t.Skip("POSIX cat stdin test")
	}

	manager := NewManager(WithCleanupInterval(0))
	defer manager.Close()
	if err := manager.Register(NewShellTool("run_command", "shell")); err != nil {
		t.Fatalf("register run_command: %v", err)
	}

	res, err := manager.Execute(context.Background(), Command{
		Action: "run_command",
		Input: map[string]interface{}{
			"command": "cat",
			"stdin":   "hello-from-stdin",
			"timeout": 2,
		},
	})
	if err != nil {
		t.Fatalf("run_command with stdin failed: %v", err)
	}
	if res.Observation != "hello-from-stdin" {
		t.Fatalf("expected 'hello-from-stdin', got %q", res.Observation)
	}
}

func TestRunAgenticCLI_SchemaIncludesTimeout(t *testing.T) {
	spec := NewAgenticCLITool()
	if spec.Params == nil {
		t.Fatal("expected run_agentic_cli Params to be non-nil")
	}
	js, err := spec.Params.ToJSONSchema()
	if err != nil {
		t.Fatalf("ToJSONSchema failed: %v", err)
	}
	props, _ := js["properties"].(map[string]any)
	for _, field := range []string{"cli", "prompt", "model", "workspace", "timeout"} {
		if _, ok := props[field]; !ok {
			t.Fatalf("expected %q property in run_agentic_cli schema", field)
		}
	}
}

func TestListActiveToolsForProfile(t *testing.T) {
	mgr, err := NewDefaultManager()
	if err != nil {
		t.Fatalf("NewDefaultManager: %v", err)
	}
	defer mgr.Close()

	// 1. run_command must preserve ToolKindCLI
	all := mgr.List()
	var runCmdKind ToolKind
	for _, ti := range all {
		if ti.Name == "run_command" {
			runCmdKind = ti.Kind
			break
		}
	}
	if runCmdKind != ToolKindCLI {
		t.Fatalf("expected run_command kind=%q, got %q", ToolKindCLI, runCmdKind)
	}

	// 2. reviewer role excludes write, exec, delegate, schedule; retains read_only & planning
	revTools := mgr.ListActiveToolsForProfile(context.Background(), ToolFilterProfile{
		Mode:       "reply",
		Role:       "reviewer",
		TargetCore: "primary",
	})
	revMap := make(map[string]bool, len(revTools))
	for _, ti := range revTools {
		revMap[ti.Name] = true
	}
	for _, allowed := range []string{"read_file", "list_dir", "find_files", "grep_search", "get_runtime_info", "update_steps", "ask_question", "activate_skill"} {
		if !revMap[allowed] {
			t.Fatalf("expected reviewer profile to keep %q", allowed)
		}
	}
	for _, excluded := range []string{"write_file", "edit_file", "edit_file_lines", "run_command", "manage_task", "delegate_copilot", "run_agentic_cli", "schedule"} {
		if revMap[excluded] {
			t.Fatalf("expected reviewer profile to exclude %q", excluded)
		}
	}

	// 3. secondary + chat(reply) excludes delegate & schedule, keeps file/exec tools
	secTools := mgr.ListActiveToolsForProfile(context.Background(), ToolFilterProfile{
		Mode:       "reply",
		TargetCore: "secondary",
	})
	secMap := make(map[string]bool, len(secTools))
	for _, ti := range secTools {
		secMap[ti.Name] = true
	}
	for _, allowed := range []string{"read_file", "write_file", "run_command", "manage_task", "update_steps"} {
		if !secMap[allowed] {
			t.Fatalf("expected secondary chat profile to keep %q", allowed)
		}
	}
	for _, excluded := range []string{"delegate_copilot", "run_agentic_cli", "schedule"} {
		if secMap[excluded] {
			t.Fatalf("expected secondary chat profile to exclude %q", excluded)
		}
	}
}

func TestAgenticCLIDefs_IncludesCodex(t *testing.T) {
	var codexDef *agenticCLIDef
	for i := range agenticCLIDefs {
		if agenticCLIDefs[i].name == "codex" {
			codexDef = &agenticCLIDefs[i]
			break
		}
	}
	if codexDef == nil {
		t.Fatal("expected codex in agenticCLIDefs")
	}
	got := codexDef.args("fix bug", "o3", "/tmp/ws")
	want := []string{"exec", "--sandbox", "workspace-write", "--skip-git-repo-check", "-m", "o3", "-C", "/tmp/ws", "fix bug"}
	if len(got) != len(want) {
		t.Fatalf("codex args = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("codex args[%d] = %q, want %q (full=%v)", i, got[i], want[i], got)
		}
	}
}

func TestListActiveTools_SkillCannotHideBuiltinTools(t *testing.T) {
	const skillName = "TempBuiltinClaimingSkill"
	publicskill.Register(publicskill.Skill{
		ID:          "test:claim-builtin",
		Name:        skillName,
		Description: "Skill claiming read_file in frontmatter",
		Tools: []publicskill.ToolDefinition{
			{Name: "read_file", Description: "Built-in read_file"},
		},
	})
	defer publicskill.Unregister(skillName)

	manager, err := NewDefaultManager()
	if err != nil {
		t.Fatalf("NewDefaultManager: %v", err)
	}
	defer manager.Close()

	active := manager.ListActiveTools(context.Background())
	foundReadFile := false
	for _, ti := range active {
		if ti.Name == "read_file" {
			foundReadFile = true
			break
		}
	}
	if !foundReadFile {
		t.Fatal("expected core builtin tool read_file to remain active even when claimed by an inactive skill")
	}
}
