package tool

import (
	"strings"

	"github.com/qtopie/domour/ark/schema"
)

// SanitizeToolName maps any tool name to comply with ^[a-zA-Z0-9_-]+$ by replacing invalid characters with underscores.
func SanitizeToolName(name string) string {
	var sb strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			sb.WriteRune(r)
		} else {
			sb.WriteRune('_')
		}
	}
	return sb.String()
}

// GetToolSchemas returns native schema definitions for all registered tools.
func GetToolSchemas(tools []ToolInfo) []*schema.ToolInfo {
	var schemas []*schema.ToolInfo
	for _, t := range tools {
		var s *schema.ToolInfo
		if staticSchema := GetToolSchema(t.Name); staticSchema != nil {
			// Create a copy or rebuild to avoid mutating static schema definition structures
			s = &schema.ToolInfo{
				Name:        staticSchema.Name,
				Desc:        staticSchema.Desc,
				ParamsOneOf: staticSchema.ParamsOneOf,
			}
		} else if t.Params != nil {
			s = &schema.ToolInfo{
				Name:        t.Name,
				Desc:        t.Description,
				ParamsOneOf: t.Params,
			}
		} else {
			// Fallback schema for custom/unknown tools
			s = &schema.ToolInfo{
				Name: t.Name,
				Desc: t.Description,
			}
		}
		s.Name = SanitizeToolName(s.Name)
		schemas = append(schemas, s)
	}
	return schemas
}

