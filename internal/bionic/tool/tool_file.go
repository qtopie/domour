package tool

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func resolveToolPath(rawPath string, meta map[string]string) string {
	cleaned := strings.TrimSpace(rawPath)
	if cleaned == "" || filepath.IsAbs(cleaned) {
		return cleaned
	}
	if ws := strings.TrimSpace(meta["workspace"]); ws != "" {
		return filepath.Join(ws, cleaned)
	}
	return cleaned
}

// NewFileEditLinesTool returns a ToolSpec for the 'edit_file_lines' internal tool.
func NewFileEditLinesTool() ToolSpec {
	spec := NewInternalTool("edit_file_lines", "Surgically replace a range of lines in a file (1-based index)", func(ctx context.Context, command Command) (Result, error) {
		rawPath, ok := command.Input["path"].(string)
		if !ok || strings.TrimSpace(rawPath) == "" {
			return Result{}, fmt.Errorf("path is required for edit_file_lines")
		}
		path := resolveToolPath(rawPath, command.Meta)

		startLineRaw, _ := command.Input["start_line"]
		endLineRaw, _ := command.Input["end_line"]
		newContent, ok := command.Input["content"].(string)
		if !ok {
			return Result{}, fmt.Errorf("content is required for edit_file_lines")
		}

		startLine := toInt(startLineRaw)
		endLine := toInt(endLineRaw)

		if startLine < 1 || endLine < 1 || startLine > endLine {
			return Result{}, fmt.Errorf("invalid line range: %v-%v", startLineRaw, endLineRaw)
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return Result{}, fmt.Errorf("failed to read file: %w", err)
		}

		hasCRLF := strings.Contains(string(data), "\r\n")
		lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
		if startLine > len(lines) {
			return Result{}, fmt.Errorf("start_line %d is beyond file length %d", startLine, len(lines))
		}
		if endLine > len(lines) {
			endLine = len(lines)
		}

		newLines := strings.Split(strings.ReplaceAll(newContent, "\r\n", "\n"), "\n")

		// splice: lines[:start-1] + newLines + lines[end:]
		finalLines := make([]string, 0, len(lines)-(endLine-startLine+1)+len(newLines))
		finalLines = append(finalLines, lines[:startLine-1]...)
		finalLines = append(finalLines, newLines...)
		finalLines = append(finalLines, lines[endLine:]...)

		joined := strings.Join(finalLines, "\n")
		if hasCRLF {
			joined = strings.ReplaceAll(joined, "\n", "\r\n")
		}
		err = os.WriteFile(path, []byte(joined), 0644)
		if err != nil {
			return Result{}, fmt.Errorf("failed to write file: %w", err)
		}

		return Result{
			Observation: fmt.Sprintf("Successfully replaced lines %d to %d in %s.", startLine, endLine, path),
			Done:        true,
			Meta: map[string]string{
				"path":       path,
				"start_line": fmt.Sprintf("%d", startLine),
				"end_line":   fmt.Sprintf("%d", endLine),
			},
		}, nil
	})
	spec.Capabilities = []ToolCapability{ToolCapWrite}
	return spec
}

type fileEditOp struct {
	Old string
	New string
}

type fileEditSpan struct {
	start int
	end   int
	text  string
}

func parseFileEdits(input map[string]interface{}) ([]fileEditOp, error) {
	rawEdits, hasEdits := input["edits"]
	oldStr, hasOld := input["old"].(string)

	if hasEdits && rawEdits != nil {
		if hasOld && oldStr != "" {
			return nil, fmt.Errorf("cannot specify both 'old' and 'edits' for edit_file")
		}
		var ops []fileEditOp
		switch list := rawEdits.(type) {
		case []interface{}:
			for i, item := range list {
				m, ok := item.(map[string]interface{})
				if !ok {
					return nil, fmt.Errorf("edits[%d] must be an object with 'old' and 'new'", i)
				}
				o, ok := m["old"].(string)
				if !ok || o == "" {
					return nil, fmt.Errorf("edits[%d].old is required and must be non-empty", i)
				}
				n, ok := m["new"].(string)
				if !ok {
					return nil, fmt.Errorf("edits[%d].new is required", i)
				}
				ops = append(ops, fileEditOp{Old: o, New: n})
			}
		case []map[string]interface{}:
			for i, m := range list {
				o, ok := m["old"].(string)
				if !ok || o == "" {
					return nil, fmt.Errorf("edits[%d].old is required and must be non-empty", i)
				}
				n, ok := m["new"].(string)
				if !ok {
					return nil, fmt.Errorf("edits[%d].new is required", i)
				}
				ops = append(ops, fileEditOp{Old: o, New: n})
			}
		default:
			return nil, fmt.Errorf("edits must be an array of {old, new} objects")
		}
		if len(ops) == 0 {
			return nil, fmt.Errorf("edits array cannot be empty")
		}
		return ops, nil
	}

	if !hasOld || oldStr == "" {
		return nil, fmt.Errorf("old string (or edits array) is required for edit_file")
	}
	newStr, ok := input["new"].(string)
	if !ok {
		return nil, fmt.Errorf("new string is required for edit_file")
	}
	return []fileEditOp{{Old: oldStr, New: newStr}}, nil
}

