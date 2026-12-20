package flow

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/qtopie/domour/ark/schema"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	defaultMaxSteps       = 100
	defaultMaxConcurrency = 4
	defaultMaxReplans     = 5
	flowTracerName        = "github.com/qtopie/domour/ark/flow"
)

// GraphParser parses a textual workflow DSL (such as D2) into a Graph.
type GraphParser func(source string) (*Graph, error)

// EngineOption configures an Engine instance.
type EngineOption func(*Engine)

// WithMaxSteps caps the maximum node executions per Execute/Resume call to guard bounded cycles.
func WithMaxSteps(maxSteps int) EngineOption {
	return func(e *Engine) {
		if maxSteps > 0 {
			e.maxSteps = maxSteps
		}
	}
}

// WithGraphParser registers a parser (e.g. d2.Parse) for WorkflowRunMeta with D2Source.
func WithGraphParser(parser GraphParser) EngineOption {
	return func(e *Engine) {
		e.graphParser = parser
	}
}

// WithChatModel sets the default schema.ChatModel available to agent nodes.
func WithChatModel(m schema.ChatModel) EngineOption {
	return func(e *Engine) {
		e.chatModel = m
	}
}

// WithAgentRunner sets the default AgentRunner available to agent nodes.
func WithAgentRunner(r AgentRunner) EngineOption {
	return func(e *Engine) {
		e.agentRunner = r
	}
}

// WithPipelineTrigger sets the PipelineTrigger used by pipeline nodes.
func WithPipelineTrigger(t PipelineTrigger) EngineOption {
	return func(e *Engine) {
		e.trigger = t
	}
}

// WithMaxConcurrency sets the maximum number of parallel nodes executed within a single Wave.
// Setting n == 1 forces strict sequential execution; default is 4.
func WithMaxConcurrency(n int) EngineOption {
	return func(e *Engine) {
		if n > 0 {
			e.maxConcurrency = n
		}
	}
}

// WithMaxReplans caps mid-flight GraphPatch operations within a single Execute/Resume call (default 5).
func WithMaxReplans(n int) EngineOption {
	return func(e *Engine) {
		if n >= 0 {
			e.maxReplans = n
		}
	}
}

// WithPatchPolicy sets the safety policy enforced on GraphPatch operations.
func WithPatchPolicy(policy PlanPolicy) EngineOption {
	return func(e *Engine) {
		p := policy
		e.patchPolicy = &p
	}
}

// WithGraphRenderer registers a PlanRenderer (such as d2.Render) used to sync D2Source on PatchGraph.
func WithGraphRenderer(renderer PlanRenderer) EngineOption {
	return func(e *Engine) {
		e.graphRenderer = renderer
	}
}

// WithGraphFingerprint registers a PlanFingerprintFunc used to recompute Fingerprint on PatchGraph.
func WithGraphFingerprint(fp PlanFingerprintFunc) EngineOption {
	return func(e *Engine) {
		e.graphFingerprint = fp
	}
}

// Engine executes declarative and Code-First workflow graphs with per-run concurrency,
// conditional routing, bounded cycles, suspension/approval, live patching, and OTel observability.
type Engine struct {
	store            WorkflowStore
	actionRegistry   *ActionRegistry
	emitter          *EventEmitter
	maxSteps         int
	maxConcurrency   int
	maxReplans       int
	patchPolicy      *PlanPolicy
	graphParser      GraphParser
	graphRenderer    PlanRenderer
	graphFingerprint PlanFingerprintFunc

	mu          sync.RWMutex
	chatModel   schema.ChatModel
	agentRunner AgentRunner
	trigger     PipelineTrigger
	conditions  map[string]ConditionFunc

	runLocks sync.Map // runID -> *sync.Mutex
}

// NewEngine constructs a workflow Engine backed by store.
func NewEngine(store WorkflowStore, opts ...EngineOption) *Engine {
	if store == nil {
		store = NewMemoryStore()
	}
	e := &Engine{
		store:          store,
		actionRegistry: NewActionRegistry(),
		emitter:        NewEventEmitter(),
		maxSteps:       defaultMaxSteps,
		maxConcurrency: defaultMaxConcurrency,
		maxReplans:     defaultMaxReplans,
		conditions:     make(map[string]ConditionFunc),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(e)
		}
	}
	return e
}

// EventEmitter returns the engine's event emitter.
func (e *Engine) EventEmitter() *EventEmitter {
	return e.emitter
}

// Subscribe subscribes to live WorkflowEvents for runID.
func (e *Engine) Subscribe(runID string, bufSize int) (<-chan WorkflowEvent, func()) {
	return e.emitter.Subscribe(runID, bufSize)
}

// SubscribeWithReplay atomically replays buffered events with Seq > afterSeq and subscribes to live events.
func (e *Engine) SubscribeWithReplay(runID string, afterSeq uint64, bufSize int) (<-chan WorkflowEvent, func()) {
	return e.emitter.SubscribeWithReplay(runID, afterSeq, bufSize)
}

// EventHistory returns buffered WorkflowEvents for runID with Seq > afterSeq.
func (e *Engine) EventHistory(runID string, afterSeq uint64) []WorkflowEvent {
	return e.emitter.History(runID, afterSeq)
}

// RegisterAction registers a named or NodeType-matched Action handler.
func (e *Engine) RegisterAction(name string, action Action) {
	e.actionRegistry.Register(name, action)
}

