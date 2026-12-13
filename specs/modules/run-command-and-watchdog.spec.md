# Module Spec: `run_command` Schema 补全与 `run_agentic_cli` 看门狗复用

> **Module ID:** `domour.bionic.tool.command`  
> **Status:** Approved  
> **Target Modules:** `internal/bionic/tool`

---

## 1. Overview

完善 `run_command` 对 LLM 暴露的参数契约（`timeout`、`stdin`），并让 `run_agentic_cli` 复用 `cliToolRuntime` 的进程组回收、有界输出缓冲与 Idle/Hard Watchdog 超时保护，消除外部 AI CLI 子进程挂死或产生孤儿进程的风险。

---

## 2. Interface / API Contract

### `SPEC-TOOL-CMD-001` — `run_command` Schema 与 `stdin` 支持
- `internal/bionic/tool/tools.go:NewShellTool`:
  - 若 `command.Input["stdin"]` 为非空字符串，将其写入 `CLIInvocation.Stdin`。
- `internal/bionic/tool/eino.go:GetEinoToolSchema("run_command")`:
  - 在原有 `command`、`dir` 基础上新增暴露：
    - `timeout` (`schema.Number`, 可选)：命令执行超时秒数（对应 `parseCommandTimeoutSeconds`）。
    - `stdin` (`schema.String`, 可选)：传递给命令标准输入的文本内容。

### `SPEC-TOOL-CMD-002` — `run_agentic_cli` 复用 `cliToolRuntime` 看门狗与进程组回收
- `internal/bionic/tool/agentic_cli.go`:
  - `agenticCLIRuntime.Invoke` 不再直接调用 `exec.CommandContext(...).CombinedOutput()`，改为通过 `cliToolRuntime` 执行解析后的 `binary` 与 `args`。
  - 工作目录：若 `command.Input["workspace"]` 非空则作为 `Dir`，否则回退至 `command.Meta["workspace"]`。
  - 超时与进程组：自动继承 `CLIWatchdogTimeouts`、支持 `input["timeout"]`、触发超时或取消时通过 `killCommandProcessGroup` 清理子进程组，并返回 `WatchdogTimeoutError`。
  - 返回 `Result.Meta` 保留 `agent`、`agentic_cli`、`agentic_binary` 字段。

### `SPEC-TOOL-CMD-003` — Windows 无弹窗执行与进程树回收 (`tools_watchdog_windows.go`)
- `configureCommandProcessGroup(cmd *exec.Cmd)` 在 Windows 下必须设置：
  - `cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}`（`CREATE_NO_WINDOW`），防止桌面宿主（如 Wails3）调用 `run_command` / `run_agentic_cli` 时弹出黑色控制台窗口。
- `killCommandProcessGroup(cmd *exec.Cmd)` 在 Windows 下优先通过无弹窗的 `taskkill /T /F /PID <pid>` 清理整棵子进程树，失败时回退至 `cmd.Process.Kill()`。

---

## 3. Acceptance Criteria (BDD)

### Scenario 1: `SPEC-TOOL-CMD-001` — `run_command` Schema 暴露 `timeout` 与 `stdin` 并可正常执行
- **Given** 调用 `GetEinoToolSchema("run_command")` 获取工具 Schema
- **When** 检查参数列表，并通过 `run_command` 传入 `stdin` 与 `timeout` 执行命令
- **Then** Schema 包含 `command`、`dir`、`timeout`、`stdin`；命令能读取 `stdin` 内容，且超时时触发 `WatchdogTimeoutError`
- **Mapped Test:** `internal/bionic/tool/tools_test.go:TestRunCommand_SchemaAndStdin`

### Scenario 2: `SPEC-TOOL-CMD-002` — `run_agentic_cli` 触发 Watchdog 与进程组清理
- **Given** 使用自定义 `cliToolRuntime` 执行模拟的外部 CLI 命令（会静默阻塞并派生子进程）
- **When** 在带有 `CLIWatchdogTimeouts` 的上下文中调用 `agenticCLIRuntime`
- **Then** 静默挂起时触发 `WatchdogTimeoutError` 并清理子进程组，正常输出时保留 `agent`、`agentic_cli`、`agentic_binary` 元数据
- **Mapped Test:** `internal/bionic/tool/tools_watchdog_test.go:TestAgenticCLI_ReusesWatchdog`
