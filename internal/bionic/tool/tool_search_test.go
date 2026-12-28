package tool

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSearchGrepTool(t *testing.T) {
	// Create a temporary directory
	tmpDir := t.TempDir()

	// Create a test file
	testFile := filepath.Join(tmpDir, "hello.txt")
	content := "Hello world\nThis is a test\nSniphunt is fast\n"
	if err := os.WriteFile(testFile, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write test file: %v", err)
	}

	manager := NewManager(WithCleanupInterval(0))
	defer manager.Close()

	if err := manager.Register(NewSearchGrepTool()); err != nil {
		t.Fatalf("failed to register tool: %v", err)
	}

	t.Run("Basic search", func(t *testing.T) {
		result, err := manager.Execute(context.Background(), Command{
			Action: "grep_search",
			Input: map[string]interface{}{
				"pattern": "Sniphunt",
				"dir":     tmpDir,
			},
		})
		if err != nil {
			t.Fatalf("execution failed: %v", err)
		}

		if !strings.Contains(result.Observation, "Sniphunt is fast") {
			t.Errorf("expected observation to contain 'Sniphunt is fast', got: %q", result.Observation)
		}
		if !strings.Contains(result.Observation, "hello.txt:3") {
			t.Errorf("expected observation to contain file path and line number, got: %q", result.Observation)
		}
	})

	t.Run("No matches", func(t *testing.T) {
		result, err := manager.Execute(context.Background(), Command{
			Action: "grep_search",
			Input: map[string]interface{}{
				"pattern": "nonexistent",
				"dir":     tmpDir,
			},
		})
		if err != nil {
			t.Fatalf("execution failed: %v", err)
		}

		if result.Observation != "No matches found." {
			t.Errorf("expected 'No matches found.', got: %q", result.Observation)
		}
	})

	t.Run("Missing pattern", func(t *testing.T) {
		_, err := manager.Execute(context.Background(), Command{
			Action: "grep_search",
			Input: map[string]interface{}{
				"dir": tmpDir,
			},
		})
		if err == nil {
			t.Error("expected error for missing pattern, got nil")
		}
	})

	t.Run("Case insensitive, extensions without dot, files_only, context_lines, binary skip", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(tmpDir, "code.go"), []byte("line1\nSnIpHuNtMatch\nline3\n"), 0644); err != nil {
			t.Fatalf("write code.go: %v", err)
		}
		if err := os.WriteFile(filepath.Join(tmpDir, "blob.bin"), []byte{'a', 0x00, 's', 'n', 'i', 'p', 'h', 'u', 'n', 't'}, 0644); err != nil {
			t.Fatalf("write blob.bin: %v", err)
		}
		if err := os.MkdirAll(filepath.Join(tmpDir, "node_modules/pkg"), 0755); err != nil {
			t.Fatalf("mkdir node_modules: %v", err)
		}
		if err := os.WriteFile(filepath.Join(tmpDir, "node_modules/pkg/a.go"), []byte("sniphuntmatch"), 0644); err != nil {
			t.Fatalf("write node_modules file: %v", err)
		}

		// case_insensitive + extensions without dot + context_lines
		res, err := manager.Execute(context.Background(), Command{
			Action: "grep_search",
			Input: map[string]interface{}{
				"pattern":          "sniphuntmatch",
				"extensions":       "go",
				"case_insensitive": true,
				"context_lines":    1,
			},
			Meta: map[string]string{"workspace": tmpDir},
		})
		if err != nil {
			t.Fatalf("grep_search failed: %v", err)
		}
		if !strings.Contains(res.Observation, "code.go:2: SnIpHuNtMatch") || !strings.Contains(res.Observation, "code.go-1- line1") {
			t.Fatalf("expected match with context, got: %q", res.Observation)
		}
		if strings.Contains(res.Observation, "node_modules") || strings.Contains(res.Observation, "blob.bin") {
			t.Fatalf("expected node_modules and binary skipped, got: %q", res.Observation)
		}

		// files_only
		filesRes, err := manager.Execute(context.Background(), Command{
			Action: "grep_search",
			Input: map[string]interface{}{
				"pattern":          "sniphunt",
				"case_insensitive": true,
				"files_only":       true,
			},
			Meta: map[string]string{"workspace": tmpDir},
		})
		if err != nil {
			t.Fatalf("grep_search files_only failed: %v", err)
		}
		if !strings.Contains(filesRes.Observation, "hello.txt") || !strings.Contains(filesRes.Observation, "code.go") {
			t.Fatalf("expected hello.txt and code.go, got: %q", filesRes.Observation)
		}
		if strings.Contains(filesRes.Observation, "Sniphunt is fast") {
			t.Fatalf("expected files_only not to include line contents, got: %q", filesRes.Observation)
		}
	})

	t.Run("Fixed strings and gitignore", func(t *testing.T) {
		giDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(giDir, ".gitignore"), []byte("*.ignored\n"), 0644); err != nil {
			t.Fatalf("write .gitignore: %v", err)
		}
		if err := os.WriteFile(filepath.Join(giDir, "keep.go"), []byte("result := foo(bar)[0]\n"), 0644); err != nil {
			t.Fatalf("write keep.go: %v", err)
		}
		if err := os.WriteFile(filepath.Join(giDir, "skip.ignored"), []byte("result := foo(bar)[0]\n"), 0644); err != nil {
			t.Fatalf("write skip.ignored: %v", err)
		}

		res, err := manager.Execute(context.Background(), Command{
			Action: "grep_search",
			Input: map[string]interface{}{
				"pattern":       "foo(bar)[0]",
				"dir":           giDir,
				"fixed_strings": true,
			},
		})
		if err != nil {
			t.Fatalf("grep_search fixed_strings failed: %v", err)
		}
		if !strings.Contains(res.Observation, "keep.go:1: result := foo(bar)[0]") {
			t.Fatalf("expected literal match in keep.go, got: %q", res.Observation)
		}
		if strings.Contains(res.Observation, "skip.ignored") {
			t.Fatalf("expected skip.ignored to be excluded by .gitignore, got: %q", res.Observation)
		}
	})
}
