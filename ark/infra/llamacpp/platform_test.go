package llamacpp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// SPEC-LLAMA-008: Darwin / macOS CGo Build & Linking Isolation
func TestCGo_PlatformBuildDirectives(t *testing.T) {
	darwinFile := "runner_cgo_darwin.go"
	linuxFile := "runner_cgo_linux.go"

	// 1. Verify runner_cgo_darwin.go
	darwinData, err := os.ReadFile(darwinFile)
	if err != nil {
		t.Fatalf("Expected %s to exist for macOS support: %v", darwinFile, err)
	}
	darwinContent := string(darwinData)

	if !strings.Contains(darwinContent, "//go:build llamacpp && darwin") {
		t.Errorf("runner_cgo_darwin.go must contain '//go:build llamacpp && darwin'")
	}
	if !strings.Contains(darwinContent, "-framework Metal") {
		t.Errorf("runner_cgo_darwin.go must link with Apple Metal framework (-framework Metal)")
	}
	if !strings.Contains(darwinContent, "-framework Accelerate") {
		t.Errorf("runner_cgo_darwin.go must link with Apple Accelerate framework (-framework Accelerate)")
	}
	if !strings.Contains(darwinContent, "/opt/homebrew") {
		t.Errorf("runner_cgo_darwin.go should include Homebrew paths (/opt/homebrew)")
	}
	if strings.Contains(darwinContent, "/home/qtopierw") || strings.Contains(darwinContent, "/root/llama") {
		t.Errorf("runner_cgo_darwin.go must NOT contain hardcoded Linux user paths")
	}

	// 2. Verify runner_cgo_linux.go
	linuxData, err := os.ReadFile(linuxFile)
	if err != nil {
		t.Fatalf("Expected %s to exist for Linux support: %v", linuxFile, err)
	}
	linuxContent := string(linuxData)

	if !strings.Contains(linuxContent, "//go:build llamacpp && linux") {
		t.Errorf("runner_cgo_linux.go must contain '//go:build llamacpp && linux'")
	}

	// 3. Verify no lingering ambiguous runner_cgo.go
	if _, err := os.Stat("runner_cgo.go"); err == nil {
		t.Errorf("runner_cgo.go should be separated into runner_cgo_linux.go and runner_cgo_darwin.go to prevent platform collision")
	}

	// 4. Verify pure-Go stub exists for default builds
	stubData, err := os.ReadFile(filepath.Join(".", "runner_stub.go"))
	if err != nil {
		t.Fatalf("runner_stub.go should exist: %v", err)
	}
	if !strings.Contains(string(stubData), "//go:build !llamacpp") {
		t.Errorf("runner_stub.go must contain '//go:build !llamacpp'")
	}
}

// SPEC-LLAMA-009: Upstream llama.cpp v1.0.0 SemVer baseline compatibility and clean unprivileged CGo builds
func TestCGo_V1CleanDirectives(t *testing.T) {
	linuxFile := "runner_cgo_linux.go"
	linuxData, err := os.ReadFile(linuxFile)
	if err != nil {
		t.Fatalf("Failed to read %s: %v", linuxFile, err)
	}
	content := string(linuxData)

	// Inaccessible /root/ paths must be removed
	if strings.Contains(content, "/root/") {
		t.Errorf("runner_cgo_linux.go must NOT contain unprivileged /root/ paths that break non-root builds: %s", content)
	}

	// Must properly link against -lllama
	if !strings.Contains(content, "-lllama") {
		t.Errorf("runner_cgo_linux.go must link with -lllama")
	}

	// Verify bridge header declares v1.0.0 supported ABI functions
	bridgeH, err := os.ReadFile("bridge.h")
	if err != nil {
		t.Fatalf("Failed to read bridge.h: %v", err)
	}
	hContent := string(bridgeH)
	requiredSymbols := []string{
		"domour_llama_backend_init",
		"domour_llama_load",
		"domour_llama_tokenize",
		"domour_llama_forward",
		"domour_llama_decode_step",
		"domour_llama_get_logits",
		"domour_llama_kv_clear",
	}
	for _, sym := range requiredSymbols {
		if !strings.Contains(hContent, sym) {
			t.Errorf("bridge.h must declare symbol %q for v1.0.0 ABI", sym)
		}
	}
}

// TestChunkedPromptEvaluation verifies [SPEC-LLAMA-010]
func TestChunkedPromptEvaluation(t *testing.T) {
	// 1. Verify bridge.c dynamically respects llama_n_batch and eliminates hardcoded batch limits
	bridgeC, err := os.ReadFile("bridge.c")
	if err != nil {
		t.Fatalf("Failed to read bridge.c: %v", err)
	}
	content := string(bridgeC)
	if strings.Contains(content, "cparams.n_batch = 256") {
		t.Errorf("bridge.c must NOT hardcode cparams.n_batch = 256")
	}
	if !strings.Contains(content, "llama_n_batch") {
		t.Errorf("bridge.c must query batch size dynamically via llama_n_batch(dl->ctx)")
	}

	// 2. Verify runner_cgo uses relative index -1 for SampleNext logits retrieval
	for _, fname := range []string{"runner_cgo_linux.go", "runner_cgo_darwin.go"} {
		fbytes, err := os.ReadFile(fname)
		if err != nil {
			t.Fatalf("Failed to read %s: %v", fname, err)
		}
		fstr := string(fbytes)
		if !strings.Contains(fstr, "domour_llama_get_logits(c.handle, -1)") {
			t.Errorf("%s must retrieve terminal logits using relative index -1", fname)
		}
	}
}


