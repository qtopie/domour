package d2svg

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/qtopie/domour/ark/flow"
	"github.com/qtopie/domour/ark/flow/d2"
)

func TestCompileAndExtractSelfDescribingSVG(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mock d2 script test")
	}

	encodedID := base64.StdEncoding.EncodeToString([]byte("start"))
	mockBin := filepath.Join(t.TempDir(), "mock-d2")
	script := fmt.Sprintf("#!/bin/sh\ncat >/dev/null\nprintf '<svg viewBox=\"0 0 100 100\"><g class=\"%s\"><rect/></g></svg>'\n", encodedID)
	if err := os.WriteFile(mockBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock d2: %v", err)
	}

	prev := d2Binary
	d2Binary = mockBin
	defer func() { d2Binary = prev }()

	src := "start: \"Start\" { class: trigger }\n"
	pkg, err := CompileSelfDescribingSVG(context.Background(), src)
	if err != nil {
		t.Fatalf("CompileSelfDescribingSVG error = %v", err)
	}
	if !strings.Contains(pkg.SVGContent, `id="start" data-node-id="start"`) {
		t.Fatalf("expected canonical node id injection in SVG:\n%s", pkg.SVGContent)
	}
	if !strings.Contains(pkg.SVGContent, ".status-skipped") {
		t.Fatal("expected .status-skipped style in SVG")
	}

	gotD2, gotFP, err := ExtractD2FromSVG(pkg.SVGContent)
	if err != nil {
		t.Fatalf("ExtractD2FromSVG error = %v", err)
	}
	if gotD2 != src || gotFP != d2.ComputeFingerprint(src) {
		t.Fatalf("extracted (%q, %q), want (%q, %q)", gotD2, gotFP, src, d2.ComputeFingerprint(src))
	}

	// Tampering D2 source must fail fingerprint check.
	tampered := strings.Replace(pkg.SVGContent, "Start", "Tampered", 1)
	if _, _, err := ExtractD2FromSVG(tampered); err == nil {
		t.Fatal("expected fingerprint mismatch error for tampered SVG")
	}
}

func TestExtractD2FromSVG_NotSelfDescribing(t *testing.T) {
	t.Parallel()

	if _, _, err := ExtractD2FromSVG(`<svg><rect/></svg>`); !errors.Is(err, flow.ErrNotSelfDescribing) {
		t.Fatalf("expected ErrNotSelfDescribing, got %v", err)
	}
}

func TestCompileAndExtractSelfDescribingSVG_RealD2(t *testing.T) {
	if _, err := exec.LookPath("d2"); err != nil {
		if _, err2 := exec.LookPath("/usr/local/bin/d2"); err2 != nil {
			t.Skip("d2 CLI not installed; skipping real d2 test")
		}
	}

	src := `direction: right
vars: {
  env: prod
}
start: "Start" {
  class: trigger
}
build: "Build" {
  class: action
  action: builder
  cmd: "echo ok"
}
deploy: "Deploy" {
  class: action
  action: deployer
}
start -> build
build -> deploy: "outputs.ok == true && vars.env == 'prod'"
`

	pkg, err := CompileSelfDescribingSVG(context.Background(), src)
	if err != nil {
		t.Fatalf("CompileSelfDescribingSVG error = %v", err)
	}
	if pkg.D2Source != src {
		t.Fatalf("D2Source mismatch: got %q, want %q", pkg.D2Source, src)
	}
	wantFP := d2.ComputeFingerprint(src)
	if pkg.Fingerprint != wantFP {
		t.Fatalf("Fingerprint = %q, want %q", pkg.Fingerprint, wantFP)
	}

	for _, substr := range []string{
		"<svg",
		".status-running",
		".status-skipped",
		`id="start" data-node-id="start"`,
		`id="build" data-node-id="build"`,
		`id="deploy" data-node-id="deploy"`,
		`id="build__action" data-parent-node-id="build"`,
		`data-edge-from="start" data-edge-to="build"`,
		`data-edge-from="build" data-edge-to="deploy"`,
		`.edge-taken`,
		`.edge-skipped`,
	} {
		if !strings.Contains(pkg.SVGContent, substr) {
			t.Fatalf("expected SVGContent to contain %q", substr)
		}
	}

	gotD2, gotFP, err := ExtractD2FromSVG(pkg.SVGContent)
	if err != nil {
		t.Fatalf("ExtractD2FromSVG error = %v", err)
	}
	if gotD2 != src || gotFP != wantFP {
		t.Fatalf("ExtractD2FromSVG = (%q, %q), want (%q, %q)", gotD2, gotFP, src, wantFP)
	}

	gotWF, gotWFFP, err := ExtractWorkflowFromSVG(pkg.SVGContent)
	if err != nil {
		t.Fatalf("ExtractWorkflowFromSVG error = %v", err)
	}
	if gotWF != src || gotWFFP != wantFP {
		t.Fatalf("ExtractWorkflowFromSVG = (%q, %q), want (%q, %q)", gotWF, gotWFFP, src, wantFP)
	}

	store := flow.NewMemoryStore()
	eng := flow.NewEngine(store, flow.WithGraphParser(d2.Parse))
	eng.RegisterAction("builder", flow.ActionFunc(func(actx *flow.ActionContext) (map[string]any, error) {
		return map[string]any{"ok": true}, nil
	}))
	eng.RegisterAction("deployer", flow.ActionFunc(func(actx *flow.ActionContext) (map[string]any, error) {
		return map[string]any{"deployed": true}, nil
	}))

	ctx := context.Background()
	if err := store.CreateWorkflowRun(ctx, &flow.WorkflowRunMeta{
		ID:          "real-d2-run",
		WorkflowID:  "wf-real-d2",
		D2Source:    gotD2,
		Fingerprint: gotFP,
	}, nil); err != nil {
		t.Fatalf("CreateWorkflowRun error = %v", err)
	}
	if err := eng.Execute(ctx, "real-d2-run"); err != nil {
		t.Fatalf("Engine.Execute error = %v", err)
	}
	_, state, err := store.GetWorkflowRun(ctx, "real-d2-run")
	if err != nil {
		t.Fatalf("GetWorkflowRun error = %v", err)
	}
	if state.Status != flow.StatusSucceeded {
		t.Fatalf("state.Status = %q, want %q", state.Status, flow.StatusSucceeded)
	}
	if state.Nodes["build"].Status != flow.StatusSucceeded {
		t.Fatalf("build.Status = %q, want %q", state.Nodes["build"].Status, flow.StatusSucceeded)
	}
	if state.Nodes["deploy"].Status != flow.StatusSucceeded {
		t.Fatalf("deploy.Status = %q, want %q", state.Nodes["deploy"].Status, flow.StatusSucceeded)
	}

	tampered := strings.Replace(pkg.SVGContent, "Deploy", "Tampered", 1)
	if _, _, err := ExtractD2FromSVG(tampered); err == nil || !strings.Contains(err.Error(), "fingerprint mismatch") {
		t.Fatalf("expected fingerprint mismatch error, got %v", err)
	}
}

