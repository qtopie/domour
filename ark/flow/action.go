package flow

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/qtopie/domour/ark/schema"
)

// PipelineTrigger invokes an external deterministic pipeline task from a workflow node.
type PipelineTrigger interface {
	TriggerPipelineTask(ctx context.Context, pipelineID, task string) error
}

// AgentRunRequest encapsulates inputs for running an agent node through an AgentRunner.
type AgentRunRequest struct {
	RunID        string
	NodeID       string
	SystemPrompt string
	Prompt       string
	Model        string
	Provider     string
	Attributes   map[string]string
	Inputs       map[string]any
}

// AgentRunResult holds the output of an AgentRunner invocation.
type AgentRunResult struct {
	Text        string
	TotalTokens int
	DurationMs  int64
	Model       string
	Outputs     map[string]any
}

// AgentRunner abstracts a full agentic execution backend (e.g. LocalOrchestrator).
type AgentRunner interface {
	Run(ctx context.Context, req AgentRunRequest) (*AgentRunResult, error)
}

// ActionContext provides runtime context and Domour integrations to a node Action.
type ActionContext struct {
	Context     context.Context
	RunID       string
	Node        *Node
	NodeData    *NodeData
	PrevNodeID  string
	GraphVars   map[string]string
	ChatModel   schema.ChatModel
	AgentRunner AgentRunner
	Trigger     PipelineTrigger
	State       *WorkflowState
	Graph       *Graph
	Debug       bool
	Emitter     *EventEmitter
}

// Expand resolves template variables inside raw using this ActionContext.
func (actx *ActionContext) Expand(raw string) string {
	return ExpandTemplate(raw, actx)
}

// Log emits a user-visible informational event for the active node.
func (actx *ActionContext) Log(message string) {
	if actx == nil || actx.Emitter == nil {
		return
	}
	nodeID := ""
	if actx.Node != nil {
		nodeID = actx.Node.ID
	}
	actx.Emitter.Emit(WorkflowEvent{
		RunID:   actx.RunID,
		NodeID:  nodeID,
		Type:    EventLog,
		Level:   "info",
		Message: message,
		IsDebug: false,
	})
}

// DebugLog emits a structured developer diagnostic event for the active node.
func (actx *ActionContext) DebugLog(category string, detail map[string]any) {
	if actx == nil || actx.Emitter == nil {
		return
	}
	nodeID := ""
	if actx.Node != nil {
		nodeID = actx.Node.ID
	}
	actx.Emitter.Emit(WorkflowEvent{
		RunID:    actx.RunID,
		NodeID:   nodeID,
		Type:     EventDebug,
		Category: category,
		Data:     detail,
		IsDebug:  true,
	})
}

// Action executes a workflow node and returns its output map.
type Action interface {
	Execute(actx *ActionContext) (outputs map[string]any, err error)
}

// ActionFunc adapts a function to the Action interface.
type ActionFunc func(actx *ActionContext) (outputs map[string]any, err error)

// Execute invokes the wrapped function.
func (f ActionFunc) Execute(actx *ActionContext) (map[string]any, error) {
	return f(actx)
}

// ActionRegistry manages thread-safe registration and lookup of workflow actions.
type ActionRegistry struct {
	mu          sync.RWMutex
	actions     map[string]Action
	descriptors map[string]ActionDescriptor
}

// NewActionRegistry creates an ActionRegistry pre-populated with default built-in actions.
func NewActionRegistry() *ActionRegistry {
	r := &ActionRegistry{
		actions:     make(map[string]Action),
		descriptors: make(map[string]ActionDescriptor),
	}
	r.Register(string(NodeTypeAgent), &DefaultAgentAction{})
	r.Register(string(NodeTypePipeline), &DefaultPipelineAction{})
	r.Register(string(NodeTypeDefault), &DefaultStepAction{})
	r.Register(string(NodeTypeTrigger), &DefaultStepAction{})
	return r
}

// Register binds an action handler under name.
func (r *ActionRegistry) Register(name string, action Action) {
	if r == nil || action == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.actions[name] = action
}

// RegisterWithDescriptor binds an action handler and stores its ActionDescriptor metadata.
func (r *ActionRegistry) RegisterWithDescriptor(desc ActionDescriptor, action Action) {
	if r == nil {
		return
	}
	name := strings.TrimSpace(desc.Name)
	if name == "" {
		return
	}
	desc.Name = name
	r.mu.Lock()
	defer r.mu.Unlock()
	if action != nil {
		r.actions[name] = action
	}
	if r.descriptors == nil {
		r.descriptors = make(map[string]ActionDescriptor)
	}
	r.descriptors[name] = cloneActionDescriptor(desc)
}

