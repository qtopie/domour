package d2svg

import (
	"context"
	"fmt"
	"html"
	"sort"
	"strings"

	"github.com/qtopie/domour/ark/flow"
	"github.com/qtopie/domour/ark/flow/d2"
)

// CompileOrFallbackSVG tries to render using the external d2 CLI and falls back cleanly
// to BuildFallbackSelfDescribingSVG when d2 is absent or fails on edge deployments.
func CompileOrFallbackSVG(ctx context.Context, d2Text string) (*SVGPackage, error) {
	if pkg, err := CompileSelfDescribingSVG(ctx, d2Text); err == nil {
		return pkg, nil
	}
	return BuildFallbackSelfDescribingSVG(d2Text)
}

// BuildFallbackSelfDescribingSVG renders a pure-Go layered workflow SVG embedding
// canonical node IDs, edge attributes, status CSS classes, and verifiable D2 metadata.
func BuildFallbackSelfDescribingSVG(d2Text string) (*SVGPackage, error) {
	graph, err := d2.Parse(d2Text)
	if err != nil {
		return nil, fmt.Errorf("parse D2 for fallback SVG: %w", err)
	}
	fp := d2.ComputeFingerprint(d2Text)

	const (
		nodeW  = 190
		nodeH  = 64
		colGap = 72
		rowGap = 44
		padX   = 44
		padY   = 40
	)

	layers := computeFallbackLayers(graph)
	type nodeBox struct {
		cx, cy float64
		x, y   int
		w, h   int
	}
	boxes := make(map[string]nodeBox, len(graph.Nodes))

	maxCols := len(layers)
	maxRows := 1
	for _, col := range layers {
		if len(col) > maxRows {
			maxRows = len(col)
		}
	}

	colHeight := maxRows*nodeH + (maxRows-1)*rowGap
	for colIdx, col := range layers {
		usedH := len(col)*nodeH + (len(col)-1)*rowGap
		startY := padY + (colHeight-usedH)/2
		x := padX + colIdx*(nodeW+colGap)
		for rowIdx, id := range col {
			y := startY + rowIdx*(nodeH+rowGap)
			boxes[id] = nodeBox{
				cx: float64(x) + float64(nodeW)/2,
				cy: float64(y) + float64(nodeH)/2,
				x:  x,
				y:  y,
				w:  nodeW,
				h:  nodeH,
			}
		}
	}

	svgW := padX*2 + maxCols*nodeW + max(0, maxCols-1)*colGap
	svgH := padY*2 + colHeight

	var body strings.Builder
	body.WriteString(`  <defs>
    <marker id="flow-arrow" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse">
      <path d="M 0 1 L 10 5 L 0 9 z" fill="#64748b"/>
    </marker>
  </defs>
`)

	edgeCounts := make(map[string]int)
	for _, edge := range graph.Edges {
		if edge == nil {
			continue
		}
		fromBox, okFrom := boxes[edge.From]
		toBox, okTo := boxes[edge.To]
		if !okFrom || !okTo {
			continue
		}
		pairKey := edge.From + "->" + edge.To
		idx := edgeCounts[pairKey]
		edgeCounts[pairKey] = idx + 1

		x1 := fromBox.x + fromBox.w
		y1 := int(fromBox.cy)
		x2 := toBox.x
		y2 := int(toBox.cy)
		var pathD string
		if toBox.x <= fromBox.x {
			// Back-edge arc curved below nodes so feedback loops remain legible.
			x1 = int(fromBox.cx)
			y1 = fromBox.y + fromBox.h
			x2 = int(toBox.cx)
			y2 = toBox.y + toBox.h
			ctrlY := max(y1, y2) + 46
			pathD = fmt.Sprintf("M %d %d C %d %d, %d %d, %d %d", x1, y1, x1, ctrlY, x2, ctrlY, x2, y2)
		} else {
			midX := (x1 + x2) / 2
			pathD = fmt.Sprintf("M %d %d C %d %d, %d %d, %d %d", x1, y1, midX, y1, midX, y2, x2, y2)
		}

		fmt.Fprintf(&body,
			`  <g id="edge__%s__%s__%d" data-edge-from="%s" data-edge-to="%s" data-edge-index="%d" class="d2-edge">
    <path d="%s" fill="none" stroke="#64748b" stroke-width="2" marker-end="url(#flow-arrow)"/>`,
			html.EscapeString(edge.From), html.EscapeString(edge.To), idx,
			html.EscapeString(edge.From), html.EscapeString(edge.To), idx,
			pathD,
		)
		if cond := strings.TrimSpace(edge.Condition); cond != "" {
			lx := (x1 + x2) / 2
			ly := (y1+y2)/2 - 6
			if toBox.x <= fromBox.x {
				ly = max(y1, y2) + 38
			}
			fmt.Fprintf(&body, "\n    <text x=\"%d\" y=\"%d\" text-anchor=\"middle\" font-family=\"sans-serif\" font-size=\"11\" fill=\"#475569\">%s</text>",
				lx, ly, html.EscapeString(truncateSVGLabel(cond, 28)))
		}
		body.WriteString("\n  </g>\n")
	}

	for _, col := range layers {
		for _, id := range col {
			node := graph.Nodes[id]
			b := boxes[id]
			label := node.Label
			if label == "" {
				label = id
			}
			escID := html.EscapeString(id)
			escType := html.EscapeString(string(node.Type))
			escLabel := html.EscapeString(truncateSVGLabel(label, 24))

			fmt.Fprintf(&body, `  <g id="%s" data-node-id="%s" data-node-type="%s" class="d2-node status-pending">`,
				escID, escID, escType)
			if node.Type == flow.NodeTypeGuardrail || strings.EqualFold(node.Shape, "diamond") {
				fmt.Fprintf(&body, `
    <polygon points="%d,%d %d,%d %d,%d %d,%d" fill="#f8fafc" stroke="#94a3b8" stroke-width="1.5"/>`,
					int(b.cx), b.y,
					b.x+b.w, int(b.cy),
					int(b.cx), b.y+b.h,
					b.x, int(b.cy),
				)
			} else {
				rx := 8
				if node.Type == flow.NodeTypeTrigger || strings.EqualFold(node.Shape, "circle") {
					rx = b.h / 2
				}
				fmt.Fprintf(&body, `
    <rect x="%d" y="%d" width="%d" height="%d" rx="%d" ry="%d" fill="#f8fafc" stroke="#94a3b8" stroke-width="1.5"/>`,
					b.x, b.y, b.w, b.h, rx, rx,
				)
			}
			fmt.Fprintf(&body, `
    <text x="%d" y="%d" text-anchor="middle" dominant-baseline="central" font-family="sans-serif" font-size="13" fill="#0f172a">%s</text>
  </g>
`, int(b.cx), int(b.cy), escLabel)
		}
	}

	svgContent := fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d">%s
%s</svg>`, svgW, svgH, buildMetadataAndStyleBlock(fp, d2Text), body.String())

	return &SVGPackage{
		D2Source:    d2Text,
		Fingerprint: fp,
		SVGContent:  svgContent,
	}, nil
}

func computeFallbackLayers(g *flow.Graph) [][]string {
	inDegree := make(map[string]int, len(g.Nodes))
	adj := make(map[string][]string, len(g.Nodes))
	for id := range g.Nodes {
		inDegree[id] = 0
	}
	for _, edge := range g.Edges {
		if edge == nil {
			continue
		}
		inDegree[edge.To]++
		adj[edge.From] = append(adj[edge.From], edge.To)
	}

	var roots []string
	for _, id := range g.NodeOrder {
		if g.Nodes[id] != nil && inDegree[id] == 0 {
			roots = append(roots, id)
		}
	}
	if len(roots) == 0 {
		for id, n := range g.Nodes {
			if n != nil && n.Type == flow.NodeTypeTrigger {
				roots = append(roots, id)
			}
		}
		sort.Strings(roots)
	}
	if len(roots) == 0 && len(g.NodeOrder) > 0 {
		roots = []string{g.NodeOrder[0]}
	}
	if len(roots) == 0 {
		for id := range g.Nodes {
			roots = append(roots, id)
		}
		sort.Strings(roots)
		if len(roots) > 1 {
			roots = roots[:1]
		}
	}

	depth := make(map[string]int, len(g.Nodes))
	queue := make([]string, 0, len(g.Nodes))
	for _, r := range roots {
		if _, ok := depth[r]; !ok {
			depth[r] = 0
			queue = append(queue, r)
		}
	}
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		for _, next := range adj[curr] {
			if _, seen := depth[next]; !seen {
				depth[next] = depth[curr] + 1
				queue = append(queue, next)
			}
		}
	}

	maxDepth := 0
	for _, d := range depth {
		if d > maxDepth {
			maxDepth = d
		}
	}
	for _, id := range g.NodeOrder {
		if g.Nodes[id] != nil {
			if _, ok := depth[id]; !ok {
				depth[id] = maxDepth
			}
		}
	}
	for id := range g.Nodes {
		if _, ok := depth[id]; !ok {
			depth[id] = maxDepth
		}
	}

	cols := make([][]string, maxDepth+1)
	seen := make(map[string]bool, len(g.Nodes))
	for _, id := range g.NodeOrder {
		if !seen[id] && g.Nodes[id] != nil {
			seen[id] = true
			d := depth[id]
			cols[d] = append(cols[d], id)
		}
	}
	var extra []string
	for id := range g.Nodes {
		if !seen[id] {
			extra = append(extra, id)
		}
	}
	sort.Strings(extra)
	for _, id := range extra {
		d := depth[id]
		cols[d] = append(cols[d], id)
	}

	var nonEmpty [][]string
	for _, col := range cols {
		if len(col) > 0 {
			nonEmpty = append(nonEmpty, col)
		}
	}
	return nonEmpty
}

func truncateSVGLabel(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	if maxRunes <= 3 {
		return string(r[:maxRunes])
	}
	return string(r[:maxRunes-3]) + "..."
}
