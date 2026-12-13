package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileEditTools(t *testing.T) {
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "test.txt")
	content := "Line 1\nLine 2\nLine 3\nLine 4\n"
	if err := os.WriteFile(testFile, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}

	manager := NewManager(WithCleanupInterval(0))
	defer manager.Close()

	if err := manager.Register(NewFileEditLinesTool()); err != nil {
		t.Fatalf("failed to register edit_lines tool: %v", err)
	}
	if err := manager.Register(NewEditFileTool()); err != nil {
		t.Fatalf("failed to register edit_file tool: %v", err)
	}

	t.Run("Edit lines - middle", func(t *testing.T) {
		_, err := manager.Execute(context.Background(), Command{
			Action: "edit_file_lines",
			Input: map[string]interface{}{
				"path":       testFile,
				"start_line": 2,
				"end_line":   3,
				"content":    "New Line 2\nNew Line 3",
			},
		})
		if err != nil {
			t.Fatalf("execution failed: %v", err)
		}

		data, _ := os.ReadFile(testFile)
		expected := "Line 1\nNew Line 2\nNew Line 3\nLine 4\n"
		if string(data) != expected {
			t.Errorf("expected %q, got %q", expected, string(data))
		}
	})

	t.Run("Edit file - unique single", func(t *testing.T) {
		_, err := manager.Execute(context.Background(), Command{
			Action: "edit_file",
			Input: map[string]interface{}{
				"path": testFile,
				"old":  "Line 4",
				"new":  "Updated Line 4",
			},
		})
		if err != nil {
			t.Fatalf("execution failed: %v", err)
		}

		data, _ := os.ReadFile(testFile)
		if !strings.Contains(string(data), "Updated Line 4") {
			t.Errorf("expected observation to contain 'Updated Line 4', got: %q", string(data))
		}
	})

	t.Run("Edit file - ambiguous", func(t *testing.T) {
		// Reset file to have duplicates
		os.WriteFile(testFile, []byte("Duplicate\nDuplicate\n"), 0644)
		_, err := manager.Execute(context.Background(), Command{
			Action: "edit_file",
			Input: map[string]interface{}{
				"path": testFile,
				"old":  "Duplicate",
				"new":  "Changed",
			},
		})
		if err == nil {
			t.Error("expected error for ambiguous replacement, got nil")
		}
		if !strings.Contains(err.Error(), "found 2 times") {
			t.Errorf("expected 'found 2 times' error, got: %v", err)
		}
	})

	t.Run("Edit file - batch atomic and CRLF preserved", func(t *testing.T) {
		crlfFile := filepath.Join(tmpDir, "crlf.txt")
		os.WriteFile(crlfFile, []byte("alpha\r\nbeta\r\ngamma\r\n"), 0644)

		// Overlap must fail atomically without modifying the file
		_, err := manager.Execute(context.Background(), Command{
			Action: "edit_file",
			Input: map[string]interface{}{
				"path": crlfFile,
				"edits": []interface{}{
					map[string]interface{}{"old": "alpha\nbeta", "new": "A\nB"},
					map[string]interface{}{"old": "beta\ngamma", "new": "B\nG"},
				},
			},
		})
		if err == nil || !strings.Contains(err.Error(), "overlap") {
			t.Fatalf("expected overlap error, got: %v", err)
		}
		if raw, _ := os.ReadFile(crlfFile); string(raw) != "alpha\r\nbeta\r\ngamma\r\n" {
			t.Fatalf("expected file untouched on overlap failure, got %q", string(raw))
		}

		// Valid batch edit preserves CRLF
		_, err = manager.Execute(context.Background(), Command{
			Action: "edit_file",
			Input: map[string]interface{}{
				"path": crlfFile,
				"edits": []interface{}{
					map[string]interface{}{"old": "alpha", "new": "ALPHA"},
					map[string]interface{}{"old": "gamma", "new": "GAMMA"},
				},
			},
		})
		if err != nil {
			t.Fatalf("batch edit_file failed: %v", err)
		}
		if raw, _ := os.ReadFile(crlfFile); string(raw) != "ALPHA\r\nbeta\r\nGAMMA\r\n" {
			t.Fatalf("expected CRLF preserved, got %q", string(raw))
		}
	})

	t.Run("Edit lines - out of bounds", func(t *testing.T) {
		_, err := manager.Execute(context.Background(), Command{
			Action: "edit_file_lines",
			Input: map[string]interface{}{
				"path":       testFile,
				"start_line": 10,
				"end_line":   11,
				"content":    "Oops",
			},
		})
		if err == nil {
			t.Error("expected error for out of bounds line range, got nil")
		}
	})
}