// RegisterDynamicAction registers an Action with metadata and marks it eligible for AI dynamic planning.
func (e *Engine) RegisterDynamicAction(desc ActionDescriptor, action Action) {
	desc.AllowDynamic = true
	e.actionRegistry.RegisterWithDescriptor(desc, action)
}

// ActionRegistry returns the engine's action registry for inspection or catalog extraction.
func (e *Engine) ActionRegistry() *ActionRegistry {
	return e.actionRegistry
}

// RegisterCondition registers a named condition evaluator referenced by Edge.Condition.
func (e *Engine) RegisterCondition(name string, fn ConditionFunc) {
	if fn == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.conditions[strings.TrimSpace(name)] = fn
}

// SetChatModel updates the ChatModel used by DefaultAgentAction.
func (e *Engine) SetChatModel(m schema.ChatModel) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.chatModel = m
}

// SetAgentRunner updates the AgentRunner used by DefaultAgentAction.
func (e *Engine) SetAgentRunner(r AgentRunner) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.agentRunner = r
}

func (e *Engine) getRunLock(runID string) *sync.Mutex {
	val, _ := e.runLocks.LoadOrStore(runID, &sync.Mutex{})
	return val.(*sync.Mutex)
}

// Execute starts or continues executing the workflow run identified by runID.
func (e *Engine) Execute(ctx context.Context, runID string) error {
	runMu := e.getRunLock(runID)
	runMu.Lock()
	defer runMu.Unlock()
	return e.executeLocked(ctx, runID)
}

// Resume applies human approval/inputs or rewinds to an earlier node, then resumes execution.
func (e *Engine) Resume(ctx context.Context, runID string, req ResumeRequest) error {
	runMu := e.getRunLock(runID)
	runMu.Lock()
	defer runMu.Unlock()

	meta, state, err := e.store.GetWorkflowRun(ctx, runID)
	if err != nil {
		return fmt.Errorf("load workflow run %s: %w", runID, err)
	}
	graph, err := e.resolveGraph(meta)
	if err != nil {
		return err
	}

	for nodeID, extraInputs := range req.NodeInputs {
		if len(extraInputs) == 0 {
			continue
		}
		if err := e.store.UpdateWorkflowNodeInputs(ctx, runID, nodeID, extraInputs, nil); err != nil {
			return fmt.Errorf("update node %s inputs: %w", nodeID, err)
		}
	}

	if strings.TrimSpace(req.RewindTo) != "" {
		rewindID := strings.TrimSpace(req.RewindTo)
		if _, ok := graph.Nodes[rewindID]; !ok {
			return fmt.Errorf("rewind target node %q not found", rewindID)
		}

		rewound := collectDownstreamNodes(graph, rewindID)
		if err := e.store.ResetWorkflowNodes(ctx, runID, rewound, true); err != nil {
			return fmt.Errorf("reset rewound nodes: %w", err)
		}

		var loopCount int
		if nd := state.Nodes[rewindID]; nd != nil && nd.Inputs != nil {
			if prevLoop, ok := toFloat(nd.Inputs["loop_count"]); ok {
				loopCount = int(prevLoop)
			}
		}
		rewindInputs := map[string]any{
			"loop_count": loopCount + 1,
		}
		if strings.TrimSpace(req.Comment) != "" {
			rewindInputs["human_feedback"] = strings.TrimSpace(req.Comment)
		}
		for k, v := range req.Inputs {
			rewindInputs[k] = v
		}
		if err := e.store.UpdateWorkflowNodeInputs(ctx, runID, rewindID, rewindInputs, nil); err != nil {
			return fmt.Errorf("update rewind inputs on %s: %w", rewindID, err)
		}
		return e.executeLocked(ctx, runID)
	}

	if strings.TrimSpace(req.NodeID) != "" {
		nodeID := strings.TrimSpace(req.NodeID)
		if state.Nodes[nodeID] == nil && graph.Nodes[nodeID] == nil {
			return fmt.Errorf("node %q not found", nodeID)
		}
		inputs := make(map[string]any, len(req.Inputs)+2)
		for k, v := range req.Inputs {
			inputs[k] = v
		}
		inputs["approved"] = req.Approved
		if req.Comment != "" {
			inputs["review_comment"] = req.Comment
		}
		if err := e.store.UpdateWorkflowNodeInputs(ctx, runID, nodeID, inputs, nil); err != nil {
			return fmt.Errorf("update approval inputs on %s: %w", nodeID, err)
		}
	}

	return e.executeLocked(ctx, runID)
}

// PatchGraph applies human co-editing mutations to a workflow run's graph under per-run locking,
// enforcing safety guards, optional PlanPolicy / Auto-Guardrail injection, and GraphVersion increments.
func (e *Engine) PatchGraph(ctx context.Context, runID string, patch GraphPatch) (*Graph, *PolicyReport, error) {
	runMu := e.getRunLock(runID)
	runMu.Lock()
	defer runMu.Unlock()

	meta, state, err := e.store.GetWorkflowRun(ctx, runID)
	if err != nil {
		return nil, nil, fmt.Errorf("load workflow run %s: %w", runID, err)
	}
	graph, err := e.resolveGraph(meta)
	if err != nil {
		return nil, nil, err
	}

	policy := patch.Policy
	if policy == nil {
		policy = e.patchPolicy
	}
	return e.applyAndPersistGraphPatch(ctx, meta, state, graph, patch, policy, "human")
}