func applyEditsAtomically(content string, ops []fileEditOp) (string, error) {
	spans := make([]fileEditSpan, 0, len(ops))
	for i, op := range ops {
		oldNorm := strings.ReplaceAll(op.Old, "\r\n", "\n")
		newNorm := strings.ReplaceAll(op.New, "\r\n", "\n")
		count := strings.Count(content, oldNorm)
		if count == 0 {
			return "", fmt.Errorf("edit[%d]: string to replace not found in file", i)
		}
		if count > 1 {
			return "", fmt.Errorf("edit[%d]: string to replace found %d times; please provide more context to be unique", i, count)
		}
		idx := strings.Index(content, oldNorm)
		spans = append(spans, fileEditSpan{
			start: idx,
			end:   idx + len(oldNorm),
			text:  newNorm,
		})
	}

	sort.Slice(spans, func(i, j int) bool {
		return spans[i].start < spans[j].start
	})
	for i := 1; i < len(spans); i++ {
		if spans[i-1].end > spans[i].start {
			return "", fmt.Errorf("edits overlap in file; combine overlapping changes into one edit")
		}
	}

	var sb strings.Builder
	cursor := 0
	for _, sp := range spans {
		sb.WriteString(content[cursor:sp.start])
		sb.WriteString(sp.text)
		cursor = sp.end
	}
	sb.WriteString(content[cursor:])
	return sb.String(), nil
}

// NewEditFileTool returns a ToolSpec for the 'edit_file' internal tool.
func NewEditFileTool() ToolSpec {
	spec := NewInternalTool("edit_file", "Replace one or more exact string blocks in an existing file atomically (supports single old/new or batch edits[])", func(ctx context.Context, command Command) (Result, error) {
		rawPath, ok := command.Input["path"].(string)
		if !ok || strings.TrimSpace(rawPath) == "" {
			return Result{}, fmt.Errorf("path is required for edit_file")
		}
		path := resolveToolPath(rawPath, command.Meta)

		ops, err := parseFileEdits(command.Input)
		if err != nil {
			return Result{}, err
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return Result{}, fmt.Errorf("failed to read file: %w", err)
		}

		rawContent := string(data)
		hasCRLF := strings.Contains(rawContent, "\r\n")
		normalized := strings.ReplaceAll(rawContent, "\r\n", "\n")

		updated, err := applyEditsAtomically(normalized, ops)
		if err != nil {
			return Result{}, err
		}
		if hasCRLF {
			updated = strings.ReplaceAll(updated, "\n", "\r\n")
		}

		if err := os.WriteFile(path, []byte(updated), 0644); err != nil {
			return Result{}, fmt.Errorf("failed to write file: %w", err)
		}

		return Result{
			Observation: fmt.Sprintf("Successfully applied %d edit(s) to %s.", len(ops), path),
			Done:        true,
			Meta: map[string]string{
				"path":  path,
				"edits": fmt.Sprintf("%d", len(ops)),
			},
		}, nil
	})
	spec.Capabilities = []ToolCapability{ToolCapWrite}
	return spec
}

func toInt(v interface{}) int {
	switch val := v.(type) {
	case int:
		return val
	case int32:
		return int(val)
	case int64:
		return int(val)
	case float32:
		return int(val)
	case float64:
		return int(val)
	default:
		return 0
	}
}

const (
	readFileMaxLines    = 800
	readFileMaxBytes    = 48 * 1024
	listDirMaxItems     = 200
	listDirMaxDepth     = 5
	findFilesMaxResults = 200
	findFilesMaxDepth   = 20
)

var noisyDirNames = map[string]bool{
	".git":         true,
	"node_modules": true,
	"vendor":       true,
	".venv":        true,
	"__pycache__":  true,
}