func TestFileAndRuntimeTools_ResolveWorkspace(t *testing.T) {
	wsDir := t.TempDir()
	notesPath := filepath.Join(wsDir, "notes.txt")
	if err := os.WriteFile(notesPath, []byte("hello world\nsecond line\n"), 0644); err != nil {
		t.Fatalf("failed to write notes.txt: %v", err)
	}

	manager := NewManager(WithCleanupInterval(0))
	defer manager.Close()

	if err := manager.Register(NewEditFileTool()); err != nil {
		t.Fatalf("register edit_file failed: %v", err)
	}
	if err := manager.Register(NewFileEditLinesTool()); err != nil {
		t.Fatalf("register edit_file_lines failed: %v", err)
	}
	if err := manager.Register(NewRuntimeInfoTool()); err != nil {
		t.Fatalf("register get_runtime_info failed: %v", err)
	}

	// 1. edit_file resolves relative path against Meta["workspace"]
	if _, err := manager.Execute(context.Background(), Command{
		Action: "edit_file",
		Input: map[string]interface{}{
			"path": "notes.txt",
			"old":  "hello world",
			"new":  "hello workspace",
		},
		Meta: map[string]string{"workspace": wsDir},
	}); err != nil {
		t.Fatalf("edit_file with relative workspace path failed: %v", err)
	}

	// 2. edit_file_lines resolves relative path against Meta["workspace"]
	if _, err := manager.Execute(context.Background(), Command{
		Action: "edit_file_lines",
		Input: map[string]interface{}{
			"path":       "notes.txt",
			"start_line": 2,
			"end_line":   2,
			"content":    "updated line",
		},
		Meta: map[string]string{"workspace": wsDir},
	}); err != nil {
		t.Fatalf("edit_file_lines with relative workspace path failed: %v", err)
	}

	updated, err := os.ReadFile(notesPath)
	if err != nil {
		t.Fatalf("read notes.txt failed: %v", err)
	}
	if string(updated) != "hello workspace\nupdated line\n" {
		t.Fatalf("unexpected notes.txt content: %q", string(updated))
	}

	// 3. get_runtime_info reports Meta["workspace"]
	res, err := manager.Execute(context.Background(), Command{
		Action: "get_runtime_info",
		Meta:   map[string]string{"workspace": wsDir},
	})
	if err != nil {
		t.Fatalf("get_runtime_info failed: %v", err)
	}
	var info map[string]interface{}
	if err := json.Unmarshal([]byte(res.Observation), &info); err != nil {
		t.Fatalf("unmarshal get_runtime_info output failed: %v", err)
	}
	if info["workspace"] != wsDir {
		t.Fatalf("expected get_runtime_info workspace=%q, got %v", wsDir, info["workspace"])
	}
}