func (e *Engine) applyAndPersistGraphPatch(
	ctx context.Context,
	meta *WorkflowRunMeta,
	state *WorkflowState,
	current *Graph,
	patch GraphPatch,
	policy *PlanPolicy,
	source string,
) (*Graph, *PolicyReport, error) {
	tracer := otel.Tracer(flowTracerName)
	spanCtx, span := tracer.Start(ctx, "domour.flow.patch",
		trace.WithAttributes(
			attribute.String("flow.run_id", meta.ID),
			attribute.String("flow.patch.source", source),
		),
	)
	defer span.End()

	nextGraph, report, addedNodes, removedNodes, err := applyPatchToGraph(
		current,
		state,
		patch,
		e.actionRegistry.DynamicCatalog(),
		policy,
	)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, nil, err
	}

	var d2Source, fp string
	if e.graphRenderer != nil {
		rendered, renderErr := e.graphRenderer(nextGraph)
		if renderErr != nil {
			span.RecordError(renderErr)
			span.SetStatus(codes.Error, renderErr.Error())
			return nil, nil, fmt.Errorf("render patched graph: %w", renderErr)
		}
		d2Source = rendered
		if e.graphFingerprint != nil {
			fp = e.graphFingerprint(d2Source)
		}
	}

	version, err := e.store.UpdateWorkflowGraph(spanCtx, meta.ID, nextGraph, d2Source, fp, addedNodes, removedNodes)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		return nil, nil, fmt.Errorf("persist patched graph: %w", err)
	}

	meta.Graph = cloneGraph(nextGraph)
	meta.GraphVersion = version
	if d2Source != "" {
		meta.D2Source = d2Source
	}
	if fp != "" {
		meta.Fingerprint = fp
	}
	for _, id := range removedNodes {
		delete(state.Nodes, id)
	}
	for _, id := range addedNodes {
		if state.Nodes[id] == nil {
			state.Nodes[id] = &NodeData{NodeID: id, Status: StatusPending}
		}
	}

	var injected []string
	if report != nil && len(report.InjectedGuardrails) > 0 {
		injected = append([]string(nil), report.InjectedGuardrails...)
	}

	span.SetAttributes(
		attribute.Int("flow.graph_version", version),
		attribute.Int("flow.patch.injected_guardrails", len(injected)),
	)
	slog.InfoContext(spanCtx, "Workflow graph patched",
		"run_id", meta.ID,
		"source", source,
		"graph_version", version,
		"added_nodes", len(addedNodes),
		"removed_nodes", len(removedNodes),
		"injected_guardrails", len(injected),
	)

	eventData := map[string]any{
		"version":             version,
		"source":              source,
		"reason":              patch.Reason,
		"added_nodes":         addedNodes,
		"removed_nodes":       removedNodes,
		"injected_guardrails": injected,
	}
	if d2Source != "" {
		eventData["d2_source"] = d2Source
	}
	e.emitter.Emit(WorkflowEvent{
		RunID:   meta.ID,
		Type:    EventGraphPatched,
		Level:   "info",
		Message: patch.Reason,
		Data:    eventData,
	})
	return nextGraph, report, nil
}

func (e *Engine) resolveGraph(meta *WorkflowRunMeta) (*Graph, error) {
	if meta == nil {
		return nil, fmt.Errorf("%w: nil run meta", ErrInvalidGraph)
	}
	var graph *Graph
	if meta.Graph != nil {
		graph = cloneGraph(meta.Graph)
	} else if strings.TrimSpace(meta.D2Source) != "" && e.graphParser != nil {
		parsed, err := e.graphParser(meta.D2Source)
		if err != nil {
			return nil, fmt.Errorf("parse workflow graph: %w", err)
		}
		graph = parsed
	} else {
		return nil, fmt.Errorf("%w: no graph or parser available", ErrInvalidGraph)
	}
	if err := graph.Validate(); err != nil {
		return nil, err
	}
	return graph, nil
}

