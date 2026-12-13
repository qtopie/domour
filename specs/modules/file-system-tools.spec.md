# Module Spec: 基础文件系统工具 (`read_file` / `write_file` / `list_dir`)

> **Module ID:** `domour.bionic.tool.filesystem`  
> **Status:** Approved  
> **Target Modules:** `internal/bionic/tool`

---

## 1. Overview

为 `domour` 补齐原生文件系统基础工具：`read_file`、`write_file` 与 `list_dir`，与现有的 `edit_file`、`edit_file_lines`、`grep_search` 组成完整的本地代码/文件操作闭环，消除模型读文件、建文件、列目录时对 `run_command` 拼接 Shell 命令的依赖，并统一继承工作区相对路径解析与上下文长度保护。

---

## 2. Interface / API Contract

### `SPEC-TOOL-FS-001` — 工作区路径解析与基础校验
- 所有文件/目录工具的 `path` 参数（`list_dir` 可为空，默认 `"."`）必须通过 `resolveToolPath(rawPath, command.Meta)` 解析：
  - 相对路径且 `command.Meta["workspace"]` 非空时，解析为 `filepath.Join(workspace, path)`。
  - 绝对路径保持不变。

### `SPEC-TOOL-FS-002` — `read_file` 契约
- **工具名**：`read_file`
- **输入参数**：
  - `path` (`string`, 必填)：目标文件路径。
  - `start_line` (`integer`, 可选)：起始行号（1-based，默认 `1`）。
  - `end_line` (`integer`, 可选)：结束行号（1-based，包含；未传或过大时受单次上限保护）。
- **行为与保护**：
  1. 若目标不存在或为目录，返回明确错误（目录时提示使用 `list_dir`）。
  2. 检测二进制内容（前 512 字节含 `\x00`）时，不输出乱码，返回明确二进制文件提示与字节大小。
  3. 参数合法性：`start_line < 1`（当显式传入）或 `end_line < start_line`（当同时传入）时返回错误；`start_line` 超过文件总行数（非空文件）时返回明确错误。
  4. 单次输出受双上限保护：**最多 800 行** 且 **最多 48KB（49152 字节）**；触发截断时在结果末尾附加明确提示（包含总行数及下一页建议 `start_line`）。
  5. 输出文本带 1-based 行号前缀（如 `1: <line>`），方便与 `edit_file_lines` 联动；`Meta` 返回 `path`、`total_lines`、`start_line`、`end_line`、`truncated`。

### `SPEC-TOOL-FS-003` — `write_file` 契约
- **工具名**：`write_file`
- **输入参数**：
  - `path` (`string`, 必填)：目标文件路径。
  - `content` (`string`, 必填)：写入的文本内容（允许为空字符串以创建空文件）。
  - `overwrite` (`boolean`, 可选，默认 `false`)：是否允许覆盖已存在文件。
  - `append` (`boolean`, 可选，默认 `false`)：是否追加到文件末尾（文件不存在时创建）。
- **行为与保护**：
  1. `overwrite=true` 与 `append=true` 互斥，同时为 `true` 时返回参数错误。
  2. 目标路径已存在且为目录时返回错误。
  3. 当文件已存在且 `overwrite=false` 且 `append=false` 时，拒绝覆盖并返回错误（提示传 `overwrite=true` 或改用 `edit_file` / `edit_file_lines`）。
  4. 自动创建缺失的父目录（`os.MkdirAll(filepath.Dir(path), 0755)`）。
  5. `Meta` 返回 `path` 与 `bytes_written`。

### `SPEC-TOOL-FS-004` — `list_dir` 契约
- **工具名**：`list_dir`
- **输入参数**：
  - `path` (`string`, 可选，默认工作区根目录 `"."`)：目标目录路径。
  - `max_depth` (`integer`, 可选，默认 `2`，上限 `5`)：最大遍历深度（`1` 表示仅当前目录直接子项）。
- **行为与保护**：
  1. 目标不存在或非目录时返回明确错误。
  2. 默认跳过常见高噪音目录（`.git`、`node_modules`、`vendor`、`.venv`、`__pycache__`），避免结果爆炸。
  3. 最多返回 **200** 条记录；超出时截断并给出明确提示。
  4. 每条记录标注类型（`[dir]` / `[file]`）、相对路径与文件大小（文件）。

### `SPEC-TOOL-FS-005` — Schema 绑定与默认注册
- 在 `internal/bionic/tool/eino.go:GetEinoToolSchema` 中为 `read_file`、`write_file`、`list_dir` 注册完整参数 Schema。
- 在 `internal/bionic/tool/tools.go:NewDefaultManager` 中默认注册上述 3 个工具，并在 `TestNewDefaultManager_CanonicalToolNames` 中纳入校验。

---

## 3. Acceptance Criteria (BDD)

### Scenario 1: `SPEC-TOOL-FS-002` — `read_file` 分页读取、截断保护与二进制检测
- **Given** 工作区中存在多行文本文件与包含 `\x00` 的二进制文件
- **When** 调用 `read_file` 指定 `start_line`/`end_line` 读取子范围、读取超大文件、或读取二进制文件
- **Then** 子范围返回带行号的精确内容；超大文件在 800 行/48KB 处安全截断并提示后续范围；二进制文件返回明确提示而非乱码
- **Mapped Test:** `internal/bionic/tool/tool_file_test.go:TestReadFileTool`

### Scenario 2: `SPEC-TOOL-FS-003` — `write_file` 新建、防覆盖、覆写与追加
- **Given** 工作区目录（含未创建的嵌套子目录）
- **When** 依次调用 `write_file` 新建嵌套文件、不带 `overwrite` 再次写入同一文件、带 `overwrite=true` 写入、带 `append=true` 追加，以及同时传 `overwrite=true` 与 `append=true`
- **Then** 新建自动创建父目录；未授权覆盖被拒绝；`overwrite` 全量替换；`append` 末尾追加；互斥参数返回错误
- **Mapped Test:** `internal/bionic/tool/tool_file_test.go:TestWriteFileTool`

### Scenario 3: `SPEC-TOOL-FS-004` — `list_dir` 深度控制与噪音目录过滤
- **Given** 工作区目录包含多级子目录及 `.git`、`node_modules` 等目录
- **When** 调用 `list_dir` 并指定 `max_depth`
- **Then** 正确列出深度范围内的文件与目录，并自动跳过 `.git`、`node_modules` 等噪音目录
- **Mapped Test:** `internal/bionic/tool/tool_file_test.go:TestListDirTool`
