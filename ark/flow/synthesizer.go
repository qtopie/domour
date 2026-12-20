package flow

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"sort"
	"strings"
	"time"

	"github.com/qtopie/domour/ark/schema"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const (
	submitGraphToolName   = "submit_workflow_graph"
	defaultPlanMaxRetries = 2
)

// PlanRenderer serializes a compiled workflow graph into D2 text.
type PlanRenderer func(g *Graph) (string, error)

// PlanFingerprintFunc computes an integrity digest for D2 workflow text.
type PlanFingerprintFunc func(d2Source string) string

// PlanSVGCompiler compiles D2 workflow text into self-describing SVG output.
type PlanSVGCompiler func(ctx context.Context, d2Source string) (string, error)

// SynthesizerOption configures a Synthesizer.
type SynthesizerOption func(*Synthesizer)

// WithPlanPolicy overrides the default safety and validation policy.
func WithPlanPolicy(policy PlanPolicy) SynthesizerOption {
	return func(s *Synthesizer) {
		s.policy = policy
	}
}

// WithPlanMaxRetries sets the maximum self-repair attempts after an invalid candidate plan.
func WithPlanMaxRetries(maxRetries int) SynthesizerOption {
	return func(s *Synthesizer) {
		if maxRetries >= 0 {
			s.maxRetries = maxRetries
		}
	}
}

// WithPlanRenderer injects a graph-to-D2 renderer (such as d2.Render) without coupling packages.
func WithPlanRenderer(renderer PlanRenderer) SynthesizerOption {
	return func(s *Synthesizer) {
		s.renderer = renderer
	}
}

// WithPlanFingerprint injects a D2 fingerprint function (such as d2.ComputeFingerprint).
func WithPlanFingerprint(fp PlanFingerprintFunc) SynthesizerOption {
	return func(s *Synthesizer) {
		s.fingerprint = fp
	}
}

// WithPlanSVGCompiler injects an optional D2-to-SVG compiler (such as a wrapper around d2svg.CompileSelfDescribingSVG).
func WithPlanSVGCompiler(compiler PlanSVGCompiler) SynthesizerOption {
	return func(s *Synthesizer) {
		s.svgCompiler = compiler
	}
}

type planOptions struct {
	vars    map[string]string
	context string
	model   string
}

// PlanOption customizes a single Synthesizer.Plan invocation.
type PlanOption func(*planOptions)

// WithPlanVars injects initial graph variables merged into the synthesized graph.
func WithPlanVars(vars map[string]string) PlanOption {
	return func(o *planOptions) {
		if len(vars) == 0 {
			return
		}
		if o.vars == nil {
			o.vars = make(map[string]string, len(vars))
		}
		maps.Copy(o.vars, vars)
	}
}

// WithPlanContext supplies extra domain instructions or constraints for this planning request.
func WithPlanContext(extraContext string) PlanOption {
	return func(o *planOptions) {
		o.context = strings.TrimSpace(extraContext)
	}
}

// WithPlanModel overrides the LLM model name for this planning request.
func WithPlanModel(model string) PlanOption {
	return func(o *planOptions) {
		o.model = strings.TrimSpace(model)
	}
}

// PlanResult holds the validated, policy-enforced workflow graph and rendered artifacts.
type PlanResult struct {
	Graph              *Graph   `json:"graph"`
	D2Source           string   `json:"d2_source,omitempty"`
	Fingerprint        string   `json:"fingerprint,omitempty"`
	SVGContent         string   `json:"svg_content,omitempty"`
	InjectedGuardrails []string `json:"injected_guardrails,omitempty"`
	Attempts           int      `json:"attempts"`
	RepairErrors       []string `json:"repair_errors,omitempty"`
}

