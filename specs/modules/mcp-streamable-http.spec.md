# Module Spec: MCP Streamable HTTP 客户端与传输路由统一 (`mcp.streamable-http`)

- **Module ID:** `domour.mcp.streamable-http`
- **Status:** Approved
- **Target Modules:** `internal/config`, `internal/infra/mcp`, `internal/bionic/tool`, `internal/app/assistant`

---

## 1. Overview

为 `domour` 的 MCP 基础设施层补齐符合 **MCP Streamable HTTP (`2025-03-26`)** 规范的原生客户端实现，并修复配置加载层将仅有 `url` 的 MCP Server 误判为 `stdio` 导致 `exec: no command` 报错的问题；同时完善配置规范化、可选 HTTP Header 透传、每节点初始化超时与离线容错，以及 `internal/app/assistant` 的 `slog` 日志规范对齐。

### 解决的问题
1. **传输误判 (`exec: no command`):** `.agents/mcp_config.json` 或 `~/.domour/mcp_config.json` 中仅填写 `"url"`（如 `wails3-app`: `http://127.0.0.1:9099/mcp`）时，`loadMCPServerMap` 无条件回退为 `type = "stdio"`，导致尝试执行空命令报错。
2. **协议缺失:** `internal/infra/mcp` 仅有 `stdio` 与旧版 `sse` 客户端，缺少新版 Streamable HTTP 传输支持。
3. **启动容错与可观测性:** 远端或仅在调试模式开启的 MCP Server（如未开启 `WAILS_MCP=1` 时的 `127.0.0.1:9099/mcp`）离线时，应带独立短超时并优雅降级跳过，不得阻塞整体工具装载或污染主流程；此外 `Starting internal brain HTTP on ...` 需按统一 `slog` 规范输出。

---

## 2. Interface / API Contract

### 2.1 Config Schema (`internal/config/config.go`)
- `MCPServerConfig` 扩展可选字段：
  ```go
  type MCPServerConfig struct {
      Type    string            `json:"type"` // "stdio", "sse", "streamable-http", "dapr"
      Command string            `json:"command,omitempty"`
      Args    []string          `json:"args,omitempty"`
      Env     map[string]string `json:"env,omitempty"`
      URL     string            `json:"url,omitempty"`
      Headers map[string]string `json:"headers,omitempty"`
      AppID   string            `json:"app_id,omitempty"`
  }
  ```
- 支持的 `type` 规范值及别名：
  - `"stdio"`
  - `"sse"`
  - `"streamable-http"`（别名：`"http"`, `"streamable_http"`，大小写不敏感并做 `TrimSpace` 规范化）
- **Headers 透传:** `MCPServerConfig.Headers` 中的键值对在发起 Streamable HTTP 请求时注入 HTTP 请求头。

### 2.2 Streamable HTTP Client (`internal/infra/mcp/streamable_http.go`)
- 构造函数：
  ```go
  func NewStreamableHTTPClient(endpointURL string, headers map[string]string) *StreamableHTTPClient
  ```
- 实现 `mcp.Client` 接口：
  - `Initialize(ctx context.Context) error`
    1. 向 `endpointURL` 发送 `POST` JSON-RPC 2.0 `initialize` 请求（`ProtocolVersion: "2025-03-26"`），请求头包含 `Content-Type: application/json`、`Accept: application/json, text/event-stream`，注入自定义 `headers` 及当前 `ctx` 的 W3C `TraceContext` (`traceparent` / `tracestate`)。
    2. 校验服务端响应（支持 `application/json` 单包响应或 `text/event-stream` SSE 事件流响应），若响应头携带 `Mcp-Session-Id`，记录并绑定为当前会话 ID；若 `status >= 400`，返回包含状态码与摘要的明确错误。
    3. 紧接着发送 `notifications/initialized`（HTTP `POST`，携带 `Mcp-Session-Id`），若返回 HTTP `200`/`202`/`204` 均视为成功；仅对非通知型 JSON-RPC 错误或严重传输失败返回错误。
  - `ListTools(ctx context.Context) ([]ToolDefinition, error)`
    - 发送 `tools/list` 请求并携带 `Mcp-Session-Id` 与 W3C `TraceContext`，解码返回 `[]ToolDefinition`。
  - `CallTool(ctx context.Context, name string, arguments map[string]interface{}) (*CallToolResult, error)`
    - 发送 `tools/call` 请求并携带 `Mcp-Session-Id` 与 W3C `TraceContext`，解码返回 `*CallToolResult`；遇到 JSON-RPC `Error` 时返回带错误码和消息的 `error`。
  - `Close() error`
    - 幂等关闭：若已持有 `Mcp-Session-Id`，使用短超时向 `endpointURL` 发送 `DELETE` 请求并携带 `Mcp-Session-Id`（Best-Effort 清理，服务端返回 `404`/`405`/不可达时忽略错误并安全关闭空闲连接）。

### 2.3 传输推断与装载防御 (`internal/bionic/tool/mcp_loader.go`)
- 导出辅助函数：
  ```go
  func ResolveMCPServerType(cfg config.MCPServerConfig) string
  ```