func (e *Engine) executeLocked(ctx context.Context, runID string) error {
	meta, state, err := e.store.GetWorkflowRun(ctx, runID)
	if err != nil {
		return fmt.Errorf("load workflow run %s: %w", runID, err)
	}
	graph, err := e.resolveGraph(meta)
	if err != nil {
		return err
	}

	tracer := otel.Tracer(flowTracerName)
	execCtx, rootSpan := tracer.Start(ctx, "domour.flow.execute",
		trace.WithAttributes(
			attribute.String("flow.run_id", runID),
			attribute.String("flow.workflow_id", meta.WorkflowID),
		),
	)
	defer rootSpan.End()

	if state == nil {
		state = NewWorkflowState(runID, meta.WorkflowID)
	}
	if state.Nodes == nil {
		state.Nodes = make(map[string]*NodeData, len(graph.Nodes))
	}
	for id := range graph.Nodes {
		if state.Nodes[id] == nil {
			state.Nodes[id] = &NodeData{NodeID: id, Status: StatusPending}
		}
	}

	if err := e.setRunStatus(execCtx, state, StatusRunning); err != nil {
		rootSpan.RecordError(err)
		rootSpan.SetStatus(codes.Error, err.Error())
		return err
	}

	slog.InfoContext(execCtx, "Workflow execution started", "run_id", runID, "workflow_id", meta.WorkflowID)

	ready := computeInitialReadyNodes(graph, state)
	prevPred := make(map[string]string)
	runSteps := 0
	replanCount := 0

	for len(ready) > 0 {
		if err := execCtx.Err(); err != nil {
			_ = e.setRunStatus(context.Background(), state, StatusCanceled)
			e.emitDone(runID, StatusCanceled)
			rootSpan.RecordError(err)
			rootSpan.SetStatus(codes.Error, err.Error())
			return err
		}

		wave := selectReadyWave(graph, state, ready)
		for _, id := range wave {
			ready = removeID(ready, id)
		}

		// Guardrail nodes execute synchronously one-by-one in the coordinator loop.
		if len(wave) == 1 && graph.Nodes[wave[0]] != nil && graph.Nodes[wave[0]].Type == NodeTypeGuardrail {
			nodeID := wave[0]
			runSteps++
			state.StepCount++
			state.CurrentNode = nodeID
			if runSteps > e.maxSteps {
				err := fmt.Errorf("%w: limit=%d", ErrMaxStepsExceeded, e.maxSteps)
				_ = e.setRunStatus(execCtx, state, StatusFailed)
				e.emitDone(runID, StatusFailed)
				rootSpan.RecordError(err)
				rootSpan.SetStatus(codes.Error, err.Error())
				return err
			}

			nodeDef := graph.Nodes[nodeID]
			nodeData := state.Nodes[nodeID]
			nodeCtx, nodeSpan := tracer.Start(execCtx, "domour.flow.node",
				trace.WithAttributes(
					attribute.String("flow.run_id", runID),
					attribute.String("flow.node_id", nodeID),
					attribute.String("flow.node_type", string(nodeDef.Type)),
					attribute.Int("flow.attempt", nodeData.Attempts+1),
				),
			)
			done, nextNodes, gErr := e.handleGuardrailNode(nodeCtx, runID, graph, state, nodeDef, nodeData)
			if gErr != nil {
				nodeSpan.RecordError(gErr)
				nodeSpan.SetStatus(codes.Error, gErr.Error())
				nodeSpan.End()
				rootSpan.RecordError(gErr)
				rootSpan.SetStatus(codes.Error, gErr.Error())
				return gErr
			}
			nodeSpan.End()
			if done {
				return nil
			}
			for _, nextID := range nextNodes {
				if graph.Nodes[nextID] == nil {
					continue
				}
				prevPred[nextID] = nodeID
				if state.Nodes[nextID].Status == StatusSucceeded || state.Nodes[nextID].Status == StatusSkipped {
					if err := e.resetNodes(execCtx, state, []string{nextID}); err != nil {
						return err
					}
				}
				ready = appendUniqueID(ready, nextID)
			}
			continue
		}

		// Non-guardrail Wave: check step budget and prepare isolated per-node snapshots before concurrent launch.
		type waveItem struct {
			nodeID   string
			nodeDef  *Node
			act      Action
			actx     *ActionContext
			nodeSpan trace.Span
		}
		type waveResult struct {
			outputs map[string]any
			err     error
		}

		e.mu.RLock()
		chatModel := e.chatModel
		agentRunner := e.agentRunner
		trigger := e.trigger
		e.mu.RUnlock()

		items := make([]waveItem, 0, len(wave))
		for _, nodeID := range wave {
			runSteps++
			state.StepCount++
			state.CurrentNode = nodeID
			if runSteps > e.maxSteps {
				err := fmt.Errorf("%w: limit=%d", ErrMaxStepsExceeded, e.maxSteps)
				_ = e.setRunStatus(execCtx, state, StatusFailed)
				e.emitDone(runID, StatusFailed)
				rootSpan.RecordError(err)
				rootSpan.SetStatus(codes.Error, err.Error())
				return err
			}

			nodeDef := graph.Nodes[nodeID]
			nodeData := state.Nodes[nodeID]
			nodeCtx, nodeSpan := tracer.Start(execCtx, "domour.flow.node",
				trace.WithAttributes(
					attribute.String("flow.run_id", runID),
					attribute.String("flow.node_id", nodeID),
					attribute.String("flow.node_type", string(nodeDef.Type)),
					attribute.Int("flow.attempt", nodeData.Attempts+1),
				),
			)
			if err := e.setNodeStatus(nodeCtx, state, nodeID, StatusRunning, nil); err != nil {
				nodeSpan.RecordError(err)
				nodeSpan.SetStatus(codes.Error, err.Error())
				nodeSpan.End()
				return err
			}

			nodeDefCopy := *nodeDef
			nodeDefCopy.Attributes = cloneStringMap(nodeDef.Attributes)
			items = append(items, waveItem{
				nodeID:   nodeID,
				nodeDef:  nodeDef,
				act:      e.resolveAction(nodeDef),
				nodeSpan: nodeSpan,
				actx: &ActionContext{
					Context:     nodeCtx,
					RunID:       runID,
					Node:        &nodeDefCopy,
					NodeData:    cloneNodeData(nodeData),
					PrevNodeID:  prevPred[nodeID],
					GraphVars:   cloneStringMap(graph.Vars),
					ChatModel:   chatModel,
					AgentRunner: agentRunner,
					Trigger:     trigger,
					State:       cloneState(state),
					Graph:       cloneGraph(graph),
					Emitter:     e.emitter,
				},
			})
		}

		results := make([]waveResult, len(items))
		if len(items) == 1 || e.maxConcurrency <= 1 {
			for i := range items {
				results[i].outputs, results[i].err = items[i].act.Execute(items[i].actx)
			}
		} else {
			sem := make(chan struct{}, e.maxConcurrency)
			var wg sync.WaitGroup
			for i := range items {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					results[idx].outputs, results[idx].err = items[idx].act.Execute(items[idx].actx)
				}(i)
			}
			wg.Wait()
		}

		// Commit wave results deterministically in sorted wave order.
		var firstErr error
		var anySuspended bool
		for i, item := range items {
			res := results[i]
			nodeCtx := item.actx.Context
			nodeID := item.nodeID
			nodeDef := item.nodeDef
			nodeData := state.Nodes[nodeID]

			if res.err != nil {
				if errors.Is(res.err, ErrSuspend) {
					var suspendOut map[string]any
					var se *SuspendError
					var spec *InteractionSpec
					if errors.As(res.err, &se) {
						suspendOut = se.Outputs
						spec = se.Interaction
					}
					if spec == nil {
						desc := res.err.Error()
						if se != nil && strings.TrimSpace(se.Reason) != "" {
							desc = strings.TrimSpace(se.Reason)
						}
						spec = &InteractionSpec{
							Kind:        InteractionForm,
							Title:       nodeDef.Label,
							Description: desc,
						}
					}
					if err := e.suspendNodeForInteraction(nodeCtx, state, nodeID, suspendOut, spec); err != nil {
						item.nodeSpan.End()
						return err
					}
					item.nodeSpan.End()
					anySuspended = true
					continue
				}

				_ = e.setNodeStatus(nodeCtx, state, nodeID, StatusFailed, res.outputs)
				item.nodeSpan.RecordError(res.err)
				item.nodeSpan.SetStatus(codes.Error, res.err.Error())
				item.nodeSpan.End()
				if firstErr == nil {
					firstErr = res.err
				}
				continue
			}

			cleanOutputs, patch, patchExtractErr := extractAndStripGraphPatch(res.outputs)
			if patchExtractErr != nil {
				_ = e.setNodeStatus(nodeCtx, state, nodeID, StatusFailed, cleanOutputs)
				item.nodeSpan.RecordError(patchExtractErr)
				item.nodeSpan.SetStatus(codes.Error, patchExtractErr.Error())
				item.nodeSpan.End()
				if firstErr == nil {
					firstErr = patchExtractErr
				}
				continue
			}

			if err := e.setNodeStatus(nodeCtx, state, nodeID, StatusSucceeded, cleanOutputs); err != nil {
				item.nodeSpan.End()
				return err
			}
			item.nodeSpan.End()

			if patch != nil {
				if replanCount >= e.maxReplans {
					replanErr := fmt.Errorf("%w: limit=%d", ErrMaxReplansExceeded, e.maxReplans)
					_ = e.setNodeStatus(nodeCtx, state, nodeID, StatusFailed, cleanOutputs)
					if firstErr == nil {
						firstErr = replanErr
					}
					continue
				}
				replanCount++
				effectivePolicy := DefaultPlanPolicy()
				if patch.Policy != nil {
					effectivePolicy = *patch.Policy
				} else if e.patchPolicy != nil {
					effectivePolicy = *e.patchPolicy
				}
				nextGraph, _, patchErr := e.applyAndPersistGraphPatch(execCtx, meta, state, graph, *patch, &effectivePolicy, "agent")
				if patchErr != nil {
					_ = e.setNodeStatus(nodeCtx, state, nodeID, StatusFailed, cleanOutputs)
					if firstErr == nil {
						firstErr = patchErr
					}
					continue
				}
				graph = nextGraph
				nodeDef = graph.Nodes[nodeID]
				var prunedReady []string
				for _, rID := range ready {
					if graph.Nodes[rID] != nil {
						prunedReady = append(prunedReady, rID)
					}
				}
				ready = prunedReady
			}

			nextNodes, condErr := e.evaluateOutgoingEdges(execCtx, graph, state, nodeDef, nodeData, cleanOutputs, false)
			if condErr != nil {
				if firstErr == nil {
					firstErr = condErr
				}
				continue
			}
			for _, nextID := range nextNodes {
				if graph.Nodes[nextID] == nil {
					continue
				}
				prevPred[nextID] = nodeID
				if state.Nodes[nextID].Status == StatusSucceeded || state.Nodes[nextID].Status == StatusSkipped {
					if err := e.resetNodes(execCtx, state, []string{nextID}); err != nil {
						return err
					}
				}
				ready = appendUniqueID(ready, nextID)
			}
		}

		if firstErr != nil {
			_ = e.setRunStatus(execCtx, state, StatusFailed)
			e.emitDone(runID, StatusFailed)
			rootSpan.RecordError(firstErr)
			rootSpan.SetStatus(codes.Error, firstErr.Error())
			return firstErr
		}
		if anySuspended {
			return nil
		}
	}

	// Mark any nodes that were never activated by matched edges as skipped.
	var pendingIDs []string
	for id, nd := range state.Nodes {
		if nd != nil && nd.Status == StatusPending {
			pendingIDs = append(pendingIDs, id)
		}
	}
	sort.Strings(pendingIDs)
	for _, id := range pendingIDs {
		if err := e.setNodeStatus(execCtx, state, id, StatusSkipped, nil); err != nil {
			return err
		}
	}

	if err := e.setRunStatus(execCtx, state, StatusSucceeded); err != nil {
		return err
	}
	e.emitDone(runID, StatusSucceeded)
	return nil
}

