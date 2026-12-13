# Module Spec: 会话级工作区绑定与执行环境传播 (Session Workspace)

> **Module ID:** `domour.session.workspace`  
> **Status:** Approved  
> **Target Modules:** `ark/session`, `ark/spi/infra`, `internal/app/assistant`, `internal/engine`, `internal/bionic/tool`

---

## 1. Overview

为 `domour` 的 `Chat`、`Copilot`、`Autopilot` 三种执行模式提供统一且可持久化的**会话级工作区 (Session Workspace)** 契约，确保会话、工作流编排器 (`LocalOrchestrator` / `DaprWorkflowOrchestrator`) 与内置工具 (`run_command` / `grep_search` / `edit_file_lines` / `edit_file` / `get_runtime_info`) 在明确一致的工作区目录下执行，消除协议字段与底层工具执行环境之间的断层。

---

## 2. Core Specifications & Interface Contracts

### `SPEC-DOMOUR-WS-001` — 会话级工作区 SSOT 与自动继承
- **数据结构 (`ark/session/types.go`):**
  - `session.Session` 新增 `Workspace string \`json:"workspace,omitempty"\`` 字段，随 `SessionStore` 持久化。
- **解析与继承规则 (`internal/app/assistant` `Chat` / `Copilot` / `Autopilot`):**
  1. 对每轮请求提取 `reqWorkspace := strings.TrimSpace(req.Workspace)`；
  2. 若 `reqWorkspace != ""`，则作为本轮有效工作区 `effectiveWorkspace`，并在与 `sess.Workspace` 不同时更新 `sess.Workspace` 并通过 `s.store.SaveSession` 持久化；
  3. 若 `reqWorkspace == ""` 且 `sess.Workspace != ""`，则自动继承 `sess.Workspace` 作为 `effectiveWorkspace`；
  4. 将 `effectiveWorkspace` 注入 `ensureSessionContext(ctx, sessionID, effectiveWorkspace)` 及各模式 Prompt 构建器（`BuildChatPrompt`、`BuildCopilotPrompt`、`BuildAutopilotPrompt`）。
- **服务方法 (`AssistantService`):**
  - 提供 `GetSessionWorkspace(ctx context.Context, sessionID string) (string, error)` 与 `SetSessionWorkspace(ctx context.Context, sessionID, workspace string) error` 用于显式查询与更新会话工作区。

### `SPEC-DOMOUR-WS-002` — WorkflowInput 与 Orchestrator 双向同步
- **数据结构 (`ark/spi/infra/orchestrator.go`):**
  - `WorkflowInput` 新增 `Workspace string \`json:"workspace,omitempty"\`` 字段。
- **注入与同步:**
  - `Chat`、`Copilot`、`Autopilot` 在构造 `engine.AgentWorkflowInput` 时必须填入 `Workspace: effectiveWorkspace`。
  - `internal/engine/local_orchestrator.go:StartWorkflow` 双向同步 `wfInput.Workspace` 与 `providerruntime.RequestMetadata.Workspace`：
    - 若 `rmeta.Workspace == ""` 且 `wfInput.Workspace != ""`，回填 `rmeta.Workspace = strings.TrimSpace(wfInput.Workspace)`；
    - 若 `wfInput.Workspace == ""` 且 `rmeta.Workspace != ""`，回填 `wfInput.Workspace = strings.TrimSpace(rmeta.Workspace)`。
  - 确保下游 LLM/CLI Provider 与执行循环均感知一致的工作区。

### `SPEC-DOMOUR-WS-003` — 工具执行环境绑定 (`tool.Command.Meta`)
- **Orchestrator 工具注入 (`internal/engine/local_orchestrator.go`):**
  - 在 ReAct / 工具调用循环构造 `tool.Command` 时，必须自动写入：
    - `Meta["workspace"]`: 解析后的有效工作区（非空时注入）；
    - `Meta["session_id"]`: 当前 `wfInput.SessionID`（非空时注入）。
