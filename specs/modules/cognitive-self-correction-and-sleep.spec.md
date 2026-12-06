# Module Spec: Domour 脑模型多模态执行守卫、自我纠正与睡眠记忆巩固 (`Cognitive Self-Correction & Sleep`)

- **Associated RFC / Specs:** [`spi-framework.spec.md`](file:///home/qtopierw/workspace/projects/domour/specs/modules/spi-framework.spec.md), [`agent-supervisor.spec.md`](file:///home/qtopierw/workspace/projects/domour/specs/modules/agent-supervisor.spec.md), [`provider-auto-fallback.spec.md`](file:///home/qtopierw/workspace/projects/domour/specs/modules/provider-auto-fallback.spec.md)
- **Host Extension Spec:** [`autonomous-self-correction-and-patrol.spec.md`](file:///home/qtopierw/workspace/projects/cosmos-star/specs/modules/autonomous-self-correction-and-patrol.spec.md)
- **Status:** Approved (Phase 0 Baseline — aligned with existing `ark/spi/cognition`, `internal/brain/*`, `internal/engine/execution_policy.go`, plus `SessionLocker` compression guard & unified `Skill` prompt wiring)
- **Author:** AI Architecture Team
- **Created Date:** 2026-11-26
- **Scope:** `domour` (`ark/spi/cognition`, `ark/spi/infra`, `internal/config`, `internal/bionic/tool`, `internal/engine`, `internal/brain`, `internal/app/assistant`)

---

## 1. 架构定位与职责边界 (Overview & Architectural Boundaries)

### 1.1 问题背景
1. **同步调用策略不可一刀切**：`domour` 对外提供 `chat`、`copilot`、`autopilot` 三种截然不同的工作模式：
   - `chat`：面向即时对话交互，工具调用期望短平快；
   - `copilot`：面向编码辅助与工程诊断（构建/测试/脚本分析可能持续数十秒至数分钟，且依赖输出流进展判断存活）；
   - `autopilot`：面向长程多步自治执行（可能跨节点/长时间运行）。
   当前 `internal/app/assistant/chat.go`、`copilot.go`、`autopilot.go` 硬编码了 `5 * time.Minute` 等待上限，且 `internal/bionic/tool/tools.go` 既无按模式差异化的进度/静默看门狗，也无进程组回收（导致 `cosmos-star version` 等阻塞命令长期悬挂甚至在超时后继续后台泄漏为孤儿进程）；同时 `LocalOrchestrator.StartWorkflow` 使用 `context.WithoutCancel(ctx)` 且未暴露取消传播通道。
2. **清醒自省（巡检/纠偏）、回想、反思与睡眠整理/深度记忆属于脑模型内生能力**：
   - `domour` 自身应当自包含**大脑（Cerebrum）**、**小脑（Cerebellum）**、**意识自省守护体（Consciousness）**、**回想与反思（Recall / Reflect）**、**睡眠巩固与深度记忆（Sleep Consolidation / Deep Memory）**，以及分模式可配置的执行守卫策略。
   - **宿主可扩展原则**：严格遵循 `ark/spi/` 中性 SPI 与 `AppOption` 依赖注入规范（`[SPEC-SPI-006]`、`[SPEC-SPI-007]`）。`domour` 定义中性 `ark/spi/cognition` 契约并提供零外部依赖的单机默认实现（内存/本地文件）；`cosmos-star` 等宿主通过 SPI 实现并挂载宿主探针、快反射修复器、集群共享深度记忆存储、审批门禁与渠道通知。

### 1.2 DI 扩展入口 (`App` 函数选项)
在 `internal/app/assistant/app.go` 扩展以下可选 `AppOption`（未注入时退化为单机零外部依赖默认值）：
- `WithExecutionPolicies(policies map[ExecutionMode]ModeExecutionPolicy)`
- `WithDeepMemoryStore(store cognition.DeepMemoryStore)`
- `WithSensorProbe(probe cognition.SensorProbe)`（支持多探针追加注册）
- `WithReflexHandler(handler cognition.ReflexHandler)`（支持多快反射处理器追加注册）
- `WithNotificationSink(sink cognition.NotificationSink)`
- `WithApprovalGate(gate cognition.ApprovalGate)`
- `WithConsciousness(c *brain.ConsciousnessDaemon)` / `WithConsciousnessConfig(cfg ConsciousnessConfig)`

---

## 2. 模式感知执行守卫与进度看门狗 (`chat` / `copilot` / `autopilot`)

### 2.1 数据模型与可配置优先级 (`ModeExecutionPolicy`)

严禁在工具执行或编排流等待中写死固定超时时间。所有超时与熔断阈值均封装在 `ModeExecutionPolicy` 中：

```go
package engine // 同时在 ark/spi/cognition 或 internal/config 保持中性映射

import "time"

type ExecutionMode string

const (
	ModeChat      ExecutionMode = "chat"
	ModeCopilot   ExecutionMode = "copilot"
	ModeAutopilot ExecutionMode = "autopilot"
)

// ModeExecutionPolicy defines mode-aware watchdog and circuit-breaker policies.
// A duration <= 0 disables that specific timer rather than imposing an arbitrary cap.
type ModeExecutionPolicy struct {
	Mode                      ExecutionMode `json:"mode"`
	ToolIdleTimeout           time.Duration `json:"tool_idle_timeout"`           // Progress/silence watchdog: resets whenever stdout/stderr/progress heartbeat arrives; 0 disables idle kill
	ToolHardTimeout           time.Duration `json:"tool_hard_timeout"`           // Upper synchronous safety cap for a single tool call; 0 inherits workflow/caller ctx
	WorkflowTimeout           time.Duration `json:"workflow_timeout"`            // Synchronous stream wait budget replacing hardcoded 5m; 0 follows caller ctx
	SameToolTimeoutBreaker    int           `json:"same_tool_timeout_breaker"`   // Consecutive timeouts on same tool before circuit-breaker fires (0 = disabled)
	ConsecutiveFailureBreaker int           `json:"consecutive_failure_breaker"` // Consecutive tool errors before synthesis handoff (0 = disabled)
}
```

#### 四级覆盖优先级 (Precedence Hierarchy — 从高到低)
1. **单次工具显式参数**：调用方/模型传入的 `input.timeout`（秒）。
2. **单次请求/工作流覆盖**：`WorkflowInput.Policy`（允许上游会话/任务按单次请求覆写）。
3. **全局/配置文件策略**：`DomourConfig.ExecutionPolicies[mode]`（通过 `internal/config/config.go` 热加载）。
4. **分模式推荐默认基线**（仅作可覆盖默认值，不写死强约束）：
   - `chat`：交互响应优先（示例基线：`ToolIdleTimeout = 20s`、`ToolHardTimeout = 45s`、`WorkflowTimeout = 3m`、`SameToolTimeoutBreaker = 2`、`ConsecutiveFailureBreaker = 3`）；
   - `copilot`：工程诊断/构建测试优先（示例基线：`ToolIdleTimeout = 60s`、`ToolHardTimeout = 5m`、`WorkflowTimeout = 15m`、`SameToolTimeoutBreaker = 2`、`ConsecutiveFailureBreaker = 4`）；
   - `autopilot`：长程自治任务优先（示例基线：`ToolIdleTimeout = 120s`、`ToolHardTimeout = 0`（依赖静默探测与外部取消）、`WorkflowTimeout = 0`（由调用方 `ctx` 驱动）、`SameToolTimeoutBreaker = 3`、`ConsecutiveFailureBreaker = 5`）。

### 2.2 小脑命令执行守卫与进程组隔离 (`internal/bionic/tool/tools.go`)
- `cliToolRuntime.Invoke` 与 `NewShellTool`：
  1. **进程组隔离**：Unix/Linux 下启动子进程设置 `SysProcAttr{Setpgid: true}`；一旦发生闲置超时、硬超时或上游 `ctx.Done()`，立即执行 `syscall.Kill(-pid, syscall.SIGKILL)`（非 Unix 平台回退 `cmd.Process.Kill()`），回收整个衍生子进程树（如 `sh -> cosmos-star`），杜绝孤儿进程泄漏。
  2. **流式探活重置静默计时器（Progress-Aware Idle Watchdog）**：实时读取子进程的 `stdout`/`stderr` 增量写入受限环形缓冲区；只要有任意新输出字节刷新，即重置 `ToolIdleTimeout` 计时器。因此 `copilot` / `autopilot` 下持续输出日志的编译/测试命令不会误杀，而像 `cosmos-star version` 这类无输出或停滞的进程会在 `ToolIdleTimeout` 到期时被迅速截断。
  3. **截断部分输出随错返还**：超时中断后必须把已捕获的有界首尾摘要（stdout/stderr snippet）、耗时与中断原因（`idle_timeout` / `hard_timeout` / `canceled`）打包返回。

### 2.3 工作流取消传播与 ReAct 实时自纠 (`internal/engine/local_orchestrator.go`)
1. **消除 `WithoutCancel` 泄漏**：在 `ark/spi/infra/orchestrator.go` 的 `AgentOrchestrator`（或扩展接口）与 `LocalOrchestrator` 增加 `CancelWorkflow(workflowID string) error`。`StartWorkflow` 为工作流维护独立的 `context.WithCancel` 子上下文并登记到活跃工作流表；当外层 `chat.go` / `copilot.go` / `autopilot.go` 遭遇 `ctx.Done()` 或 `WorkflowTimeout` 时，**必须**调用 `CancelWorkflow(workflowID)` 立即传播取消并释放底层工具子进程树。
2. **结构化 `[Cerebellum Watchdog]` 同轮自纠**：在 `runReActLoop` 中，针对单次工具调用应用解析后的 `ModeExecutionPolicy`（按 `Stage` 映射为 `chat` / `copilot` / `autopilot`）。当工具触发 `ToolIdleTimeout` 或 `ToolHardTimeout` 时：
   - 构造结构化 `schema.Tool` Observation 喂回当前推理链（包含 `tool`、`reason`、`elapsed_ms`、`partial_output` 及自纠引导 `hint`，如提示检查是否为交互式/常驻命令或改用 `--version`、内置诊断工具）；
   - 记录一次 `ToolWatchdog` 情景事件到 `DeepMemoryStore`（若配置），使大脑在同一轮内自我纠正策略，无需拖死整个会话。
3. **连续超时/失败熔断**：同一工具连续超时达到 `SameToolTimeoutBreaker` 或连续工具报错达到 `ConsecutiveFailureBreaker` 时，在注入提示中明确禁止继续盲目重试该工具，并直接解绑工具推进合成最终可读答复。

---

## 3. Domour 原生大脑自省、回想、反思与睡眠整理架构 (`ark/spi/cognition` & `internal/brain`)

### 3.1 中性认知扩展 SPI (`ark/spi/cognition/`)

在 `../domour/ark/spi/cognition/` 下定义与基础设施解耦的纯 Go 接口契约（宿主如 `cosmos-star` 基于此扩展）：

```go
package cognition

import (
	"context"
	"time"
)

type Severity string

const (
	SeverityInfo     Severity = "info"
	SeverityDegraded Severity = "degraded"
	SeverityCritical Severity = "critical"
)

// SensoryAnomaly represents an abnormal signal perceived by a SensorProbe during awake introspection.
type SensoryAnomaly struct {
	ID         string                 `json:"id"`          // Deterministic incident key, e.g. "probe:surrealdb"
	Source     string                 `json:"source"`      // "sensor" | "tool_watchdog" | "channel" | "runtime"
	Severity   Severity               `json:"severity"`    // "info" | "degraded" | "critical"
	Summary    string                 `json:"summary"`
	Details    map[string]interface{} `json:"details,omitempty"`
	ObservedAt time.Time              `json:"observed_at"`
}

// ReflexOutcome represents the result of a fast Cerebellum ReflexHandler attempt.
type ReflexOutcome struct {
	Handled     bool     `json:"handled"`
	Resolved    bool     `json:"resolved"`
	ActionTaken string   `json:"action_taken"`
	Notes       string   `json:"notes,omitempty"`
}

// SensorProbe observes runtime, host, or external world signals for awake introspection.
type SensorProbe interface {
	Name() string
	Probe(ctx context.Context) ([]SensoryAnomaly, error)
}

// ReflexHandler executes deterministic, low-latency self-healing without LLM invocation (Cerebellum).
type ReflexHandler interface {
	Name() string
	CanHandle(anomaly SensoryAnomaly) bool
	Handle(ctx context.Context, anomaly SensoryAnomaly) (*ReflexOutcome, error)
}

// Episode captures a short-term trace (tool timeout, self-correction, anomaly, or interaction insight)
// to be recalled and consolidated during sleep.
type Episode struct {
	ID           string                 `json:"id"`
	SessionID    string                 `json:"session_id,omitempty"`
	Category     string                 `json:"category"` // "tool_self_correction" | "anomaly" | "interaction"
	Summary      string                 `json:"summary"`
	Outcome      string                 `json:"outcome,omitempty"`
	Metadata     map[string]interface{} `json:"metadata,omitempty"`
	Consolidated bool                   `json:"consolidated"`
	CreatedAt    time.Time              `json:"created_at"`
}

// DeepMemoryItem represents a distilled long-term lesson, semantic fact, or procedural rule.
type DeepMemoryItem struct {
	ID           string    `json:"id"`
	Scope        string    `json:"scope"`        // "global" | "session:<id>" | "tool:<name>"
	Kind         string    `json:"kind"`         // "lesson" | "fact" | "rule" | "preference"
	Content      string    `json:"content"`      // Distilled actionable knowledge
	Keywords     []string  `json:"keywords,omitempty"`
	Confidence   float64   `json:"confidence"`   // 0.0 ~ 1.0
	HitCount     int       `json:"hit_count"`
	SourceIDs    []string  `json:"source_ids,omitempty"`
	UpdatedAt    time.Time `json:"updated_at"`
	LastRecalled time.Time `json:"last_recalled_at,omitempty"`
}

// DeepMemoryStore persists episodic traces and consolidated long-term memories.
type DeepMemoryStore interface {
	SaveEpisode(ctx context.Context, ep Episode) error
	ListPendingEpisodes(ctx context.Context, limit int) ([]Episode, error)
	MarkEpisodesConsolidated(ctx context.Context, ids []string) error
	UpsertMemory(ctx context.Context, item DeepMemoryItem) error
	Recall(ctx context.Context, query string, scope string, topK int) ([]DeepMemoryItem, error)
	Prune(ctx context.Context, minConfidence float64, maxAge time.Duration) (int, error)
}

// NotificationEvent emits concise introspection/self-heal/sleep digests to registered sinks.
type NotificationEvent struct {
	IncidentID     string   `json:"incident_id,omitempty"`
	Title          string   `json:"title"`
	Severity       Severity `json:"severity"`
	Pathway        string   `json:"pathway"` // "cerebellum_reflex" | "cerebrum_reflection" | "sleep_consolidation"
	Summary        string   `json:"summary"`
	ApprovalTaskID string   `json:"approval_task_id,omitempty"`
}

type NotificationSink interface {
	Notify(ctx context.Context, event NotificationEvent) error
}

// RemediationProposal describes a high-risk corrective action that requires human approval.
type RemediationProposal struct {
	IncidentID  string                 `json:"incident_id"`
	Title       string                 `json:"title"`
	Description string                 `json:"description"`
	Action      string                 `json:"action"`
	Params      map[string]interface{} `json:"params,omitempty"`
}

type ApprovalGate interface {
	RequestApproval(ctx context.Context, proposal RemediationProposal) (taskID string, err error)
}
```

### 3.2 清醒自省循环 (`ConsciousnessDaemon`: Patrol + Fast Reflex + Slow Reflection)
在 `internal/brain/` 实现（并由 `AssistantService` / `App` 生命周期启动与优雅停机）：
1. **周期自省感知（Awake Patrol）**：
   - 依据 `ConsciousnessConfig.PatrolInterval`（可配置，默认 `30s`）周期调用全部已注册 `SensorProbe`（结合已有 `Brain.InspectSelf()` 语义）。
   - 维护**边缘触发状态机**：每个 `SensoryAnomaly.ID` 独立累计连续失败次数；仅当达到 `FailureThreshold`（默认 `2`）且未处于 `Cooldown`（默认 `15m`）及单飞进行中时触发处置；当后续探针恢复正常时自动清零并重武装边缘触发。
2. **小脑快反射（Fast Reflex）**：
   - 先沿已注册 `ReflexHandler` 顺序尝试就地修复；若宿主的 `Router`（例如挂载了 `domour.rezrov`）可用，可做低延迟（<50ms）严重度预判，不可用时零污染确定性直行。
   - 快反射成功解决时：记入 `Episode`（`category = "anomaly"`）并按策略通过 `NotificationSink` 上报简报，无需唤醒大模型。
3. **大脑慢反思（Slow Reflection）**：
   - 当 `Severity == SeverityCritical` 且所有 `ReflexHandler` 均未能解决时，触发有界 `Cerebrum` 深度反思（独立隔离会话 `domour-introspect-<anomalyID>`，受 `ReflectionTimeout` 保护，禁止在自省会话内嵌套触发自省）。
   - 大脑输出的根因摘要记入 `Episode`；若建议包含高危系统操作（重启主机、删库/删目录、切换生产二进制等），严禁静默直接执行，必须通过 `ApprovalGate.RequestApproval(...)` 创建挂起审批单后，连同根因简报一并推送给 `NotificationSink`。

### 3.3 睡眠整理与深度记忆 (`SleepConsolidator` + `Recall PreTurnHook`)
充分利用已有的 `brain.ModeDeepThink`（`state.go`：“Physical stillness, full power dedicated to reasoning and knowledge reconstruction”）与 `session.Session.MemorySummary`：
1. **触发时机（Idle / Scheduled / Manual Sleep）**：
   - `SleepConsolidator` 维护最近一次前台活跃时间戳与周期调度器；当系统处于空闲窗口（距离上次前台对话超过 `IdleWindow`，如可配置默认 `10m`）或达到最大整理间隔（如 `SleepInterval`，默认 `6h`）或显式调用 `ConsolidateOnce(ctx)` 时启动，绝不抢占或阻塞正在进行的前台对话。
2. **睡眠整理流水线（Recall -> Reflect -> Consolidate）**：
   - **回想（Recall）**：从 `DeepMemoryStore.ListPendingEpisodes` 拉取尚未整理的短期经历（包括工具看门狗自纠事件 `tool_self_correction`、线上故障自愈记录 `anomaly`、高价值会话反馈 `interaction`）。
   - **深度反思（Reflect）**：调用 `Cognitor`（在可配置的睡眠反思超时内，如 `90s`）对零散事件进行归纳对比：提取“什么行为曾导致超时/错误、对应更优替代手段是什么（例如：`cosmos-star` CLI 使用 `--version` 或优先调用内置工具）”等可执行教训，或更新长期偏好/事实记忆。
   - **深度记忆巩固与修剪（Consolidate & Prune）**：通过 `DeepMemoryStore.UpsertMemory` 合并去重与提升 `Confidence`、调用 `MarkEpisodesConsolidated` 归档已处理短期事件、并通过 `Prune` 衰减长期未命中的低置信度陈旧条目。同时在存在较长未压缩会话时复用/升级 `compressSessionIfNeeded` 思路增量收敛会话长程 `MemorySummary`。
3. **前台主动回想注入 (`DeepMemoryPreTurnHook`)**：
   - 实现 `ark/spi/runtime.PreTurnHook`（`BeforeTurn`）：在每次 `chat`/`copilot`/`autopilot` 开始推理前，以极短超时（如 `150ms`、非阻塞 Fail-Safe）从 `DeepMemoryStore.Recall` 检索与当前用户问题最相关的 Top-K 深度记忆/经验教训（限定严格 Token 预算），作为轻量 `[Recalled Experience / Deep Memory]` 上下文提示注入系统消息前部，避免大脑反复踩同一类坑。

---

## 4. 可观测性与安全红线 (Observability & Safety Invariants)

1. **统一 `slog` + OpenTelemetry W3C TraceContext**：所有看门狗中断、ReAct 自纠、清醒自省与睡眠整理阶段使用 `slog.*Context` 并遵循 100% 非阻塞 Fail-Safe（存储/通知/反思任意单点异常不得崩溃或拖慢主会话流）。
2. **模式策略绝对可控**：`ToolIdleTimeout` / `ToolHardTimeout` / `WorkflowTimeout` 对 `chat`/`copilot`/`autopilot` 均由 `ModeExecutionPolicy` 驱动，允许设置为 `0` 或按单工具/单请求/配置随时调整，禁止再出现写死常量的阻塞上限。
3. **防风暴与防递归**：自省状态机强制单飞（Single-Flight）、冷却期（Cooldown）与 `domour-introspect-*` / `domour-sleep-*` 会话隔离。
4. **独立单机可用性**：`internal/brain/` 自带零依赖 `InMemoryDeepMemoryStore`（及可选本地 JSON 持久化），无任何外部 DB 时 `domour` 仍完整支持清醒自省、回想、反思与睡眠整理。

---

## 5. 验收标准 (BDD Acceptance Criteria)

#### Scenario 1: [SPEC-DOMOUR-COG-001] `chat` / `copilot` / `autopilot` 三模式执行策略解析与热覆盖
- **Given** 配置中为 `chat`、`copilot`、`autopilot` 定义不同的 `ModeExecutionPolicy`，且单次工具请求可携带 `input.timeout`
- **When** 编排器分别以 `chat`、`copilot`、`autopilot` 阶段与可选请求级覆写解析策略
- **Then** 严格按 `input.timeout > WorkflowInput.Policy > Config.ExecutionPolicies[mode] > 模式默认值` 生效，绝不跨模式套用固定写死超时
- **Mapped Test:** `internal/engine/execution_policy_test.go:TestResolveModeExecutionPolicy_Precedence`

#### Scenario 2: [SPEC-DOMOUR-COG-002] 流式进展探活重置静默超时与进程组全树回收
- **Given** `NewShellTool` / `cliToolRuntime` 启动一个会周期输出进度、随后或一开始静默挂起的含孙进程子脚本
- **When** 持续输出进度时未超 `ToolHardTimeout` 不被 `ToolIdleTimeout` 误杀；停止输出超过 `ToolIdleTimeout` 后触发中断
- **Then** 超时中断时立即清理整棵进程组树（无孤儿残留）并将已捕获部分输出与耗时返回上层
- **Mapped Test:** `internal/bionic/tool/tools_watchdog_test.go:TestCLITool_IdleProgressResetAndGroupKill`

#### Scenario 3: [SPEC-DOMOUR-COG-003] 工具看门狗反馈大脑同轮自纠与连续失败熔断/取消传播
- **Given** `LocalOrchestrator.runReActLoop` 执行中工具 A 触发看门狗超时，随后或连续两次超时达到 `SameToolTimeoutBreaker`
- **When** 首次超时发生时，以及达到熔断或外部调用 `CancelWorkflow(workflowID)` 时
- **Then** 首次超时将 `[Cerebellum Watchdog]` 结构化提示喂回模型促成同轮改用工具 B 成功完成；达到熔断时解绑工具优雅收口；`CancelWorkflow` 立即中止在途阻塞工具
- **Mapped Test:** `internal/engine/local_orchestrator_watchdog_test.go:TestLocalOrchestrator_SelfCorrectionBreakerAndCancel`

#### Scenario 4: [SPEC-DOMOUR-COG-004] 清醒自省巡检状态机：小脑快反射自愈与大脑慢诊断升级
- **Given** 向 `ConsciousnessDaemon` 注册模拟 `SensorProbe`、`ReflexHandler`、`NotificationSink` 与 `ApprovalGate`
- **When** 探针连续达到 `FailureThreshold` 触发可自愈异常（Case A）与快反射失败的严重异常（Case B），且冷却期内再次周期探测
- **Then** Case A 由小脑快反射解决并记录 `Episode`；Case B 升级至隔离会话 `domour-introspect-*` 大脑慢诊断，高危操作经 `ApprovalGate` 挂起并通过 `NotificationSink` 通知；冷却期内不重复轰炸
- **Mapped Test:** `internal/brain/consciousness_daemon_test.go:TestConsciousness_EdgeTriggerReflexAndBrainEscalation`

#### Scenario 5: [SPEC-DOMOUR-COG-005] 睡眠整理（回想 -> 反思 -> 深度记忆巩固与修剪）
- **Given** `DeepMemoryStore` 中积累了多条未整理的 `Episode`（含工具看门狗自纠教训与异常事件）及部分低置信度过期记忆
- **When** 系统进入空闲窗口或触发 `SleepConsolidator.ConsolidateOnce(ctx)`
- **Then** 睡眠整理回想待处理事件、调用反思模型提炼可复用 `DeepMemoryItem` 并写入 `DeepMemoryStore`、将原事件标记为 `Consolidated=true`、修剪过期低置信度条目，且全程不阻塞前台交互
- **Mapped Test:** `internal/brain/sleep_consolidator_test.go:TestSleepConsolidator_RecallReflectConsolidateAndPrune`

#### Scenario 6: [SPEC-DOMOUR-COG-006] 前台对话 `PreTurnHook` 深度记忆回想注入与零污染降级
- **Given** `DeepMemoryStore` 中存在关于特定命令/故障的高置信度经验教训（或存储故障/超时异常）
- **When** 前台请求触发 `DeepMemoryPreTurnHook.BeforeTurn`
- **Then** 正常时在预算内注入最相关经验教训辅助当前回合避免重蹈覆辙；存储异常或超时时静默跳过，零阻塞主流程
- **Mapped Test:** `internal/brain/memory_recall_hook_test.go:TestDeepMemoryPreTurnHook_RecallAndFailSafe`

#### Scenario 7: [SPEC-DOMOUR-COG-007] 单机零外部依赖启动兼容 (`Consciousness` + `SleepConsolidator`)
- **Given** 仅使用 `NewApp(nil)` 启动单机 `domour`（未注入外部数据库、审批网关或通知渠道）
- **When** 运行前台对话及后台自省/睡眠整理周期
- **Then** 自动使用内置零依赖 `InMemoryDeepMemoryStore` 与空安全默认实现，无任何 Panic 或外部依赖报错
- **Mapped Test:** `internal/app/assistant/cognition_wiring_test.go:TestNewApp_DefaultCognitionStandalone`

---

## 6. Phase 2 扩展：长程任务定时重置 (`fixed_interrupt`) 与轻量记忆 TTL 衰减

### 6.1 接口契约扩展
1. **`ModeExecutionPolicy` (`ark/spi/cognition/cognition.go`) 与 `ExecutionPolicyConfig` (`internal/config/config.go`)**：
   - 新增 `SessionResetDuration time.Duration`（JSON: `session_reset_duration`，`<= 0` 关闭，默认 `0`）；
   - 新增 `MaxTurnsBeforeReset int`（JSON: `max_turns_before_reset`，`<= 0` 关闭，默认 `0`）；
   - 严格沿用既有四级优先级解析（`WorkflowInput.Policy > Config.ExecutionPolicies[mode] > RuntimePolicies[mode] > 模式默认值`）。
2. **结构化 Checkpoint 落盘与无损工作区重置 (`internal/app/assistant/autopilot.go` & `checkpoint.go`)**：
   - 当 `Autopilot` 轮次耗时达到 `SessionResetDuration` 或累计对话轮次达到 `MaxTurnsBeforeReset` 时：
     - 在有效工作区 `.domour/checkpoints/<session_id>-<ts>.json`（工作区为空时回退至系统临时目录 `domour-checkpoints/`）原子落盘 JSON Checkpoint（含 `session_id`、`workspace`、`goal`、`reason`、`summary`、`turns`、`created_at`）；
     - 在 `SessionLocker` 保护下重置冗余 `Session.History`，写入精简交接摘要至 `Session.MemorySummary`，并确保 `Session.Workspace`、`Session.ActiveProvider`/`ActiveModel` 无损继承；
     - 返回 `MotorAutopilotResponse{Status: "checkpointed", Meta: {"checkpoint_path": ..., "checkpoint_reason": ..., "workspace": ...}}`，由上层调度器或宿主决定是否以干净上下文续跑。
3. **`DeepMemoryItem` 轻量状态与 TTL 衰减 (`ark/spi/cognition/cognition.go` & `internal/brain/deep_memory.go`)**：
   - 新增 `MemoryStatus` 常量：`MemoryStatusVerified ("verified")`、`MemoryStatusUnverified ("unverified")`、`MemoryStatusRejected ("rejected")`；
   - `DeepMemoryItem` 新增可选字段 `Status MemoryStatus`（空值向后兼容视为 `unverified`）与 `ExpiresAt time.Time`（零值永不过期）；
   - `InMemoryDeepMemoryStore.Recall` 必须过滤 `Status == rejected` 与已超过 `ExpiresAt` 的条目，并对 `Status == verified` 给予正向加权；
   - `InMemoryDeepMemoryStore.Prune` 除原有置信度/陈旧度条件外，直接清理所有 `rejected` 与已过 `ExpiresAt` 的条目。

### 6.2 验收标准 (Phase 2 BDD)

#### Scenario 8: [SPEC-DOMOUR-COG-008] `ModeExecutionPolicy` 支持重置阈值四级优先级解析
- **Given** 配置与请求覆写中分别指定 `session_reset_duration` 与 `max_turns_before_reset`
- **When** 调用 `ResolveModeExecutionPolicy` 解析 `autopilot` / `copilot` 策略
- **Then** 按 `WorkflowInput.Policy > Config > Runtime > 默认值(0)` 正确生效，未配置时默认 `0` 不破坏现有行为
- **Mapped Test:** `internal/engine/execution_policy_test.go:TestResolveModeExecutionPolicy_ResetThresholds`

#### Scenario 9: [SPEC-DOMOUR-COG-009] `Autopilot` 触发定时/定轮重置并落盘 Checkpoint 且无损继承工作区
- **Given** `Autopilot` 会话已绑定 `Session.Workspace` 并配置了 `MaxTurnsBeforeReset`（或 `SessionResetDuration`）
- **When** 会话达到重置阈值触发 Checkpoint & Reset
- **Then** 磁盘 `.domour/checkpoints/` 生成合法 JSON Checkpoint 文件；`Session.History` 被安全重置且 `Session.MemorySummary` 保留交接摘要；`Session.Workspace` 无损保留；返回结构化 `Status == "checkpointed"` 与 `Meta["checkpoint_path"]`
- **Mapped Test:** `internal/app/assistant/checkpoint_test.go:TestAutopilotCheckpointReset_PreservesWorkspaceAndWritesArtifact`

#### Scenario 10: [SPEC-DOMOUR-COG-010] `DeepMemoryStore` 过滤 `rejected`/过期记忆并优先召回 `verified`
- **Given** `InMemoryDeepMemoryStore` 中同时存在 `verified`、普通 `unverified`、`rejected` 与已过 `ExpiresAt` 的记忆条目
- **When** 依次调用 `Recall` 与 `Prune`
- **Then** `Recall` 排除 `rejected` 与过期条目且 `verified` 条目排名高于同分 `unverified`；`Prune` 主动清理 `rejected` 与过期条目
- **Mapped Test:** `internal/brain/deep_memory_ttl_test.go:TestDeepMemoryStore_StatusFilterAndTTLPrune`