func (e *Engine) handleGuardrailNode(ctx context.Context, runID string, graph *Graph, state *WorkflowState, nodeDef *Node, nodeData *NodeData) (bool, []string, error) {
	var approvedVal any
	var hasApproval bool
	if nodeData.Inputs != nil {
		approvedVal, hasApproval = nodeData.Inputs["approved"]
	}
	approved, isBool := approvedVal.(bool)
	if !hasApproval || !isBool {
		spec := defaultGuardrailInteraction(nodeDef)
		if err := e.suspendNodeForInteraction(ctx, state, nodeDef.ID, nil, spec); err != nil {
			return true, nil, err
		}
		e.emitter.Emit(WorkflowEvent{
			RunID:   runID,
			NodeID:  nodeDef.ID,
			Type:    EventLog,
			Level:   "info",
			Message: fmt.Sprintf("Guardrail [%s] awaiting human approval", nodeDef.Label),
		})
		return true, nil, nil
	}

	if !approved {
		reason := "rejected by human approval"
		if comment, ok := nodeData.Inputs["review_comment"].(string); ok && strings.TrimSpace(comment) != "" {
			reason = strings.TrimSpace(comment)
		}
		outputs := map[string]any{
			"approved": false,
			"decision": "rejected",
			"reason":   reason,
		}
		nextNodes, condErr := e.evaluateOutgoingEdges(ctx, graph, state, nodeDef, nodeData, outputs, true)
		if condErr != nil {
			return true, nil, condErr
		}
		if len(nextNodes) > 0 {
			if err := e.setNodeStatus(ctx, state, nodeDef.ID, StatusSucceeded, outputs); err != nil {
				return true, nil, err
			}
			return false, nextNodes, nil
		}

		if err := e.setNodeStatus(ctx, state, nodeDef.ID, StatusFailed, outputs); err != nil {
			return true, nil, err
		}
		if err := e.setRunStatus(ctx, state, StatusFailed); err != nil {
			return true, nil, err
		}
		e.emitDone(runID, StatusFailed)
		return true, nil, nil
	}

	outputs := map[string]any{
		"approved": true,
		"decision": "approved",
	}
	if err := e.setNodeStatus(ctx, state, nodeDef.ID, StatusSucceeded, outputs); err != nil {
		return true, nil, err
	}
	nextNodes, condErr := e.evaluateOutgoingEdges(ctx, graph, state, nodeDef, nodeData, outputs, false)
	if condErr != nil {
		return true, nil, condErr
	}
	return false, nextNodes, nil
}

