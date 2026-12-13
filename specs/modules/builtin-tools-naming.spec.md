# Module Spec: 内置工具统一命名规范 (Built-in Tools Naming Convention)

> **Module ID:** `domour.bionic.tool.naming`  
> **Status:** Approved  
> **Target Modules:** `internal/bionic/tool`, `internal/bionic/skillmgr`, `internal/brain`, `specs/modules/session-workspace.spec.md`

---

## 1. Overview

统一 `domour` 内置工具的命名风格，告别 `domain.action` 点分命名（如 `shell.exec`、`file.edit_lines`）与 `snake_case`（如 `agentic_cli`、`activate_skill`）混用的现状，全面采用与 AGY 对齐的 **`verb_noun`（动宾 `snake_case`）** 规范：

1. **原生兼容 LLM Function Calling 规范**：所有内置工具名严格满足 `^[a-z][a-z0-9_]*$`，不再包含 `.`，消除内部注册名与 `SanitizeToolName` 下发给 LLM 名称不一致的割裂。
2. **直接切换、不留旧名别名**：同步更新所有内部注册点、Schema 定义、Brain/SkillMgr 提示词引用、Spec 文档与测试套件。
3. **预留后续补齐工具命名空间**：为后续 `read_file`、`write_file`、`list_dir`、`manage_task` 等工具确立统一命名范式。

---

## 2. Canonical Naming Mapping & Contracts

### `SPEC-TOOL-NAME-001` — 命名格式约束
- 所有内置工具名称必须为全小写 `snake_case` 动宾短语（`verb_noun`），且满足正则 `^[a-z][a-z0-9_]*$`。
- 外部 MCP 工具（`<server>.<tool>`）与宿主通过 `ark/tool` 注册的自定义工具仍可通过 `SanitizeToolName` 兼容转换；所有内置工具必须做到 `SanitizeToolName(name) == name`。

### `SPEC-TOOL-NAME-002` — 现有 8 个内置工具映射表

| 旧工具名 | 新规范名 | 注册函数 / 文件 | 说明 |
| :--- | :--- | :--- | :--- |
| `shell.exec` | `run_command` | `NewShellTool("run_command", ...)` (`tools.go`) | 本地 Shell 命令执行 |
| `search.grep` | `grep_search` | `NewSearchGrepTool()` (`tool_search.go`) | 基于 `sniphunt` 的正则内容搜索 |
| `file.edit_lines` | `edit_file_lines` | `NewFileEditLinesTool()` (`tool_file.go`) | 按 1-based 行号范围替换文件内容 |
| `file.replace` | `edit_file` | `NewEditFileTool()` (`tool_file.go`) | 单处/批量原子替换（已升级为 `edit_file`） |
| `runtime.info` | `get_runtime_info` | `NewRuntimeInfoTool()` (`tool_runtime.go`) | 获取 OS/Arch/CPU/Go/Workspace 等运行时信息 |
| `delegate.copilot` | `delegate_copilot` | `NewCopilotDelegateTool()` (`delegate_copilot.go`) | 委派任务给 GitHub Copilot CLI（带 Veto Hook） |
| `agentic_cli` | `run_agentic_cli` | `NewAgenticCLITool()` (`agentic_cli.go`) | 调用外部 Agentic CLI (`gemini`/`copilot`/`claude`/`agy`/`qoder`) |
| `activate_skill` | `activate_skill` | `NewActivateSkillTool()` (`activate_skill.go`) | 激活已注册 Skill（保持不变） |

### `SPEC-TOOL-NAME-003` — 无别名直接切换与全量引用同步
- 不在 `Manager` 中维护旧名到新名的别名映射。
- 以下引用点必须同步更新至新规范名：
  1. `internal/bionic/tool/tools.go` (`NewDefaultManager`)
  2. `internal/bionic/tool/eino.go` (`GetEinoToolSchema` 各 `case` 分支与 `Name` 字段)
  3. `internal/bionic/tool/tool_search.go`、`tool_file.go`、`tool_runtime.go`、`delegate_copilot.go`、`agentic_cli.go` 中的工具名与报错信息
  4. `internal/brain/cerebrum.go`、`internal/brain/cerebellum.go` 中的 `delegate_copilot` / `run_agentic_cli` 引用
  5. `specs/modules/session-workspace.spec.md` 与 `internal/bionic/tool/*_test.go`、`tests/*_test.go`

### `SPEC-TOOL-NAME-004` — 后续扩展工具预留命名规范
后续新增内置工具遵循同一 `verb_noun` 规范，预留命名如下（具体行为另行立 Spec）：
- 文件操作：`read_file`、`write_file`、`edit_file`、`list_dir` / `find_files`
- 进程管理：`manage_task`
- 交互与规划：`ask_question`、`update_steps`

---

## 3. Acceptance Criteria (BDD)

### Scenario 1: `SPEC-TOOL-NAME-001` & `002` — 默认管理器注册全量规范工具名
- **Given** 调用 `NewDefaultManager()` 初始化工具管理器
- **When** 获取已注册的内置工具列表及其 Eino Schema (`GetEinoToolSchemas`)
- **Then** 8 个内置工具名称严格为 `run_command`、`grep_search`、`edit_file_lines`、`edit_file`、`get_runtime_info`、`delegate_copilot`、`run_agentic_cli`、`activate_skill`，均匹配 `^[a-z][a-z0-9_]*$`，且 `SanitizeToolName(t.Name) == t.Name`
- **Mapped Test:** `internal/bionic/tool/tools_test.go:TestNewDefaultManager_CanonicalToolNames`

### Scenario 2: `SPEC-TOOL-NAME-003` — 无旧名残留与全链路执行通过
- **Given** 使用新规范名构造 `tool.Command`（如 `run_command`、`grep_search`、`edit_file_lines`、`edit_file`、`get_runtime_info`）
- **When** 通过 `Manager.Execute` 执行各内置工具并运行全量测试 `./scripts/check.sh`
- **Then** 所有新规范名工具正常执行，且使用旧名（如 `shell.exec`）时返回未注册错误
- **Mapped Test:** `internal/bionic/tool/tool_file_test.go`, `internal/bionic/tool/tool_search_test.go`, `internal/bionic/tool/tools_test.go`