func TestReadFileTool(t *testing.T) {
	wsDir := t.TempDir()
	manager := NewManager(WithCleanupInterval(0))
	defer manager.Close()
	if err := manager.Register(NewReadFileTool()); err != nil {
		t.Fatalf("register read_file failed: %v", err)
	}

	// 1. Sub-range reading with workspace relative path
	samplePath := filepath.Join(wsDir, "sample.txt")
	if err := os.WriteFile(samplePath, []byte("alpha\nbeta\ngamma\ndelta\n"), 0644); err != nil {
		t.Fatalf("write sample.txt: %v", err)
	}
	res, err := manager.Execute(context.Background(), Command{
		Action: "read_file",
		Input: map[string]interface{}{
			"path":       "sample.txt",
			"start_line": 2,
			"end_line":   3,
		},
		Meta: map[string]string{"workspace": wsDir},
	})
	if err != nil {
		t.Fatalf("read_file sub-range failed: %v", err)
	}
	if !strings.Contains(res.Observation, "2: beta") || !strings.Contains(res.Observation, "3: gamma") {
		t.Fatalf("unexpected sub-range output: %q", res.Observation)
	}
	if strings.Contains(res.Observation, "1: alpha") || strings.Contains(res.Observation, "4: delta") {
		t.Fatalf("sub-range leaked lines outside [2,3]: %q", res.Observation)
	}

	// 2. Large file truncation (>800 lines)
	var sb strings.Builder
	for i := 1; i <= 850; i++ {
		fmt.Fprintf(&sb, "line-%d\n", i)
	}
	largePath := filepath.Join(wsDir, "large.txt")
	if err := os.WriteFile(largePath, []byte(sb.String()), 0644); err != nil {
		t.Fatalf("write large.txt: %v", err)
	}
	largeRes, err := manager.Execute(context.Background(), Command{
		Action: "read_file",
		Input:  map[string]interface{}{"path": largePath},
	})
	if err != nil {
		t.Fatalf("read_file large failed: %v", err)
	}
	if largeRes.Meta["truncated"] != "true" {
		t.Fatalf("expected truncated=true, got %q", largeRes.Meta["truncated"])
	}
	if !strings.Contains(largeRes.Observation, "800: line-800") || strings.Contains(largeRes.Observation, "801: line-801") {
		t.Fatalf("expected truncation at 800 lines")
	}

	// 3. Binary file detection
	binPath := filepath.Join(wsDir, "blob.bin")
	if err := os.WriteFile(binPath, []byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x01, 0x02}, 0644); err != nil {
		t.Fatalf("write blob.bin: %v", err)
	}
	binRes, err := manager.Execute(context.Background(), Command{
		Action: "read_file",
		Input:  map[string]interface{}{"path": binPath},
	})
	if err != nil {
		t.Fatalf("read_file binary failed: %v", err)
	}
	if !strings.Contains(strings.ToLower(binRes.Observation), "binary") {
		t.Fatalf("expected binary file notice, got: %q", binRes.Observation)
	}

	// 4. Directory error
	if _, err := manager.Execute(context.Background(), Command{
		Action: "read_file",
		Input:  map[string]interface{}{"path": wsDir},
	}); err == nil {
		t.Fatal("expected error reading directory")
	}

	// 5. Invalid range error
	if _, err := manager.Execute(context.Background(), Command{
		Action: "read_file",
		Input: map[string]interface{}{
			"path":       samplePath,
			"start_line": 4,
			"end_line":   2,
		},
	}); err == nil {
		t.Fatal("expected error for end_line < start_line")
	}
}

func TestWriteFileTool(t *testing.T) {
	wsDir := t.TempDir()
	manager := NewManager(WithCleanupInterval(0))
	defer manager.Close()
	if err := manager.Register(NewWriteFileTool()); err != nil {
		t.Fatalf("register write_file failed: %v", err)
	}

	// 1. Create nested new file via relative workspace path
	if _, err := manager.Execute(context.Background(), Command{
		Action: "write_file",
		Input: map[string]interface{}{
			"path":    "nested/dir/hello.txt",
			"content": "hello",
		},
		Meta: map[string]string{"workspace": wsDir},
	}); err != nil {
		t.Fatalf("write_file create failed: %v", err)
	}
	targetPath := filepath.Join(wsDir, "nested/dir/hello.txt")
	if data, err := os.ReadFile(targetPath); err != nil || string(data) != "hello" {
		t.Fatalf("unexpected file content: %q, err=%v", string(data), err)
	}

	// 2. Refuse overwrite by default
	if _, err := manager.Execute(context.Background(), Command{
		Action: "write_file",
		Input: map[string]interface{}{
			"path":    targetPath,
			"content": "clobber",
		},
	}); err == nil {
		t.Fatal("expected error when overwriting without overwrite=true")
	}

	// 3. Explicit overwrite
	if _, err := manager.Execute(context.Background(), Command{
		Action: "write_file",
		Input: map[string]interface{}{
			"path":      targetPath,
			"content":   "v2",
			"overwrite": true,
		},
	}); err != nil {
		t.Fatalf("write_file overwrite failed: %v", err)
	}
	if data, _ := os.ReadFile(targetPath); string(data) != "v2" {
		t.Fatalf("expected 'v2', got %q", string(data))
	}

	// 4. Append
	if _, err := manager.Execute(context.Background(), Command{
		Action: "write_file",
		Input: map[string]interface{}{
			"path":    targetPath,
			"content": "-appended",
			"append":  true,
		},
	}); err != nil {
		t.Fatalf("write_file append failed: %v", err)
	}
	if data, _ := os.ReadFile(targetPath); string(data) != "v2-appended" {
		t.Fatalf("expected 'v2-appended', got %q", string(data))
	}

	// 5. Mutually exclusive overwrite + append
	if _, err := manager.Execute(context.Background(), Command{
		Action: "write_file",
		Input: map[string]interface{}{
			"path":      targetPath,
			"content":   "bad",
			"overwrite": true,
			"append":    true,
		},
	}); err == nil {
		t.Fatal("expected error when both overwrite and append are true")
	}
}

