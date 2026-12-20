package d2svg

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"os/exec"
	"regexp"
	"strings"

	"github.com/qtopie/domour/ark/flow"
	"github.com/qtopie/domour/ark/flow/d2"
)

var d2Binary = "d2"

var (
	reFingerprint = regexp.MustCompile(`<workflow:fingerprint>([^<]+)</workflow:fingerprint>`)
	reD2Source    = regexp.MustCompile(`(?s)<workflow:d2-source>(?:<!\[CDATA\[)?(.*?)(?:\]\]>)?</workflow:d2-source>`)
	reSvgTag      = regexp.MustCompile(`(?i)(<svg[^>]*>)`)
	reGClass      = regexp.MustCompile(`<g class="([^"]+)">`)
	reValidID     = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	reD2EdgeClass = regexp.MustCompile(`^\(([a-zA-Z0-9_-]+)\s+-(?:>|&gt;)\s+([a-zA-Z0-9_-]+)\)\[(\d+)\]$`)
)

// SVGPackage bundles D2 source, integrity fingerprint, self-describing SVG, and optional live state.
type SVGPackage struct {
	D2Source    string              `json:"d2_source"`
	Fingerprint string              `json:"fingerprint"`
	SVGContent  string              `json:"svg_content"`
	State       *flow.WorkflowState `json:"state,omitempty"`
}

// SelfDescribingSVGPackage is an alias for SVGPackage.
type SelfDescribingSVGPackage = SVGPackage

func injectCanonicalIDs(svg string) string {
	return reGClass.ReplaceAllStringFunc(svg, func(m string) string {
		sub := reGClass.FindStringSubmatch(m)
		if len(sub) < 2 {
			return m
		}
		for _, c := range strings.Fields(sub[1]) {
			dec, err := base64.StdEncoding.DecodeString(c)
			if err != nil || len(dec) == 0 {
				continue
			}
			id := string(dec)
			if reValidID.MatchString(id) {
				return fmt.Sprintf(`<g id="%s" data-node-id="%s" class="%s">`, id, id, sub[1])
			}
			if em := reD2EdgeClass.FindStringSubmatch(id); em != nil {
				return fmt.Sprintf(`<g id="edge__%s__%s__%s" data-edge-from="%s" data-edge-to="%s" data-edge-index="%s" class="%s">`,
					em[1], em[2], em[3], em[1], em[2], em[3], sub[1])
			}
			if strings.Contains(id, ".") {
				parts := strings.Split(id, ".")
				if len(parts) == 2 && reValidID.MatchString(parts[0]) && reValidID.MatchString(parts[1]) {
					return fmt.Sprintf(`<g id="%s" data-parent-node-id="%s" class="%s">`, strings.ReplaceAll(id, ".", "__"), parts[0], sub[1])
				}
			}
		}
		return m
	})
}

// CompileSelfDescribingSVG invokes the d2 CLI to render SVG and embeds workflow metadata,
// canonical node IDs, SHA-256 fingerprint, and status CSS classes.
func CompileSelfDescribingSVG(ctx context.Context, d2Text string) (*SVGPackage, error) {
	fp := d2.ComputeFingerprint(d2Text)

	bin := d2Binary
	if p, err := exec.LookPath(bin); err == nil {
		bin = p
	} else if p, err := exec.LookPath("/usr/local/bin/d2"); err == nil {
		bin = p
	}

	cmd := exec.CommandContext(ctx, bin, "--theme", "0", "--pad", "20", "-", "-")
	cmd.Stdin = strings.NewReader(d2Text)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("d2 compile failed: %w, stderr: %s", err, stderr.String())
	}

	rawSVG := stdout.String()
	if !strings.Contains(rawSVG, "<svg") {
		return nil, fmt.Errorf("d2 returned invalid SVG content")
	}

	rawSVG = injectCanonicalIDs(rawSVG)
	metadataBlock := buildMetadataAndStyleBlock(fp, d2Text)

	loc := reSvgTag.FindStringIndex(rawSVG)
	if loc == nil {
		return nil, fmt.Errorf("missing root <svg> tag")
	}

	return &SVGPackage{
		D2Source:    d2Text,
		Fingerprint: fp,
		SVGContent:  rawSVG[:loc[1]] + metadataBlock + rawSVG[loc[1]:],
	}, nil
}