- **内置工具行为:**
  1. `NewShellTool` (`internal/bionic/tool/tools.go`) 与 `NewSearchGrepTool` (`internal/bionic/tool/tool_search.go`) 在未显式传入 `dir` 参数时，自动以 `command.Meta["workspace"]` 作为默认执行目录。
  2. `edit_file_lines` 与 `edit_file` (`internal/bionic/tool/tool_file.go`) 当传入相对路径 `path` 且 `command.Meta["workspace"]` 非空时，将其解析为 `filepath.Join(workspace, path)`；绝对路径保持不变。
  3. `get_runtime_info` (`internal/bionic/tool/tool_runtime.go`) 在返回 JSON 中同时输出 `"workspace"`（取自 `command.Meta["workspace"]`，为空时回退至 `os.Getwd()`）与 `"working_dir"`。

### `SPEC-DOMOUR-WS-004` — Durable / Autopilot 跨边界保真
- `WorkflowInput.Workspace` 必须支持 JSON 无损序列化与反序列化，确保在 Dapr / `AdaptiveOrchestrator` 等持久化工作流边界切换时工作区上下文不丢失。

---

## 3. Acceptance Criteria (BDD)

### Scenario 1: `SPEC-DOMOUR-WS-001` — 会话工作区持久化与空请求自动继承
- **Given** `SessionStore` 中会话 `"s-ws-1"` 尚未绑定工作区
- **When** 调用 `Chat` / `Copilot` / `Autopilot`（或 `SetSessionWorkspace`）传入 `workspace = "/tmp/proj-alpha"`
- **Then** `Session.Workspace` 被持久化为 `"/tmp/proj-alpha"`；后续同一会话请求即使未传 `workspace`（空字符串），`GetSessionWorkspace` 与下发给 Orchestrator 的 `WorkflowInput.Workspace` 仍自动继承 `"/tmp/proj-alpha"`
- **Mapped Test:** `internal/app/assistant/workspace_test.go:TestSessionWorkspacePersistenceAndInheritance`

### Scenario 2: `SPEC-DOMOUR-WS-002` & `SPEC-DOMOUR-WS-003` — Orchestrator 工具调用自动注入工作区
- **Given** `LocalOrchestrator` 启动工作流时传入 `WorkflowInput{SessionID: "s-ws-2", Workspace: "/tmp/proj-beta"}`
- **When** LLM 触发一次工具调用且未显式指定目录参数
- **Then** 传递给 `ExecutorClient.Execute` 的 `tool.Command.Meta["workspace"]` 为 `"/tmp/proj-beta"`，且 `Meta["session_id"]` 为 `"s-ws-2"`
- **Mapped Test:** `internal/engine/local_orchestrator_workspace_test.go:TestLocalOrchestrator_PropagatesWorkspaceMeta`

### Scenario 3: `SPEC-DOMOUR-WS-003` — 文件工具与 `get_runtime_info` 感知工作区
- **Given** `command.Meta["workspace"]` 设为临时测试目录 `wsDir`
- **When** 调用 `edit_file` / `edit_file_lines` 传入相对路径 `"notes.txt"`，或调用 `get_runtime_info`
- **Then** 文件工具在 `filepath.Join(wsDir, "notes.txt")` 上执行修改，且 `get_runtime_info` 返回的 `workspace` 字段等于 `wsDir`
- **Mapped Test:** `internal/bionic/tool/tool_file_test.go:TestFileAndRuntimeTools_ResolveWorkspace`

### Scenario 4: `SPEC-DOMOUR-WS-004` — `WorkflowInput.Workspace` 序列化保真
- **Given** 构造包含 `Workspace: "/tmp/proj-gamma"` 的 `infraspi.WorkflowInput`
- **When** 经 JSON `Marshal` 与 `Unmarshal` 往返转换
- **Then** 还原后的 `WorkflowInput.Workspace` 仍严格等于 `"/tmp/proj-gamma"`
- **Mapped Test:** `internal/engine/local_orchestrator_workspace_test.go:TestWorkflowInput_WorkspaceJSONRoundTrip`