// ToRunMeta converts the compiled PlanResult into a WorkflowRunMeta ready for WorkflowStore + Engine.Execute.
func (r *PlanResult) ToRunMeta(runID, workflowID, name string) *WorkflowRunMeta {
	if r == nil {
		return nil
	}
	now := time.Now().UTC()
	return &WorkflowRunMeta{
		ID:          runID,
		WorkflowID:  workflowID,
		Name:        name,
		Status:      StatusPending,
		Graph:       cloneGraph(r.Graph),
		D2Source:    r.D2Source,
		Fingerprint: r.Fingerprint,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
}

// Synthesizer uses a ChatModel and a fail-closed Action catalog to synthesize, validate,
// policy-enforce, and self-repair executable workflow graphs from natural language goals.
type Synthesizer struct {
	model       schema.ChatModel
	catalog     []ActionDescriptor
	policy      PlanPolicy
	maxRetries  int
	renderer    PlanRenderer
	fingerprint PlanFingerprintFunc
	svgCompiler PlanSVGCompiler
}

// NewSynthesizer constructs a Synthesizer using an explicit ActionDescriptor slice.
// Only entries with AllowDynamic == true are exposed and allowed during planning.
func NewSynthesizer(model schema.ChatModel, catalog []ActionDescriptor, opts ...SynthesizerOption) *Synthesizer {
	s := &Synthesizer{
		model:      model,
		catalog:    filterDynamicCatalog(catalog),
		policy:     DefaultPlanPolicy(),
		maxRetries: defaultPlanMaxRetries,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// NewSynthesizerFromRegistry constructs a Synthesizer seeded from reg.DynamicCatalog().
func NewSynthesizerFromRegistry(model schema.ChatModel, reg *ActionRegistry, opts ...SynthesizerOption) *Synthesizer {
	var catalog []ActionDescriptor
	if reg != nil {
		catalog = reg.DynamicCatalog()
	}
	return NewSynthesizer(model, catalog, opts...)
}

type graphDTO struct {
	Vars  map[string]string `json:"vars,omitempty"`
	Nodes []nodeDTO         `json:"nodes"`
	Edges []edgeDTO         `json:"edges"`
}

type nodeDTO struct {
	ID         string            `json:"id"`
	Label      string            `json:"label,omitempty"`
	Type       string            `json:"type,omitempty"`
	Shape      string            `json:"shape,omitempty"`
	Action     string            `json:"action,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

type edgeDTO struct {
	From      string `json:"from"`
	To        string `json:"to"`
	Condition string `json:"condition,omitempty"`
	Priority  int    `json:"priority,omitempty"`
}

// Plan synthesizes a validated and policy-enforced workflow plan from goal.
func (s *Synthesizer) Plan(ctx context.Context, goal string, opts ...PlanOption) (*PlanResult, error) {
	if s == nil || s.model == nil {
		return nil, fmt.Errorf("workflow synthesizer requires a non-nil ChatModel")
	}
	trimmedGoal := strings.TrimSpace(goal)
	if trimmedGoal == "" {
		return nil, fmt.Errorf("workflow planning goal cannot be empty")
	}

	var cfg planOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	tracer := otel.Tracer(flowTracerName)
	spanCtx, span := tracer.Start(ctx, "domour.flow.plan")
	defer span.End()

	byName := make(map[string]ActionDescriptor, len(s.catalog))
	for _, desc := range s.catalog {
		byName[desc.Name] = desc
	}

	tool := buildSubmitGraphTool()
	msgs := []*schema.Message{
		schema.SystemMessage(buildPlannerSystemPrompt(s.catalog, s.policy)),
		schema.UserMessage(buildPlannerUserPrompt(trimmedGoal, cfg)),
	}

	maxAttempts := 1 + s.maxRetries
	var repairErrors []string

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := spanCtx.Err(); err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
			return nil, err
		}

		callOpts := []schema.Option{
			schema.WithTools([]*schema.ToolInfo{tool}),
		}
		if cfg.model != "" {
			callOpts = append(callOpts, schema.WithModel(cfg.model))
		}

		resp, genErr := s.model.Generate(spanCtx, msgs, callOpts...)
		if genErr != nil {
			span.RecordError(genErr)
			span.SetStatus(codes.Error, genErr.Error())
			return nil, fmt.Errorf("planner model generate failed on attempt %d: %w", attempt, genErr)
		}

		dto, callID, parseErr := extractGraphDTO(resp)
		if parseErr != nil {
			errMsg := parseErr.Error()
			repairErrors = append(repairErrors, errMsg)
			slog.WarnContext(spanCtx, "Workflow plan candidate parse failed", "attempt", attempt, "error", errMsg)
			if attempt < maxAttempts {
				msgs = appendRepairTurn(msgs, resp, callID, errMsg)
				continue
			}
			finalErr := fmt.Errorf("workflow synthesis failed after %d attempt(s): %w", attempt, parseErr)
			span.RecordError(finalErr)
			span.SetStatus(codes.Error, finalErr.Error())
			return nil, finalErr
		}

		graph, convErr := dtoToGraph(dto, byName, cfg.vars)
		if convErr != nil {
			errMsg := convErr.Error()
			repairErrors = append(repairErrors, errMsg)
			slog.WarnContext(spanCtx, "Workflow plan candidate conversion failed", "attempt", attempt, "error", errMsg)
			if attempt < maxAttempts {
				msgs = appendRepairTurn(msgs, resp, callID, errMsg)
				continue
			}
			finalErr := fmt.Errorf("workflow synthesis failed after %d attempt(s): %w", attempt, convErr)
			span.RecordError(finalErr)
			span.SetStatus(codes.Error, finalErr.Error())
			return nil, finalErr
		}

		enforced, report, policyErr := ValidateAndEnforcePolicy(graph, s.catalog, s.policy)
		if policyErr != nil {
			errMsg := policyErr.Error()
			repairErrors = append(repairErrors, errMsg)
			slog.WarnContext(spanCtx, "Workflow plan candidate rejected by policy", "attempt", attempt, "error", errMsg)
			if attempt < maxAttempts {
				msgs = appendRepairTurn(msgs, resp, callID, errMsg)
				continue
			}
			finalErr := fmt.Errorf("workflow synthesis failed after %d attempt(s): %w", attempt, policyErr)
			span.RecordError(finalErr)
			span.SetStatus(codes.Error, finalErr.Error())
			return nil, finalErr
		}

		var d2Source string
		if s.renderer != nil {
			rendered, renderErr := s.renderer(enforced)
			if renderErr != nil {
				errMsg := renderErr.Error()
				repairErrors = append(repairErrors, errMsg)
				slog.WarnContext(spanCtx, "Workflow plan D2 render failed", "attempt", attempt, "error", errMsg)
				if attempt < maxAttempts {
					msgs = appendRepairTurn(msgs, resp, callID, errMsg)
					continue
				}
				finalErr := fmt.Errorf("workflow synthesis render failed after %d attempt(s): %w", attempt, renderErr)
				span.RecordError(finalErr)
				span.SetStatus(codes.Error, finalErr.Error())
				return nil, finalErr
			}
			d2Source = rendered
		}

		var fp string
		if s.fingerprint != nil && d2Source != "" {
			fp = s.fingerprint(d2Source)
		}

		var svgContent string
		if s.svgCompiler != nil && d2Source != "" {
			compiledSVG, svgErr := s.svgCompiler(spanCtx, d2Source)
			if svgErr != nil {
				errMsg := svgErr.Error()
				repairErrors = append(repairErrors, errMsg)
				slog.WarnContext(spanCtx, "Workflow plan SVG compilation failed", "attempt", attempt, "error", errMsg)
				if attempt < maxAttempts {
					msgs = appendRepairTurn(msgs, resp, callID, errMsg)
					continue
				}
				finalErr := fmt.Errorf("workflow synthesis SVG compile failed after %d attempt(s): %w", attempt, svgErr)
				span.RecordError(finalErr)
				span.SetStatus(codes.Error, finalErr.Error())
				return nil, finalErr
			}
			svgContent = compiledSVG
		}

		var injected []string
		if report != nil && len(report.InjectedGuardrails) > 0 {
			injected = append([]string(nil), report.InjectedGuardrails...)
		}

		span.SetAttributes(
			attribute.Int("flow.plan.attempts", attempt),
			attribute.Int("flow.plan.node_count", len(enforced.Nodes)),
			attribute.Int("flow.plan.edge_count", len(enforced.Edges)),
			attribute.Int("flow.plan.injected_guardrails", len(injected)),
		)
		slog.InfoContext(spanCtx, "Workflow plan synthesized",
			"attempts", attempt,
			"nodes", len(enforced.Nodes),
			"edges", len(enforced.Edges),
			"injected_guardrails", len(injected),
		)

		return &PlanResult{
			Graph:              enforced,
			D2Source:           d2Source,
			Fingerprint:        fp,
			SVGContent:         svgContent,
			InjectedGuardrails: injected,
			Attempts:           attempt,
			RepairErrors:       repairErrors,
		}, nil
	}

	return nil, fmt.Errorf("workflow synthesis exceeded max attempts (%d)", maxAttempts)
}

func filterDynamicCatalog(catalog []ActionDescriptor) []ActionDescriptor {
	seen := make(map[string]ActionDescriptor)
	for _, desc := range catalog {
		if !desc.AllowDynamic {
			continue
		}
		name := strings.TrimSpace(desc.Name)
		if name == "" {
			continue
		}
		desc.Name = name
		seen[name] = cloneActionDescriptor(desc)
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]ActionDescriptor, 0, len(names))
	for _, name := range names {
		out = append(out, seen[name])
	}
	return out
}

func buildSubmitGraphTool() *schema.ToolInfo {
	rawSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"vars": map[string]any{
				"type":        "object",
				"description": "Optional graph-level string variables.",
			},
			"nodes": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id":     map[string]any{"type": "string", "description": "Alphanumeric, '_' or '-' node identifier."},
						"label":  map[string]any{"type": "string", "description": "Human-readable node title."},
						"type":   map[string]any{"type": "string", "enum": []string{"trigger", "step", "agent", "guardrail", "pipeline"}},
						"shape":  map[string]any{"type": "string"},
						"action": map[string]any{"type": "string", "description": "Must match an allowed catalog action name for non-trigger/non-guardrail nodes."},
						"attributes": map[string]any{
							"type":        "object",
							"description": "String key-value node attributes (e.g. prompt, cmd, url).",
						},
					},
					"required": []string{"id"},
				},
			},
			"edges": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"from":      map[string]any{"type": "string"},
						"to":        map[string]any{"type": "string"},
						"condition": map[string]any{"type": "string", "description": "Optional condition like outputs.ok == true, default, or outputs.approved == true."},
						"priority":  map[string]any{"type": "integer"},
					},
					"required": []string{"from", "to"},
				},
			},
		},
		"required": []string{"nodes", "edges"},
	}
	return &schema.ToolInfo{
		Name:        submitGraphToolName,
		Desc:        "Submit a complete validated workflow DAG/graph definition for compilation and execution.",
		ParamsOneOf: schema.NewParamsOneOfByJSONSchema(rawSchema),
	}
}

func buildPlannerSystemPrompt(catalog []ActionDescriptor, policy PlanPolicy) string {
	var b strings.Builder
	b.WriteString("You are a workflow architect. Design a declarative executable workflow graph for the user's goal.\n")
	b.WriteString("Prefer calling tool `" + submitGraphToolName + "` with the workflow JSON. If tool calling is unavailable, reply with a single JSON object matching the exact same schema.\n\n")

	b.WriteString("## Graph Rules\n")
	b.WriteString("- Node IDs must match `^[a-zA-Z0-9_-]+$` (no spaces or dots).\n")
	b.WriteString("- Start with a `trigger` node (`id: start`, `type: trigger`) and connect every node reachably from the entry.\n")
	b.WriteString(fmt.Sprintf("- Max nodes: %d, max edges: %d.\n", maxOrDefault(policy.MaxNodes, defaultPlanMaxNodes), maxOrDefault(policy.MaxEdges, defaultPlanMaxEdges)))
	b.WriteString("- Edge conditions support expressions like `outputs.ok == true`, `outputs.score >= 80 && vars.env == 'prod'`, `outputs.approved == true`, `default`, or empty for unconditional transition.\n\n")

	b.WriteString("## Allowed Dynamic Actions\n")
	if len(catalog) == 0 {
		b.WriteString("(none registered — only `trigger` and `guardrail` nodes are permitted)\n")
	} else {
		for _, desc := range catalog {
			nt := desc.NodeType
			if nt == "" {
				nt = NodeTypeDefault
			}
			risk := desc.RiskLevel
			if risk == "" {
				risk = RiskLow
			}
			fmt.Fprintf(&b, "- action=%q type=%q risk=%s require_approval=%v", desc.Name, nt, risk, desc.RequireApproval)
			if desc.Description != "" {
				fmt.Fprintf(&b, " desc=%q", desc.Description)
			}
			if len(desc.OutputKeys) > 0 {
				fmt.Fprintf(&b, " outputs=[%s]", strings.Join(desc.OutputKeys, ", "))
			}
			if len(desc.Attributes) > 0 {
				keys := make([]string, 0, len(desc.Attributes))
				for k := range desc.Attributes {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				pairs := make([]string, 0, len(keys))
				for _, k := range keys {
					pairs = append(pairs, fmt.Sprintf("%s=%q", k, desc.Attributes[k]))
				}
				fmt.Fprintf(&b, " default_attrs={%s}", strings.Join(pairs, ", "))
			}
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func buildPlannerUserPrompt(goal string, cfg planOptions) string {
	var b strings.Builder
	b.WriteString("Goal:\n")
	b.WriteString(goal)
	if cfg.context != "" {
		b.WriteString("\n\nAdditional Context:\n")
		b.WriteString(cfg.context)
	}
	if len(cfg.vars) > 0 {
		b.WriteString("\n\nPreset Variables:\n")
		keys := make([]string, 0, len(cfg.vars))
		for k := range cfg.vars {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "- %s = %q\n", k, cfg.vars[k])
		}
	}
	return b.String()
}

func maxOrDefault(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}

func extractGraphDTO(resp *schema.Message) (*graphDTO, string, error) {
	if resp == nil {
		return nil, "", fmt.Errorf("planner model returned nil response")
	}

	var matchedCall *schema.ToolCall
	for i := range resp.ToolCalls {
		tc := &resp.ToolCalls[i]
		if tc.Function.Name == submitGraphToolName || matchedCall == nil {
			matchedCall = tc
			if tc.Function.Name == submitGraphToolName {
				break
			}
		}
	}

	if matchedCall != nil {
		var dto graphDTO
		rawArgs := strings.TrimSpace(matchedCall.Function.Arguments)
		if rawArgs == "" {
			return nil, matchedCall.ID, fmt.Errorf("tool %q returned empty arguments", matchedCall.Function.Name)
		}
		if err := json.Unmarshal([]byte(rawArgs), &dto); err != nil {
			return nil, matchedCall.ID, fmt.Errorf("invalid JSON in tool %q arguments: %w", matchedCall.Function.Name, err)
		}
		return &dto, matchedCall.ID, nil
	}

	jsonPayload, err := extractJSONObject(resp.Content)
	if err != nil {
		return nil, "", err
	}
	var dto graphDTO
	if err := json.Unmarshal([]byte(jsonPayload), &dto); err != nil {
		return nil, "", fmt.Errorf("invalid workflow JSON payload: %w", err)
	}
	return &dto, "", nil
}

func extractJSONObject(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("planner model returned empty content without tool call")
	}

	if startFence := strings.Index(s, "```"); startFence != -1 {
		after := s[startFence+3:]
		if nl := strings.IndexByte(after, '\n'); nl != -1 {
			after = after[nl+1:]
		}
		if endFence := strings.Index(after, "```"); endFence != -1 {
			candidate := strings.TrimSpace(after[:endFence])
			if strings.HasPrefix(candidate, "{") {
				return candidate, nil
			}
		}
	}

	firstBrace := strings.IndexByte(s, '{')
	lastBrace := strings.LastIndexByte(s, '}')
	if firstBrace >= 0 && lastBrace > firstBrace {
		return strings.TrimSpace(s[firstBrace : lastBrace+1]), nil
	}

	return "", fmt.Errorf("no workflow JSON object found in planner response")
}

func dtoToGraph(dto *graphDTO, catalog map[string]ActionDescriptor, extraVars map[string]string) (*Graph, error) {
	if dto == nil || len(dto.Nodes) == 0 {
		return nil, fmt.Errorf("%w: synthesized plan contains no nodes", ErrInvalidGraph)
	}

	g := NewGraph()
	for k, v := range dto.Vars {
		g.SetVar(k, v)
	}
	for k, v := range extraVars {
		if existing, exists := g.Vars[k]; !exists || existing == "" {
			g.SetVar(k, v)
		}
	}

	for _, nd := range dto.Nodes {
		id := strings.TrimSpace(nd.ID)
		if id == "" {
			return nil, fmt.Errorf("%w: node id cannot be empty", ErrInvalidGraph)
		}
		if _, dup := g.Nodes[id]; dup {
			return nil, fmt.Errorf("%w: duplicate node id %q", ErrInvalidGraph, id)
		}

		attrs := make(map[string]string, len(nd.Attributes)+1)
		maps.Copy(attrs, nd.Attributes)
		if act := strings.TrimSpace(nd.Action); act != "" {
			attrs["action"] = act
		}

		nodeType := NodeType(strings.ToLower(strings.TrimSpace(nd.Type)))
		actionKey := strings.TrimSpace(attrs["action"])
		if desc, ok := catalog[actionKey]; ok {
			for k, v := range desc.Attributes {
				if _, set := attrs[k]; !set {
					attrs[k] = v
				}
			}
			if nodeType == "" && desc.NodeType != "" {
				nodeType = desc.NodeType
			}
		}
		if nodeType == "" {
			nodeType = NodeTypeDefault
		}

		g.AddNode(&Node{
			ID:         id,
			Label:      nd.Label,
			Type:       nodeType,
			Shape:      nd.Shape,
			Attributes: attrs,
		})
	}

	for _, ed := range dto.Edges {
		g.AddEdge(&Edge{
			From:      strings.TrimSpace(ed.From),
			To:        strings.TrimSpace(ed.To),
			Condition: strings.TrimSpace(ed.Condition),
			Priority:  ed.Priority,
		})
	}

	return g, nil
}

func appendRepairTurn(msgs []*schema.Message, resp *schema.Message, toolCallID, errMsg string) []*schema.Message {
	repairPrompt := fmt.Sprintf("Validation failed: %s\nFix the workflow graph and resubmit a complete valid plan.", errMsg)
	if resp != nil {
		msgs = append(msgs, resp)
	}
	if toolCallID != "" {
		tm := schema.ToolMessage(repairPrompt, toolCallID)
		tm.ToolName = submitGraphToolName
		return append(msgs, tm)
	}
	return append(msgs, schema.UserMessage(repairPrompt))
}