func buildMetadataAndStyleBlock(fp, d2Text string) string {
	return fmt.Sprintf(`
  <metadata>
    <workflow:package xmlns:workflow="https://domourflow.dev/schema/workflow/v1">
      <workflow:version>1.0</workflow:version>
      <workflow:fingerprint>%s</workflow:fingerprint>
      <workflow:d2-source><![CDATA[%s]]></workflow:d2-source>
    </workflow:package>
  </metadata>
  <style type="text/css"><![CDATA[
    @keyframes pulseGlow {
      0%% { filter: drop-shadow(0 0 3px #2563eb); opacity: 0.95; }
      50%% { filter: drop-shadow(0 0 12px #3b82f6); opacity: 1; }
      100%% { filter: drop-shadow(0 0 3px #2563eb); opacity: 0.95; }
    }
    @keyframes breatheAmber {
      0%% { filter: drop-shadow(0 0 3px #d97706); }
      50%% { filter: drop-shadow(0 0 10px #f59e0b); }
      100%% { filter: drop-shadow(0 0 3px #d97706); }
    }
    .status-running { animation: pulseGlow 1.8s infinite ease-in-out; }
    .status-running rect, .status-running circle, .status-running polygon, .status-running path {
      stroke: #2563eb !important; stroke-width: 3.5px !important; fill: #eff6ff !important;
    }
    .status-running text { fill: #1e3a8a !important; font-weight: bold !important; }
    .status-succeeded rect, .status-succeeded circle, .status-succeeded polygon, .status-succeeded path {
      stroke: #16a34a !important; stroke-width: 2.5px !important; fill: #f0fdf4 !important;
    }
    .status-succeeded text { fill: #14532d !important; }
    .status-waiting_approval { animation: breatheAmber 2s infinite ease-in-out; }
    .status-waiting_approval rect, .status-waiting_approval circle, .status-waiting_approval polygon, .status-waiting_approval path {
      stroke: #d97706 !important; stroke-width: 3px !important; fill: #fffbeb !important;
    }
    .status-waiting_approval text { fill: #78350f !important; font-weight: bold !important; }
    .status-failed rect, .status-failed circle, .status-failed polygon, .status-failed path {
      stroke: #dc2626 !important; stroke-width: 3px !important; fill: #fef2f2 !important;
    }
    .status-failed text { fill: #7f1d1d !important; font-weight: bold !important; }
    .status-pending, .status-skipped { opacity: 0.7 !important; }
    .status-pending rect, .status-pending circle, .status-pending polygon, .status-pending path,
    .status-skipped rect, .status-skipped circle, .status-skipped polygon, .status-skipped path {
      stroke: #94a3b8 !important; stroke-width: 1.5px !important; stroke-dasharray: 5 4 !important; fill: #f8fafc !important;
    }
    .status-pending text, .status-skipped text { fill: #64748b !important; }
    .edge-taken path, .edge-taken line { stroke: #16a34a !important; stroke-width: 3px !important; }
    .edge-skipped { opacity: 0.45 !important; }
    .edge-skipped path, .edge-skipped line { stroke: #94a3b8 !important; stroke-dasharray: 5 4 !important; }
  ]]></style>`, fp, d2Text)
}

// ExtractD2FromSVG extracts and verifies the embedded D2 source and fingerprint from SVG content.
func ExtractD2FromSVG(svgContent string) (d2Source string, fingerprint string, err error) {
	if !strings.Contains(svgContent, "workflow:package") && !strings.Contains(svgContent, "workflow:d2-source") {
		return "", "", flow.ErrNotSelfDescribing
	}

	fpMatch := reFingerprint.FindStringSubmatch(svgContent)
	if fpMatch == nil {
		return "", "", fmt.Errorf("corrupted self-describing metadata: missing fingerprint")
	}
	extractedFP := strings.TrimSpace(fpMatch[1])

	d2Match := reD2Source.FindStringSubmatch(svgContent)
	if d2Match == nil {
		return "", "", fmt.Errorf("corrupted self-describing metadata: missing d2-source")
	}
	extractedD2 := d2Match[1]

	calculatedFP := d2.ComputeFingerprint(extractedD2)
	if extractedFP != calculatedFP {
		return "", "", fmt.Errorf("fingerprint mismatch: expected %s, got %s", extractedFP, calculatedFP)
	}
	return extractedD2, extractedFP, nil
}

// ExtractWorkflowFromSVG is an alias for ExtractD2FromSVG.
func ExtractWorkflowFromSVG(svgContent string) (d2Source string, fingerprint string, err error) {
	return ExtractD2FromSVG(svgContent)
}