func TestListDirTool(t *testing.T) {
	wsDir := t.TempDir()
	manager := NewManager(WithCleanupInterval(0))
	defer manager.Close()
	if err := manager.Register(NewListDirTool()); err != nil {
		t.Fatalf("register list_dir failed: %v", err)
	}

	// Create files, nested dirs, and noisy dirs (.git, node_modules)
	for _, rel := range []string{
		"main.go",
		"sub/a.go",
		"sub/deep/b.go",
		".git/HEAD",
		"node_modules/pkg/index.js",
	} {
		p := filepath.Join(wsDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	res, err := manager.Execute(context.Background(), Command{
		Action: "list_dir",
		Input: map[string]interface{}{
			"max_depth": 2,
		},
		Meta: map[string]string{"workspace": wsDir},
	})
	if err != nil {
		t.Fatalf("list_dir failed: %v", err)
	}
	if !strings.Contains(res.Observation, "main.go") || !strings.Contains(res.Observation, "sub/a.go") {
		t.Fatalf("expected main.go and sub/a.go, got: %q", res.Observation)
	}
	if strings.Contains(res.Observation, "sub/deep/b.go") {
		t.Fatalf("expected depth=2 to exclude sub/deep/b.go, got: %q", res.Observation)
	}
	if strings.Contains(res.Observation, ".git") || strings.Contains(res.Observation, "node_modules") {
		t.Fatalf("expected noisy dirs to be skipped, got: %q", res.Observation)
	}
}

func TestFindFilesTool(t *testing.T) {
	wsDir := t.TempDir()
	manager := NewManager(WithCleanupInterval(0))
	defer manager.Close()
	if err := manager.Register(NewFindFilesTool()); err != nil {
		t.Fatalf("register find_files failed: %v", err)
	}

	for _, rel := range []string{
		"main.go",
		"pkg/util.go",
		"pkg/util_test.go",
		".hidden/secret.go",
		".git/config",
		"node_modules/a/index.go",
	} {
		p := filepath.Join(wsDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}

	// 1. Glob *.go skips hidden and noisy dirs
	res, err := manager.Execute(context.Background(), Command{
		Action: "find_files",
		Input:  map[string]interface{}{"pattern": "*.go"},
		Meta:   map[string]string{"workspace": wsDir},
	})
	if err != nil {
		t.Fatalf("find_files *.go failed: %v", err)
	}
	if !strings.Contains(res.Observation, "main.go") || !strings.Contains(res.Observation, "pkg/util.go") {
		t.Fatalf("expected main.go and pkg/util.go, got: %q", res.Observation)
	}
	if strings.Contains(res.Observation, "secret.go") || strings.Contains(res.Observation, "node_modules") {
		t.Fatalf("expected hidden/noisy files excluded, got: %q", res.Observation)
	}

	// 2. Pattern with **/*_test.go
	testRes, err := manager.Execute(context.Background(), Command{
		Action: "find_files",
		Input:  map[string]interface{}{"pattern": "**/*_test.go"},
		Meta:   map[string]string{"workspace": wsDir},
	})
	if err != nil {
		t.Fatalf("find_files **/*_test.go failed: %v", err)
	}
	if strings.TrimSpace(testRes.Observation) != "pkg/util_test.go" {
		t.Fatalf("expected only pkg/util_test.go, got: %q", testRes.Observation)
	}

	// 3. include_hidden=true finds .hidden/secret.go (still skips .git)
	hiddenRes, err := manager.Execute(context.Background(), Command{
		Action: "find_files",
		Input: map[string]interface{}{
			"pattern":        "secret.go",
			"include_hidden": true,
		},
		Meta: map[string]string{"workspace": wsDir},
	})
	if err != nil {
		t.Fatalf("find_files include_hidden failed: %v", err)
	}
	if !strings.Contains(hiddenRes.Observation, ".hidden/secret.go") {
		t.Fatalf("expected .hidden/secret.go, got: %q", hiddenRes.Observation)
	}
}