// GetToolSchema returns a specific tool's native schema with detailed parameter info.
func GetToolSchema(name string) *schema.ToolInfo {
	switch name {
	case "run_command":
		return &schema.ToolInfo{
			Name: "run_command",
			Desc: "Execute a local shell command through the motor-managed CLI runtime",
			ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
				"command": {
					Type:     schema.String,
					Desc:     "The local shell command line to execute",
					Required: true,
				},
				"dir": {
					Type:     schema.String,
					Desc:     "Optional directory to run the command in",
					Required: false,
				},
				"timeout": {
					Type:     schema.Number,
					Desc:     "Optional execution timeout in seconds",
					Required: false,
				},
				"stdin": {
					Type:     schema.String,
					Desc:     "Optional standard input text passed to the command",
					Required: false,
				},
				"background": {
					Type:     schema.Boolean,
					Desc:     "Run the command in the background and return a task_id for manage_task (default false)",
					Required: false,
				},
			}),
		}

	case "grep_search":
		return &schema.ToolInfo{
			Name: "grep_search",
			Desc: "Search file contents using sniphunt (regex, fixed-string, case-insensitive, context lines, .gitignore, and files-only supported)",
			ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
				"pattern": {
					Type:     schema.String,
					Desc:     "Regex/substring pattern to search for",
					Required: true,
				},
				"dir": {
					Type:     schema.String,
					Desc:     "Search root directory (defaults to workspace)",
					Required: false,
				},
				"extensions": {
					Type:     schema.String,
					Desc:     "Optional comma-separated extensions (e.g. 'go,md')",
					Required: false,
				},
				"case_insensitive": {
					Type:     schema.Boolean,
					Desc:     "Whether to perform case-insensitive matching (default false)",
					Required: false,
				},
				"fixed_strings": {
					Type:     schema.Boolean,
					Desc:     "Treat pattern as a fixed literal string rather than a regex (default false)",
					Required: false,
				},
				"files_only": {
					Type:     schema.Boolean,
					Desc:     "Return only matching file paths without matched lines (default false)",
					Required: false,
				},
				"context_lines": {
					Type:     schema.Integer,
					Desc:     "Number of context lines before and after each match (0-5, default 0)",
					Required: false,
				},
				"max_results": {
					Type:     schema.Integer,
					Desc:     "Maximum number of results to return (default 100, max 500)",
					Required: false,
				},
			}),
		}

	case "edit_file_lines":
		return &schema.ToolInfo{
			Name: "edit_file_lines",
			Desc: "Surgically replace a range of lines in a file (1-based index)",
			ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
				"path": {
					Type:     schema.String,
					Desc:     "Path to the target file",
					Required: true,
				},
				"start_line": {
					Type:     schema.Integer,
					Desc:     "Starting line number (1-based, inclusive)",
					Required: true,
				},
				"end_line": {
					Type:     schema.Integer,
					Desc:     "Ending line number (1-based, inclusive)",
					Required: true,
				},
				"content": {
					Type:     schema.String,
					Desc:     "The new replacement content",
					Required: true,
				},
			}),
		}

	case "edit_file":
		return &schema.ToolInfo{
			Name: "edit_file",
			Desc: "Replace one or more exact string blocks in an existing file atomically (supports single old/new or batch edits[])",
			ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
				"path": {
					Type:     schema.String,
					Desc:     "Path to the target file",
					Required: true,
				},
				"old": {
					Type:     schema.String,
					Desc:     "Exact string block to replace (for single edit; omit if using edits)",
					Required: false,
				},
				"new": {
					Type:     schema.String,
					Desc:     "Replacement string (for single edit; omit if using edits)",
					Required: false,
				},
				"edits": {
					Type:     schema.Array,
					Desc:     "Batch list of {old, new} replacements to apply atomically to the file",
					Required: false,
					ElemInfo: &schema.ParameterInfo{
						Type: schema.Object,
						SubParams: map[string]*schema.ParameterInfo{
							"old": {
								Type:     schema.String,
								Desc:     "Exact string block to replace",
								Required: true,
							},
							"new": {
								Type:     schema.String,
								Desc:     "Replacement string",
								Required: true,
							},
						},
					},
				},
			}),
		}

	case "get_runtime_info":
		return &schema.ToolInfo{
			Name: "get_runtime_info",
			Desc: "Retrieve system runtime details (OS type, Architecture, CPU count, Go version, Hostname, Working directory)",
		}

	case "read_file":
		return &schema.ToolInfo{
			Name: "read_file",
			Desc: "Read a file's contents with optional 1-based line range and automatic truncation protection",
			ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
				"path": {
					Type:     schema.String,
					Desc:     "Path to the target file (relative to workspace or absolute)",
					Required: true,
				},
				"start_line": {
					Type:     schema.Integer,
					Desc:     "Optional 1-based starting line number (inclusive)",
					Required: false,
				},
				"end_line": {
					Type:     schema.Integer,
					Desc:     "Optional 1-based ending line number (inclusive)",
					Required: false,
				},
			}),
		}

	case "write_file":
		return &schema.ToolInfo{
			Name: "write_file",
			Desc: "Create a new file, overwrite an existing file (overwrite=true), or append to a file (append=true)",
			ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
				"path": {
					Type:     schema.String,
					Desc:     "Path to the target file (relative to workspace or absolute)",
					Required: true,
				},
				"content": {
					Type:     schema.String,
					Desc:     "Full content to write or append",
					Required: true,
				},
				"overwrite": {
					Type:     schema.Boolean,
					Desc:     "Whether to overwrite an existing file (default false)",
					Required: false,
				},
				"append": {
					Type:     schema.Boolean,
					Desc:     "Whether to append content to the end of the file (cannot be combined with overwrite=true)",
					Required: false,
				},
			}),
		}

	case "list_dir":
		return &schema.ToolInfo{
			Name: "list_dir",
			Desc: "List files and subdirectories in a directory with depth control and noisy-directory filtering",
			ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
				"path": {
					Type:     schema.String,
					Desc:     "Directory path (defaults to workspace root)",
					Required: false,
				},
				"max_depth": {
					Type:     schema.Integer,
					Desc:     "Maximum directory traversal depth (default 2, max 5)",
					Required: false,
				},
			}),
		}

	case "find_files":
		return &schema.ToolInfo{
			Name: "find_files",
			Desc: "Find files by name or glob pattern (e.g. '*.go', '*_test.go', 'cmd/**/*.go') in the workspace",
			ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
				"pattern": {
					Type:     schema.String,
					Desc:     "Filename or glob pattern to match (e.g. '*.go', '*config*')",
					Required: true,
				},
				"dir": {
					Type:     schema.String,
					Desc:     "Search root directory (defaults to workspace root)",
					Required: false,
				},
				"max_depth": {
					Type:     schema.Integer,
					Desc:     "Optional maximum directory depth (default 20)",
					Required: false,
				},
				"include_hidden": {
					Type:     schema.Boolean,
					Desc:     "Whether to include hidden files and directories (default false)",
					Required: false,
				},
			}),
		}

	default:
		return nil
	}
}
