package tool

import (
	"context"
	"encoding/json"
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
	if err := manager.Register(NewFileReplaceTool()); err != nil {
		t.Fatalf("failed to register replace tool: %v", err)
	}

	t.Run("Edit lines - middle", func(t *testing.T) {
		_, err := manager.Execute(context.Background(), Command{
			Action: "file.edit_lines",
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

	t.Run("Replace - unique", func(t *testing.T) {
		_, err := manager.Execute(context.Background(), Command{
			Action: "file.replace",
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

	t.Run("Replace - ambiguous", func(t *testing.T) {
		// Reset file to have duplicates
		os.WriteFile(testFile, []byte("Duplicate\nDuplicate\n"), 0644)
		_, err := manager.Execute(context.Background(), Command{
			Action: "file.replace",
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

	t.Run("Edit lines - out of bounds", func(t *testing.T) {
		_, err := manager.Execute(context.Background(), Command{
			Action: "file.edit_lines",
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

	if err := manager.Register(NewFileReplaceTool()); err != nil {
		t.Fatalf("register file.replace failed: %v", err)
	}
	if err := manager.Register(NewFileEditLinesTool()); err != nil {
		t.Fatalf("register file.edit_lines failed: %v", err)
	}
	if err := manager.Register(NewRuntimeInfoTool()); err != nil {
		t.Fatalf("register runtime.info failed: %v", err)
	}

	// 1. file.replace resolves relative path against Meta["workspace"]
	if _, err := manager.Execute(context.Background(), Command{
		Action: "file.replace",
		Input: map[string]interface{}{
			"path": "notes.txt",
			"old":  "hello world",
			"new":  "hello workspace",
		},
		Meta: map[string]string{"workspace": wsDir},
	}); err != nil {
		t.Fatalf("file.replace with relative workspace path failed: %v", err)
	}

	// 2. file.edit_lines resolves relative path against Meta["workspace"]
	if _, err := manager.Execute(context.Background(), Command{
		Action: "file.edit_lines",
		Input: map[string]interface{}{
			"path":       "notes.txt",
			"start_line": 2,
			"end_line":   2,
			"content":    "updated line",
		},
		Meta: map[string]string{"workspace": wsDir},
	}); err != nil {
		t.Fatalf("file.edit_lines with relative workspace path failed: %v", err)
	}

	updated, err := os.ReadFile(notesPath)
	if err != nil {
		t.Fatalf("read notes.txt failed: %v", err)
	}
	if string(updated) != "hello workspace\nupdated line\n" {
		t.Fatalf("unexpected notes.txt content: %q", string(updated))
	}

	// 3. runtime.info reports Meta["workspace"]
	res, err := manager.Execute(context.Background(), Command{
		Action: "runtime.info",
		Meta:   map[string]string{"workspace": wsDir},
	})
	if err != nil {
		t.Fatalf("runtime.info failed: %v", err)
	}
	var info map[string]interface{}
	if err := json.Unmarshal([]byte(res.Observation), &info); err != nil {
		t.Fatalf("unmarshal runtime.info output failed: %v", err)
	}
	if info["workspace"] != wsDir {
		t.Fatalf("expected runtime.info workspace=%q, got %v", wsDir, info["workspace"])
	}
}