// SetDescriptor stores or updates descriptor metadata for an action name.
func (r *ActionRegistry) SetDescriptor(desc ActionDescriptor) {
	if r == nil {
		return
	}
	name := strings.TrimSpace(desc.Name)
	if name == "" {
		return
	}
	desc.Name = name
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.descriptors == nil {
		r.descriptors = make(map[string]ActionDescriptor)
	}
	r.descriptors[name] = cloneActionDescriptor(desc)
}

// Descriptor returns the registered ActionDescriptor for name if present.
func (r *ActionRegistry) Descriptor(name string) (ActionDescriptor, bool) {
	if r == nil {
		return ActionDescriptor{}, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	desc, ok := r.descriptors[strings.TrimSpace(name)]
	if !ok {
		return ActionDescriptor{}, false
	}
	return cloneActionDescriptor(desc), true
}

// DynamicCatalog returns all descriptors marked AllowDynamic == true, sorted deterministically by Name.
func (r *ActionRegistry) DynamicCatalog() []ActionDescriptor {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []ActionDescriptor
	for _, desc := range r.descriptors {
		if desc.AllowDynamic {
			out = append(out, cloneActionDescriptor(desc))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

// Get retrieves a registered action handler by name.
func (r *ActionRegistry) Get(name string) (Action, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.actions[name]
	return a, ok
}

// DefaultAgentAction executes agent nodes via AgentRunner or schema.ChatModel.
type DefaultAgentAction struct{}

func (a *DefaultAgentAction) Execute(actx *ActionContext) (map[string]any, error) {
	if actx == nil || actx.Node == nil {
		return nil, fmt.Errorf("agent action requires non-nil ActionContext and Node")
	}
	outputs := make(map[string]any)
	nodeDef := actx.Node
	nodeData := actx.NodeData

	systemPrompt := actx.Expand(nodeDef.Attributes["system_prompt"])
	prompt := ""
	if nodeData != nil && nodeData.Inputs != nil {
		if p, ok := nodeData.Inputs["prompt"].(string); ok && p != "" {
			prompt = p
		}
	}
	if prompt == "" && nodeDef.Attributes != nil {
		prompt = nodeDef.Attributes["prompt"]
	}
	if prompt == "" && actx.Graph != nil && actx.State != nil {
		if actx.PrevNodeID != "" {
			if prev := actx.State.Nodes[actx.PrevNodeID]; prev != nil {
				prompt = extractPromptFromNodeData(prev)
			}
		}
		if prompt == "" {
			for _, edge := range actx.Graph.Edges {
				if edge.To == nodeDef.ID {
					if prev := actx.State.Nodes[edge.From]; prev != nil {
						if p := extractPromptFromNodeData(prev); p != "" {
							prompt = p
							break
						}
					}
				}
			}
		}
	}
	if prompt == "" {
		prompt = nodeDef.Label
	}
	prompt = actx.Expand(prompt)

	if nodeData != nil && nodeData.Inputs != nil {
		if fb, ok := nodeData.Inputs["human_feedback"].(string); ok && strings.TrimSpace(fb) != "" {
			prompt = fmt.Sprintf("%s\n\n[Human Feedback / Guidance]: %s", prompt, strings.TrimSpace(fb))
			outputs["applied_feedback"] = strings.TrimSpace(fb)
		}
		if lc, ok := nodeData.Inputs["loop_count"]; ok {
			outputs["loop_count"] = lc
		}
	}

	modelName := nodeDef.Attributes["model"]
	providerName := nodeDef.Attributes["provider"]

	actx.DebugLog("llm_trace", map[string]any{
		"system_prompt": systemPrompt,
		"prompt":        prompt,
		"model":         modelName,
	})

	switch {
	case actx.AgentRunner != nil:
		var inputsCopy map[string]any
		if nodeData != nil {
			inputsCopy = cloneAnyMap(nodeData.Inputs)
		}
		res, err := actx.AgentRunner.Run(actx.Context, AgentRunRequest{
			RunID:        actx.RunID,
			NodeID:       nodeDef.ID,
			SystemPrompt: systemPrompt,
			Prompt:       prompt,
			Model:        modelName,
			Provider:     providerName,
			Attributes:   nodeDef.Attributes,
			Inputs:       inputsCopy,
		})
		if err != nil {
			outputs["error"] = err.Error()
			outputs["summary"] = fmt.Sprintf("Agent [%s] execution failed: %v", nodeDef.Label, err)
			return outputs, err
		}
		for k, v := range res.Outputs {
			outputs[k] = v
		}
		outputs["response"] = res.Text
		if _, hasSummary := outputs["summary"]; !hasSummary {
			outputs["summary"] = res.Text
		}
		outputs["tokens"] = res.TotalTokens
		outputs["duration_ms"] = res.DurationMs
		if res.Model != "" {
			outputs["model"] = res.Model
		}
	case actx.ChatModel != nil:
		var msgs []*schema.Message
		if strings.TrimSpace(systemPrompt) != "" {
			msgs = append(msgs, schema.SystemMessage(systemPrompt))
		}
		msgs = append(msgs, schema.UserMessage(prompt))

		var opts []schema.Option
		if strings.TrimSpace(modelName) != "" {
			opts = append(opts, schema.WithModel(strings.TrimSpace(modelName)))
		}

		start := time.Now()
		resp, err := invokeChatModelWithStreaming(actx, msgs, opts)
		elapsedMs := time.Since(start).Milliseconds()
		if err != nil {
			outputs["error"] = err.Error()
			outputs["summary"] = fmt.Sprintf("Agent [%s] inference failed: %v", nodeDef.Label, err)
			return outputs, err
		}
		text := ""
		reasoning := ""
		tokens := 0
		if resp != nil {
			text = resp.Content
			reasoning = resp.ReasoningContent
			if resp.ResponseMeta != nil && resp.ResponseMeta.Usage != nil {
				tokens = resp.ResponseMeta.Usage.TotalTokens
			}
		}
		outputs["response"] = text
		outputs["summary"] = text
		if reasoning != "" {
			outputs["reasoning"] = reasoning
		}
		outputs["tokens"] = tokens
		outputs["duration_ms"] = elapsedMs
		if modelName != "" {
			outputs["model"] = modelName
		}
	default:
		return nil, fmt.Errorf("agent node %q requires AgentRunner or ChatModel", nodeDef.ID)
	}

	actx.Log(fmt.Sprintf("Agent [%s] completed", nodeDef.Label))
	actx.DebugLog("action_perf", map[string]any{
		"tokens":      outputs["tokens"],
		"duration_ms": outputs["duration_ms"],
	})
	return outputs, nil
}

func invokeChatModelWithStreaming(actx *ActionContext, msgs []*schema.Message, opts []schema.Option) (*schema.Message, error) {
	sr, streamErr := actx.ChatModel.Stream(actx.Context, msgs, opts...)
	if streamErr != nil || sr == nil {
		return actx.ChatModel.Generate(actx.Context, msgs, opts...)
	}
	defer sr.Close()

	var chunks []*schema.Message
	for {
		chunk, err := sr.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			// Fall back transparently if Stream is unimplemented and produced zero chunks.
			if len(chunks) == 0 {
				return actx.ChatModel.Generate(actx.Context, msgs, opts...)
			}
			return nil, err
		}
		if chunk == nil {
			continue
		}
		chunks = append(chunks, chunk)
		if actx.Emitter != nil && (chunk.Content != "" || chunk.ReasoningContent != "") {
			data := make(map[string]any, 2)
			if chunk.Content != "" {
				data["delta"] = chunk.Content
			}
			if chunk.ReasoningContent != "" {
				data["reasoning_delta"] = chunk.ReasoningContent
			}
			actx.Emitter.Emit(WorkflowEvent{
				RunID:  actx.RunID,
				NodeID: actx.Node.ID,
				Type:   EventNodeChunk,
				Data:   data,
			})
		}
	}

	if len(chunks) == 0 {
		return &schema.Message{Role: schema.Assistant}, nil
	}
	return schema.ConcatMessages(chunks)
}

func extractPromptFromNodeData(nd *NodeData) string {
	if nd == nil {
		return ""
	}
	if nd.Outputs != nil {
		if s, ok := nd.Outputs["summary"].(string); ok && s != "" {
			return s
		}
		if r, ok := nd.Outputs["response"].(string); ok && r != "" {
			return r
		}
	}
	if nd.Inputs != nil {
		if p, ok := nd.Inputs["prompt"].(string); ok && p != "" {
			return p
		}
	}
	return ""
}

// DefaultPipelineAction invokes an external PipelineTrigger when configured.
type DefaultPipelineAction struct{}

func (a *DefaultPipelineAction) Execute(actx *ActionContext) (map[string]any, error) {
	outputs := make(map[string]any)
	pipelineID := actx.Node.Attributes["pipeline_id"]
	task := actx.Node.Attributes["task"]

	if actx.Trigger != nil && pipelineID != "" {
		if err := actx.Trigger.TriggerPipelineTask(actx.Context, pipelineID, task); err != nil {
			outputs["error"] = err.Error()
			return outputs, err
		}
	}
	outputs["exit_code"] = 0
	outputs["status"] = "pipeline executed successfully"
	return outputs, nil
}

// DefaultStepAction is the fallback action for plain step and trigger nodes.
type DefaultStepAction struct{}

func (a *DefaultStepAction) Execute(_ *ActionContext) (map[string]any, error) {
	return map[string]any{
		"status": "completed",
	}, nil
}