// NewReadFileTool returns a ToolSpec for the 'read_file' internal tool.
func NewReadFileTool() ToolSpec {
	spec := NewInternalTool("read_file", "Read a file's contents with optional 1-based line range and automatic truncation protection", func(ctx context.Context, command Command) (Result, error) {
		rawPath, ok := command.Input["path"].(string)
		if !ok || strings.TrimSpace(rawPath) == "" {
			return Result{}, fmt.Errorf("path is required for read_file")
		}
		path := resolveToolPath(rawPath, command.Meta)

		info, err := os.Stat(path)
		if err != nil {
			return Result{}, fmt.Errorf("failed to stat file: %w", err)
		}
		if info.IsDir() {
			return Result{}, fmt.Errorf("%s is a directory; use list_dir instead", path)
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return Result{}, fmt.Errorf("failed to read file: %w", err)
		}

		sample := data
		if len(sample) > 512 {
			sample = sample[:512]
		}
		if bytes.IndexByte(sample, 0) >= 0 {
			return Result{
				Observation: fmt.Sprintf("Binary file detected (%s, %d bytes); content omitted.", path, len(data)),
				Done:        true,
				Meta: map[string]string{
					"path":        path,
					"total_lines": "0",
					"start_line":  "0",
					"end_line":    "0",
					"truncated":   "false",
				},
			}, nil
		}

		text := strings.ReplaceAll(string(data), "\r\n", "\n")
		var lines []string
		if text != "" {
			lines = strings.Split(text, "\n")
			if strings.HasSuffix(text, "\n") && len(lines) > 0 && lines[len(lines)-1] == "" {
				lines = lines[:len(lines)-1]
			}
		}
		totalLines := len(lines)
		if totalLines == 0 {
			return Result{
				Observation: fmt.Sprintf("(empty file: %s)", path),
				Done:        true,
				Meta: map[string]string{
					"path":        path,
					"total_lines": "0",
					"start_line":  "0",
					"end_line":    "0",
					"truncated":   "false",
				},
			}, nil
		}

		startLine := 1
		if rawStart, exists := command.Input["start_line"]; exists && rawStart != nil {
			startLine = toInt(rawStart)
			if startLine < 1 {
				return Result{}, fmt.Errorf("invalid start_line %v: must be >= 1", rawStart)
			}
		}
		if startLine > totalLines {
			return Result{}, fmt.Errorf("start_line %d is beyond file length %d", startLine, totalLines)
		}

		endLine := totalLines
		if rawEnd, exists := command.Input["end_line"]; exists && rawEnd != nil {
			endLine = toInt(rawEnd)
			if endLine < startLine {
				return Result{}, fmt.Errorf("invalid line range: start_line=%d > end_line=%d", startLine, endLine)
			}
			if endLine > totalLines {
				endLine = totalLines
			}
		}

		var sb strings.Builder
		actualEnd := startLine - 1
		truncated := false
		for i := startLine; i <= endLine; i++ {
			if i-startLine >= readFileMaxLines {
				truncated = true
				break
			}
			entry := fmt.Sprintf("%d: %s\n", i, lines[i-1])
			if sb.Len() > 0 && sb.Len()+len(entry) > readFileMaxBytes {
				truncated = true
				break
			}
			if len(entry) > readFileMaxBytes {
				entry = entry[:readFileMaxBytes] + "...(line truncated)\n"
				sb.WriteString(entry)
				actualEnd = i
				truncated = i < totalLines
				break
			}
			sb.WriteString(entry)
			actualEnd = i
		}
		if actualEnd < endLine && !truncated {
			truncated = true
		}

		obs := strings.TrimSuffix(sb.String(), "\n")
		if truncated {
			obs += fmt.Sprintf("\n... [Truncated: showing lines %d-%d of %d. Use start_line=%d to read more.]", startLine, actualEnd, totalLines, actualEnd+1)
		}

		return Result{
			Observation: obs,
			Done:        true,
			Meta: map[string]string{
				"path":        path,
				"total_lines": fmt.Sprintf("%d", totalLines),
				"start_line":  fmt.Sprintf("%d", startLine),
				"end_line":    fmt.Sprintf("%d", actualEnd),
				"truncated":   fmt.Sprintf("%t", truncated),
			},
		}, nil
	})
	spec.Capabilities = []ToolCapability{ToolCapReadOnly}
	return spec
}