- **推断与规范化优先级:**
  1. 对 `cfg.Type` 执行 `strings.ToLower(strings.TrimSpace(cfg.Type))`：
     - `"http"`、`"streamable_http"`、`"streamable-http"` -> `"streamable-http"`
     - `"sse"` -> `"sse"`
     - `"stdio"` -> `"stdio"`
     - 其他非空值原样返回规范化小写值。
  2. 当 `cfg.Type == ""` 时：
     - 若 `strings.TrimSpace(cfg.Command) != ""` -> `"stdio"`
     - 否则若 `strings.TrimSpace(cfg.URL) != ""`：
       - 解析 URL `Path`（去除末尾 `/` 并转小写）：若以 `/sse` 结尾 -> `"sse"`；否则（含 `/mcp` 或通用 HTTP MCP 端点）-> `"streamable-http"`。
     - 否则返回 `""`（无效配置）。
- **防御校验与离线弹性:**
  - `stdio` 类型若 `strings.TrimSpace(Command) == ""`，以 `slog.Warn` 记录并跳过，禁止触发 `exec: no command`。
  - `sse` / `streamable-http` 类型若 `strings.TrimSpace(URL) == ""`，以 `slog.Warn` 记录并跳过。
  - 每个远端 MCP Server 在 `Initialize` / `ListTools` 时施加独立短超时保护（避免单节点不可达拖垮整个启动或阻塞其他 Server 注册）；连接被拒或超时时记录结构化警告/调试信息并继续加载其余 Server。

### 2.4 Unified Observability Alignment (`internal/app/assistant/app.go`)
- 将 `internal/app/assistant/app.go` 中的 `fmt.Println("Starting internal brain HTTP on", a.httpAddr)`（同步与异步启动入口）及相邻裸控制台打印对齐为 `slog.InfoContext` / `slog.Info`，符合 `AGENTS.md` §6 `slog`-only 规范。

---

## 3. Acceptance Criteria (BDD)

### Feature: Streamable HTTP 协议客户端生命周期

#### Scenario 1: [SPEC-MCP-HTTP-001] JSON 响应握手、Session 传播、自定义头、W3C Trace 与资源释放
- **Given** 一个符合 MCP Streamable HTTP 规范的 `httptest.Server`，要求在 `initialize` 返回 `application/json` 及响应头 `Mcp-Session-Id: sess-123`，并在后续 `notifications/initialized`、`tools/list`、`tools/call` 与 `DELETE` 关闭请求中校验 `Mcp-Session-Id`、自定义请求头 `Authorization` 及 W3C `traceparent`
- **When** 使用 `NewStreamableHTTPClient(server.URL+"/mcp", map[string]string{"Authorization": "Bearer tok"})` 并依次在带 Span 的 `ctx` 下执行 `Initialize`、`ListTools`、`CallTool` 与 `Close`
- **Then** 所有请求均携带正确的 Header、`Mcp-Session-Id` 与 `traceparent`，工具列表与工具调用结果准确解析，且 `Close` 触发携带 `Mcp-Session-Id` 的 `DELETE` 请求且幂等无错
- **Mapped Test:** `internal/infra/mcp/streamable_http_test.go:TestStreamableHTTPClient_JSONLifecycle`

#### Scenario 2: [SPEC-MCP-HTTP-002] SSE 响应流解包、通知过滤与 JSON-RPC 错误透传
- **Given** 一个对 HTTP `POST` 返回 `Content-Type: text/event-stream` 的 Streamable HTTP Mock 服务端，先推送 `notifications/progress` 通知事件，再推送对应请求 `id` 的 JSON-RPC 响应事件（含成功结果与 `-32602` JSON-RPC 错误场景）
- **When** 调用 `Initialize`、`ListTools` 与返回 JSON-RPC Error 的 `CallTool`
- **Then** 客户端正确跳过中间通知事件并精确匹配同 `ID` 响应，`ListTools` 成功返回工具定义，`CallTool` 返回包含 `-32602` 错误信息的 `error`
- **Mapped Test:** `internal/infra/mcp/streamable_http_test.go:TestStreamableHTTPClient_SSEResponseAndErrors`

### Feature: 传输类型自动推断与离线弹性装载

#### Scenario 3: [SPEC-MCP-HTTP-003] 传输类型推断、别名归一与空 Command 防御
- **Given** 多组 `MCPServerConfig`：仅有 `url: "http://127.0.0.1:9099/mcp"`、仅有 `url: "http://127.0.0.1:8080/sse"`、显式 `type: "http"` / `"streamable_http"` / `"streamable-http"`、仅有 `command: "wails3"`、以及空 `command` 的 `stdio`
- **When** 调用 `ResolveMCPServerType`
- **Then** 分别精准解析为 `"streamable-http"`、`"sse"`、`"streamable-http"`、`"stdio"`；空 `command` 的 `stdio` 在装载阶段被安全跳过而不触发 `start process: exec: no command`
- **Mapped Test:** `internal/bionic/tool/mcp_loader_test.go:TestResolveMCPServerTypeAndValidation`

#### Scenario 4: [SPEC-MCP-HTTP-004] 端到端动态工具注册调用与不可达端点非阻塞容错
- **Given** 一份包含可达的本地 Streamable HTTP MCP Server（例如模拟 `wails3-app` 工具）以及一个已关闭端口（不可达端点）的 MCP 配置
- **When** 调用 `Manager.LoadMCPServers(ctx)`
- **Then** 不可达端点在超时/连接拒绝后被优雅跳过且不阻塞也不返回致命错误，可达的 Streamable HTTP Server 的工具成功注册为 `<server>.<tool>` 并可通过 `Manager` 正常执行返回结果
- **Mapped Test:** `internal/bionic/tool/mcp_loader_test.go:TestLoadMCPServers_StreamableHTTPAndOfflineResilience`