func defaultGuardrailInteraction(nodeDef *Node) *InteractionSpec {
	title := nodeDef.ID
	if strings.TrimSpace(nodeDef.Label) != "" {
		title = nodeDef.Label
	}
	spec := &InteractionSpec{
		Kind:          InteractionApprove,
		Title:         title,
		Description:   strings.TrimSpace(nodeDef.Attributes["description"]),
		DefaultAction: "approve",
	}
	payload := make(map[string]any)
	for _, key := range []string{"target_node", "risk_level", "event"} {
		if v := strings.TrimSpace(nodeDef.Attributes[key]); v != "" {
			payload[key] = v
		}
	}
	if len(payload) > 0 {
		spec.Payload = payload
	}
	return spec
}

func (e *Engine) suspendNodeForInteraction(ctx context.Context, state *WorkflowState, nodeID string, outputs map[string]any, spec *InteractionSpec) error {
	if err := e.setNodeStatus(ctx, state, nodeID, StatusWaitingApproval, outputs); err != nil {
		return err
	}
	if err := e.setNodeInteraction(ctx, state, nodeID, spec); err != nil {
		return err
	}
	if err := e.setRunStatus(ctx, state, StatusWaitingApproval); err != nil {
		return err
	}
	data := map[string]any{
		"interaction": cloneInteractionSpec(spec),
	}
	if len(outputs) > 0 {
		data["outputs"] = cloneAnyMap(outputs)
	}
	msg := ""
	if spec != nil {
		msg = spec.Title
	}
	e.emitter.Emit(WorkflowEvent{
		RunID:   state.RunID,
		NodeID:  nodeID,
		Type:    EventInteraction,
		Level:   "info",
		Message: msg,
		Data:    data,
	})
	return nil
}

func (e *Engine) setNodeInteraction(ctx context.Context, state *WorkflowState, nodeID string, spec *InteractionSpec) error {
	if err := e.store.UpdateWorkflowNodeInteraction(ctx, state.RunID, nodeID, spec); err != nil {
		return fmt.Errorf("update node %s interaction: %w", nodeID, err)
	}
	nd := state.Nodes[nodeID]
	if nd == nil {
		nd = &NodeData{NodeID: nodeID, Status: StatusWaitingApproval}
		state.Nodes[nodeID] = nd
	}
	nd.PendingInteraction = cloneInteractionSpec(spec)
	return nil
}