func TestExtractD2FromSVG_CorruptedMetadata(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		svg     string
		wantErr string
	}{
		{
			name:    "missing fingerprint",
			svg:     `<svg><metadata><workflow:package><workflow:d2-source><![CDATA[a -> b]]></workflow:d2-source></workflow:package></metadata></svg>`,
			wantErr: "missing fingerprint",
		},
		{
			name:    "missing d2-source",
			svg:     `<svg><metadata><workflow:package><workflow:fingerprint>sha256:abc</workflow:fingerprint></workflow:package></metadata></svg>`,
			wantErr: "missing d2-source",
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := ExtractD2FromSVG(tc.svg)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if errors.Is(err, flow.ErrNotSelfDescribing) {
				t.Fatalf("expected non-ErrNotSelfDescribing error, got %v", err)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestCompileSelfDescribingSVG_BinaryFailure(t *testing.T) {
	prev := d2Binary
	defer func() { d2Binary = prev }()

	t.Run("missing binary", func(t *testing.T) {
		d2Binary = filepath.Join(t.TempDir(), "nonexistent-d2")
		_, err := CompileSelfDescribingSVG(context.Background(), "a -> b")
		if err == nil || !strings.Contains(err.Error(), "d2 compile failed") {
			t.Fatalf("expected d2 compile failed error, got %v", err)
		}
	})

	t.Run("invalid svg output", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX mock d2 script test")
		}
		mockBin := filepath.Join(t.TempDir(), "bad-d2")
		script := "#!/bin/sh\ncat >/dev/null\nprintf 'not-an-svg'\n"
		if err := os.WriteFile(mockBin, []byte(script), 0o755); err != nil {
			t.Fatalf("write mock d2: %v", err)
		}
		d2Binary = mockBin
		_, err := CompileSelfDescribingSVG(context.Background(), "a -> b")
		if err == nil || !strings.Contains(err.Error(), "invalid SVG") {
			t.Fatalf("expected invalid SVG error, got %v", err)
		}
	})
}

func TestBuildFallbackSelfDescribingSVG_And_CompileOrFallback(t *testing.T) {
	src := `start: "Start <init>" {
  class: trigger
}
gate: "Approve & Go" {
  class: guardrail
}
deploy: "Deploy Prod" {
  class: action
}
start -> gate
gate -> deploy: "outputs.approved == true"
deploy -> start: "outputs.retry == true"
`

	pkg, err := BuildFallbackSelfDescribingSVG(src)
	if err != nil {
		t.Fatalf("BuildFallbackSelfDescribingSVG error = %v", err)
	}
	for _, substr := range []string{
		"<svg ",
		`id="start" data-node-id="start" data-node-type="trigger"`,
		`id="gate" data-node-id="gate" data-node-type="guardrail"`,
		`data-edge-from="start" data-edge-to="gate" data-edge-index="0"`,
		`data-edge-from="gate" data-edge-to="deploy" data-edge-index="0"`,
		`Start &lt;init&gt;`,
		`.edge-taken`,
		`.edge-skipped`,
	} {
		if !strings.Contains(pkg.SVGContent, substr) {
			t.Fatalf("fallback SVG missing %q", substr)
		}
	}

	gotD2, gotFP, err := ExtractD2FromSVG(pkg.SVGContent)
	if err != nil || gotD2 != src || gotFP != d2.ComputeFingerprint(src) {
		t.Fatalf("fallback SVG round-trip mismatch: err=%v", err)
	}

	prev := d2Binary
	d2Binary = filepath.Join(t.TempDir(), "missing-d2")
	defer func() { d2Binary = prev }()

	fallbackPkg, err := CompileOrFallbackSVG(context.Background(), src)
	if err != nil {
		t.Fatalf("CompileOrFallbackSVG error = %v", err)
	}
	if _, _, err := ExtractD2FromSVG(fallbackPkg.SVGContent); err != nil {
		t.Fatalf("ExtractD2FromSVG on CompileOrFallbackSVG failed: %v", err)
	}
}