// NewWriteFileTool returns a ToolSpec for the 'write_file' internal tool.
func NewWriteFileTool() ToolSpec {
	spec := NewInternalTool("write_file", "Create a new file, overwrite an existing file (overwrite=true), or append to a file (append=true)", func(ctx context.Context, command Command) (Result, error) {
		rawPath, ok := command.Input["path"].(string)
		if !ok || strings.TrimSpace(rawPath) == "" {
			return Result{}, fmt.Errorf("path is required for write_file")
		}
		path := resolveToolPath(rawPath, command.Meta)

		content, ok := command.Input["content"].(string)
		if !ok {
			return Result{}, fmt.Errorf("content is required for write_file")
		}

		overwrite, _ := command.Input["overwrite"].(bool)
		appendMode, _ := command.Input["append"].(bool)
		if overwrite && appendMode {
			return Result{}, fmt.Errorf("overwrite and append cannot both be true")
		}

		if info, err := os.Stat(path); err == nil {
			if info.IsDir() {
				return Result{}, fmt.Errorf("target path %s is a directory", path)
			}
			if !overwrite && !appendMode {
				return Result{}, fmt.Errorf("file %s already exists; pass overwrite=true, append=true, or use edit_file/edit_file_lines", path)
			}
		} else if !os.IsNotExist(err) {
			return Result{}, fmt.Errorf("failed to stat target path: %w", err)
		}

		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return Result{}, fmt.Errorf("failed to create parent directories: %w", err)
		}

		if appendMode {
			f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
			if err != nil {
				return Result{}, fmt.Errorf("failed to open file for append: %w", err)
			}
			_, writeErr := f.WriteString(content)
			closeErr := f.Close()
			if writeErr != nil {
				return Result{}, fmt.Errorf("failed to append to file: %w", writeErr)
			}
			if closeErr != nil {
				return Result{}, fmt.Errorf("failed to close file: %w", closeErr)
			}
		} else {
			if err := os.WriteFile(path, []byte(content), 0644); err != nil {
				return Result{}, fmt.Errorf("failed to write file: %w", err)
			}
		}

		action := "wrote"
		if appendMode {
			action = "appended"
		}
		return Result{
			Observation: fmt.Sprintf("Successfully %s %d bytes to %s.", action, len(content), path),
			Done:        true,
			Meta: map[string]string{
				"path":          path,
				"bytes_written": fmt.Sprintf("%d", len(content)),
			},
		}, nil
	})
	spec.Capabilities = []ToolCapability{ToolCapWrite}
	return spec
}

// NewListDirTool returns a ToolSpec for the 'list_dir' internal tool.
func NewListDirTool() ToolSpec {
	spec := NewInternalTool("list_dir", "List files and subdirectories in a directory with depth control and noisy-directory filtering", func(ctx context.Context, command Command) (Result, error) {
		rawPath, _ := command.Input["path"].(string)
		if strings.TrimSpace(rawPath) == "" {
			rawPath = "."
		}
		root := resolveToolPath(rawPath, command.Meta)

		info, err := os.Stat(root)
		if err != nil {
			return Result{}, fmt.Errorf("failed to stat directory: %w", err)
		}
		if !info.IsDir() {
			return Result{}, fmt.Errorf("%s is not a directory", root)
		}

		maxDepth := 2
		if rawDepth, exists := command.Input["max_depth"]; exists && rawDepth != nil {
			d := toInt(rawDepth)
			if d < 1 {
				return Result{}, fmt.Errorf("invalid max_depth %v: must be >= 1", rawDepth)
			}
			maxDepth = d
		}
		if maxDepth > listDirMaxDepth {
			maxDepth = listDirMaxDepth
		}

		var entries []string
		truncated := false
		walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if p == root {
				return nil
			}
			rel, relErr := filepath.Rel(root, p)
			if relErr != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			depth := strings.Count(relSlash, "/") + 1

			if d.IsDir() && noisyDirNames[d.Name()] {
				return filepath.SkipDir
			}
			if depth > maxDepth {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}

			if len(entries) >= listDirMaxItems {
				truncated = true
				return fs.SkipAll
			}

			if d.IsDir() {
				entries = append(entries, fmt.Sprintf("[dir]  %s/", relSlash))
				if depth == maxDepth {
					return filepath.SkipDir
				}
				return nil
			}

			var sizeStr string
			if fi, statErr := d.Info(); statErr == nil {
				sizeStr = fmt.Sprintf(" (%d bytes)", fi.Size())
			}
			entries = append(entries, fmt.Sprintf("[file] %s%s", relSlash, sizeStr))
			return nil
		})
		if walkErr != nil {
			return Result{}, fmt.Errorf("failed to list directory: %w", walkErr)
		}

		obs := strings.Join(entries, "\n")
		if obs == "" {
			obs = fmt.Sprintf("(empty directory: %s)", root)
		} else if truncated {
			obs += fmt.Sprintf("\n... (showing first %d entries)", listDirMaxItems)
		}

		return Result{
			Observation: obs,
			Done:        true,
			Meta: map[string]string{
				"path":      root,
				"count":     fmt.Sprintf("%d", len(entries)),
				"truncated": fmt.Sprintf("%t", truncated),
			},
		}, nil
	})
	spec.Capabilities = []ToolCapability{ToolCapReadOnly}
	return spec
}