func (e *Engine) evaluateOutgoingEdges(ctx context.Context, graph *Graph, state *WorkflowState, nodeDef *Node, nodeData *NodeData, outputs map[string]any, explicitOnly bool) ([]string, error) {
	var outgoing []*Edge
	var regular []*Edge
	var defaults []*Edge
	for _, edge := range graph.Edges {
		if edge == nil || edge.From != nodeDef.ID {
			continue
		}
		outgoing = append(outgoing, edge)
		if IsDefaultCondition(edge.Condition) {
			defaults = append(defaults, edge)
			continue
		}
		if explicitOnly && strings.TrimSpace(edge.Condition) == "" && edge.When == nil {
			continue
		}
		regular = append(regular, edge)
	}

	sortEdgesDeterministic(regular)
	sortEdgesDeterministic(defaults)

	evalCtx := &ConditionContext{
		RunID:    state.RunID,
		Node:     nodeDef,
		NodeData: nodeData,
		Outputs:  outputs,
		Inputs:   nodeData.Inputs,
		Vars:     graph.Vars,
		State:    state,
		Graph:    graph,
	}

	var matched []string
	takenEdges := make(map[*Edge]bool, len(outgoing))
	for _, edge := range regular {
		ok, err := e.evalSingleEdge(edge, evalCtx)
		if err != nil {
			return nil, fmt.Errorf("evaluate condition on edge %s -> %s: %w", edge.From, edge.To, err)
		}
		if ok {
			takenEdges[edge] = true
			matched = appendUniqueID(matched, edge.To)
		}
	}

	if len(matched) == 0 {
		for _, edge := range defaults {
			if edge.When != nil {
				ok, err := edge.When(evalCtx)
				if err != nil {
					return nil, fmt.Errorf("evaluate default edge %s -> %s: %w", edge.From, edge.To, err)
				}
				if !ok {
					continue
				}
			}
			takenEdges[edge] = true
			matched = appendUniqueID(matched, edge.To)
		}
	}

	if len(outgoing) > 0 {
		now := time.Now().UTC()
		traces := make([]EdgeTrace, 0, len(outgoing))
		for _, edge := range outgoing {
			traces = append(traces, EdgeTrace{
				From:      edge.From,
				To:        edge.To,
				Condition: edge.Condition,
				Taken:     takenEdges[edge],
				UpdatedAt: now,
			})
		}
		if err := e.store.RecordWorkflowEdgeTraces(ctx, state.RunID, traces); err != nil {
			return nil, fmt.Errorf("record edge traces from %s: %w", nodeDef.ID, err)
		}
		state.EdgeTraces = append(state.EdgeTraces, traces...)
		for _, tr := range traces {
			e.emitter.Emit(WorkflowEvent{
				RunID:  state.RunID,
				NodeID: nodeDef.ID,
				Type:   EventEdgeTaken,
				Data: map[string]any{
					"from":      tr.From,
					"to":        tr.To,
					"condition": tr.Condition,
					"taken":     tr.Taken,
				},
			})
		}
	}
	return matched, nil
}

func (e *Engine) evalSingleEdge(edge *Edge, evalCtx *ConditionContext) (bool, error) {
	if edge.When != nil {
		return edge.When(evalCtx)
	}
	cond := strings.TrimSpace(edge.Condition)
	if cond == "" || strings.EqualFold(cond, "always") || strings.EqualFold(cond, "true") {
		return true, nil
	}
	e.mu.RLock()
	namedFn, hasNamed := e.conditions[cond]
	e.mu.RUnlock()
	if hasNamed {
		return namedFn(evalCtx)
	}
	return EvalConditionExpr(cond, evalCtx)
}

func sortEdgesDeterministic(edges []*Edge) {
	slices.SortStableFunc(edges, func(a, b *Edge) int {
		if a.Priority != b.Priority {
			if a.Priority > b.Priority {
				return -1
			}
			return 1
		}
		return strings.Compare(a.To, b.To)
	})
}

func (e *Engine) resolveAction(node *Node) Action {
	if node.Attributes != nil {
		if actionName := strings.TrimSpace(node.Attributes["action"]); actionName != "" {
			if act, ok := e.actionRegistry.Get(actionName); ok {
				return act
			}
		}
	}
	if act, ok := e.actionRegistry.Get(string(node.Type)); ok {
		return act
	}
	return &DefaultStepAction{}
}

func (e *Engine) setRunStatus(ctx context.Context, state *WorkflowState, status string) error {
	if err := e.store.UpdateWorkflowRunStatus(ctx, state.RunID, status); err != nil {
		return fmt.Errorf("update workflow run status (%s): %w", status, err)
	}
	state.Status = status
	e.emitter.Emit(WorkflowEvent{
		RunID: state.RunID,
		Type:  EventRunStatus,
		Data:  map[string]any{"status": status},
	})
	return nil
}

func (e *Engine) setNodeStatus(ctx context.Context, state *WorkflowState, nodeID, status string, outputs map[string]any) error {
	if err := e.store.UpdateWorkflowNodeStatus(ctx, state.RunID, nodeID, status, outputs); err != nil {
		return fmt.Errorf("update node %s status (%s): %w", nodeID, status, err)
	}
	nd := state.Nodes[nodeID]
	if nd == nil {
		nd = &NodeData{NodeID: nodeID}
		state.Nodes[nodeID] = nd
	}
	now := time.Now().UTC()
	if status == StatusRunning && nd.Status != StatusRunning {
		nd.Attempts++
		t := now
		nd.StartedAt = &t
	}
	nd.Status = status
	if status != StatusWaitingApproval {
		nd.PendingInteraction = nil
	}
	if outputs != nil {
		if nd.Outputs == nil {
			nd.Outputs = make(map[string]any)
		}
		for k, v := range outputs {
			nd.Outputs[k] = cloneAnyValue(v)
		}
	}
	recordNodeAttempt(nd, status, now)

	payload := map[string]any{"status": status}
	if len(outputs) > 0 {
		payload["outputs"] = cloneAnyMap(outputs)
	}
	e.emitter.Emit(WorkflowEvent{
		RunID:  state.RunID,
		NodeID: nodeID,
		Type:   EventNodeStatus,
		Data:   payload,
	})
	return nil
}

func (e *Engine) resetNodes(ctx context.Context, state *WorkflowState, nodeIDs []string) error {
	if err := e.store.ResetWorkflowNodes(ctx, state.RunID, nodeIDs, false); err != nil {
		return fmt.Errorf("reset nodes %v: %w", nodeIDs, err)
	}
	for _, id := range nodeIDs {
		if nd := state.Nodes[id]; nd != nil {
			nd.Status = StatusPending
			nd.Outputs = nil
			nd.PendingInteraction = nil
			nd.StartedAt = nil
		}
	}
	return nil
}

func (e *Engine) emitDone(runID, status string) {
	e.emitter.Emit(WorkflowEvent{
		RunID: runID,
		Type:  EventDone,
		Data:  map[string]any{"status": status},
	})
}

func computeInitialReadyNodes(graph *Graph, state *WorkflowState) []string {
	var waiting []string
	for id, nd := range state.Nodes {
		if nd != nil && (nd.Status == StatusWaitingApproval || nd.Status == StatusRunning) {
			waiting = append(waiting, id)
		}
	}
	if len(waiting) > 0 {
		readySet := make(map[string]bool, len(waiting))
		for _, id := range waiting {
			readySet[id] = true
		}
		// Include pending nodes already activated by a taken EdgeTrace from a succeeded sibling.
		for _, tr := range state.EdgeTraces {
			if !tr.Taken {
				continue
			}
			fromND := state.Nodes[tr.From]
			toND := state.Nodes[tr.To]
			if fromND != nil && fromND.Status == StatusSucceeded && toND != nil && toND.Status == StatusPending && graph.Nodes[tr.To] != nil {
				readySet[tr.To] = true
			}
		}
		out := make([]string, 0, len(readySet))
		for id := range readySet {
			out = append(out, id)
		}
		sort.Strings(out)
		return out
	}

	inDegree := make(map[string]int, len(graph.Nodes))
	preds := make(map[string][]string, len(graph.Nodes))
	for id := range graph.Nodes {
		inDegree[id] = 0
	}
	for _, edge := range graph.Edges {
		if edge == nil {
			continue
		}
		inDegree[edge.To]++
		preds[edge.To] = append(preds[edge.To], edge.From)
	}

	var ready []string
	for id := range graph.Nodes {
		nd := state.Nodes[id]
		if nd == nil || nd.Status != StatusPending {
			continue
		}
		if inDegree[id] == 0 {
			ready = append(ready, id)
			continue
		}
		for _, p := range preds[id] {
			if pnd := state.Nodes[p]; pnd != nil && pnd.Status == StatusSucceeded {
				ready = append(ready, id)
				break
			}
		}
	}
	if len(ready) > 0 {
		sort.Strings(ready)
		return ready
	}

	// Cyclic graph fallback (no pending node has in-degree 0):
	// prefer pending trigger nodes, then "start", then earliest-declared pending node.
	var triggers []string
	for id, n := range graph.Nodes {
		if nd := state.Nodes[id]; nd != nil && nd.Status == StatusPending && n != nil && n.Type == NodeTypeTrigger {
			triggers = append(triggers, id)
		}
	}
	if len(triggers) > 0 {
		sort.Strings(triggers)
		return triggers
	}
	if nd := state.Nodes["start"]; nd != nil && nd.Status == StatusPending {
		return []string{"start"}
	}
	for _, id := range graph.NodeOrder {
		if nd := state.Nodes[id]; nd != nil && nd.Status == StatusPending {
			return []string{id}
		}
	}
	var pending []string
	for id, nd := range state.Nodes {
		if nd != nil && nd.Status == StatusPending {
			pending = append(pending, id)
		}
	}
	sort.Strings(pending)
	if len(pending) > 0 {
		return []string{pending[0]}
	}
	return nil
}

func selectReadyWave(graph *Graph, state *WorkflowState, ready []string) []string {
	sorted := append([]string(nil), ready...)
	sort.Strings(sorted)

	var unblocked []string
	for _, candidate := range sorted {
		blocked := false
		for _, other := range sorted {
			if other == candidate {
				continue
			}
			if canReachNonSucceeded(graph, state, other, candidate) {
				blocked = true
				break
			}
		}
		if !blocked {
			unblocked = append(unblocked, candidate)
		}
	}
	if len(unblocked) == 0 && len(sorted) > 0 {
		return []string{sorted[0]}
	}
	for _, id := range unblocked {
		if n := graph.Nodes[id]; n != nil && n.Type == NodeTypeGuardrail {
			return []string{id}
		}
	}
	return unblocked
}

func cloneStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func canReachNonSucceeded(graph *Graph, state *WorkflowState, start, target string) bool {
	visited := map[string]bool{start: true}
	queue := []string{start}
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		for _, edge := range graph.Edges {
			if edge == nil || edge.From != curr {
				continue
			}
			next := edge.To
			if next == target {
				return true
			}
			if visited[next] {
				continue
			}
			if nd := state.Nodes[next]; nd != nil && (nd.Status == StatusSucceeded || nd.Status == StatusSkipped) {
				continue
			}
			visited[next] = true
			queue = append(queue, next)
		}
	}
	return false
}

func collectDownstreamNodes(graph *Graph, start string) []string {
	visited := map[string]bool{start: true}
	queue := []string{start}
	order := []string{start}
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		for _, edge := range graph.Edges {
			if edge == nil || edge.From != curr {
				continue
			}
			if !visited[edge.To] {
				visited[edge.To] = true
				order = append(order, edge.To)
				queue = append(queue, edge.To)
			}
		}
	}
	return order
}

func appendUniqueID(list []string, id string) []string {
	for _, item := range list {
		if item == id {
			return list
		}
	}
	return append(list, id)
}

func removeID(list []string, id string) []string {
	out := make([]string, 0, len(list))
	for _, item := range list {
		if item != id {
			out = append(out, item)
		}
	}
	return out
}