func matchFilePattern(pattern, relSlash, baseName string) (bool, error) {
	p := filepath.ToSlash(strings.TrimSpace(pattern))
	if p == "" {
		return false, nil
	}
	// Handle common "**/" prefix by matching against suffix segments or basename.
	if strings.HasPrefix(p, "**/") {
		sub := strings.TrimPrefix(p, "**/")
		if !strings.Contains(sub, "/") {
			return filepath.Match(sub, baseName)
		}
		p = sub
	}
	if !strings.Contains(p, "/") {
		return filepath.Match(p, baseName)
	}
	if matched, err := filepath.Match(p, relSlash); err != nil {
		return false, err
	} else if matched {
		return true, nil
	}
	// Also allow matching relative path suffix when pattern has directory segments (e.g. "sub/*.go").
	parts := strings.Split(relSlash, "/")
	for i := 1; i < len(parts); i++ {
		if matched, err := filepath.Match(p, strings.Join(parts[i:], "/")); err == nil && matched {
			return true, nil
		}
	}
	return false, nil
}

// NewFindFilesTool returns a ToolSpec for the 'find_files' internal tool.
func NewFindFilesTool() ToolSpec {
	spec := NewInternalTool("find_files", "Find files by name or glob pattern (e.g. '*.go', '*_test.go', 'cmd/**/*.go') in the workspace", func(ctx context.Context, command Command) (Result, error) {
		pattern, ok := command.Input["pattern"].(string)
		if !ok || strings.TrimSpace(pattern) == "" {
			return Result{}, fmt.Errorf("pattern is required for find_files")
		}
		pattern = strings.TrimSpace(pattern)
		// Validate pattern syntax up front if no "**/"
		if !strings.Contains(pattern, "**/") {
			if _, err := filepath.Match(filepath.ToSlash(pattern), "sample"); err != nil {
				return Result{}, fmt.Errorf("invalid pattern %q: %w", pattern, err)
			}
		}

		rawDir, _ := command.Input["dir"].(string)
		if strings.TrimSpace(rawDir) == "" {
			rawDir = "."
		}
		root := resolveToolPath(rawDir, command.Meta)

		info, err := os.Stat(root)
		if err != nil {
			return Result{}, fmt.Errorf("failed to stat search directory: %w", err)
		}
		if !info.IsDir() {
			return Result{}, fmt.Errorf("%s is not a directory", root)
		}

		maxDepth := findFilesMaxDepth
		if rawDepth, exists := command.Input["max_depth"]; exists && rawDepth != nil {
			d := toInt(rawDepth)
			if d < 1 {
				return Result{}, fmt.Errorf("invalid max_depth %v: must be >= 1", rawDepth)
			}
			maxDepth = d
		}
		if maxDepth > findFilesMaxDepth {
			maxDepth = findFilesMaxDepth
		}

		includeHidden, _ := command.Input["include_hidden"].(bool)

		var matches []string
		truncated := false
		walkErr := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || p == root {
				return nil
			}
			name := d.Name()
			if d.IsDir() && noisyDirNames[name] {
				return filepath.SkipDir
			}
			if !includeHidden && strings.HasPrefix(name, ".") {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}

			rel, relErr := filepath.Rel(root, p)
			if relErr != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			depth := strings.Count(relSlash, "/") + 1
			if depth > maxDepth {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if depth == maxDepth {
					return filepath.SkipDir
				}
				return nil
			}

			matched, matchErr := matchFilePattern(pattern, relSlash, name)
			if matchErr != nil {
				return matchErr
			}
			if matched {
				if len(matches) >= findFilesMaxResults {
					truncated = true
					return fs.SkipAll
				}
				matches = append(matches, relSlash)
			}
			return nil
		})
		if walkErr != nil {
			return Result{}, fmt.Errorf("find_files failed: %w", walkErr)
		}

		obs := strings.Join(matches, "\n")
		if obs == "" {
			obs = "No matching files found."
		} else if truncated {
			obs += fmt.Sprintf("\n... (showing first %d matches)", findFilesMaxResults)
		}

		return Result{
			Observation: obs,
			Done:        true,
			Meta: map[string]string{
				"dir":       root,
				"count":     fmt.Sprintf("%d", len(matches)),
				"truncated": fmt.Sprintf("%t", truncated),
			},
		}, nil
	})
	spec.Capabilities = []ToolCapability{ToolCapReadOnly}
	return spec
}
