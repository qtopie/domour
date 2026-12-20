package flow

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// NodeType defines the role of a workflow node.
type NodeType string

const (
	NodeTypeTrigger   NodeType = "trigger"
	NodeTypeAgent     NodeType = "agent"
	NodeTypeGuardrail NodeType = "guardrail"
	NodeTypePipeline  NodeType = "pipeline"
	NodeTypeDefault   NodeType = "step"
)

// Canonical workflow run and node statuses.
const (
	StatusPending         = "pending"
	StatusRunning         = "running"
	StatusSucceeded       = "succeeded"
	StatusFailed          = "failed"
	StatusWaitingApproval = "waiting_approval"
	StatusSkipped         = "skipped"
	StatusCanceled        = "canceled"
)

var (
	ErrNotFound           = errors.New("workflow record not found")
	ErrInvalidEdge        = errors.New("edge references undefined node")
	ErrInvalidGraph       = errors.New("invalid workflow graph")
	ErrMaxStepsExceeded   = errors.New("workflow exceeded max steps")
	ErrMaxReplansExceeded = errors.New("workflow exceeded max replans")
	ErrSuspend            = errors.New("workflow suspended")
	ErrNotSelfDescribing  = errors.New("svg does not contain self-describing workflow metadata")
)

// SuspendError signals that a node requests pausing the workflow run until resumed.
type SuspendError struct {
	Reason      string
	Outputs     map[string]any
	Interaction *InteractionSpec
}

func (e *SuspendError) Error() string {
	if e == nil || e.Reason == "" {
		return ErrSuspend.Error()
	}
	return fmt.Sprintf("%s: %s", ErrSuspend.Error(), e.Reason)
}

func (e *SuspendError) Unwrap() error {
	return ErrSuspend
}

// Suspend returns an error that causes the engine to suspend the workflow in waiting_approval status.
func Suspend(reason string, outputs map[string]any) error {
	return &SuspendError{
		Reason:  reason,
		Outputs: outputs,
	}
}

// Node defines a single vertex in a workflow graph.
type Node struct {
	ID         string            `json:"id"`
	Label      string            `json:"label"`
	Type       NodeType          `json:"type"`
	Shape      string            `json:"shape,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// Edge defines a directed transition between two nodes, optionally gated by Condition or When.
type Edge struct {
	From      string        `json:"from"`
	To        string        `json:"to"`
	Condition string        `json:"condition,omitempty"`
	Priority  int           `json:"priority,omitempty"`
	When      ConditionFunc `json:"-"`
}

// Graph defines the static topology and graph-level variables of a workflow.
type Graph struct {
	Nodes     map[string]*Node  `json:"nodes"`
	NodeOrder []string          `json:"node_order,omitempty"`
	Edges     []*Edge           `json:"edges"`
	Vars      map[string]string `json:"vars,omitempty"`
}

// WorkflowGraph is kept as an alias for compatibility with dflow consumers.
type WorkflowGraph = Graph

// NewGraph creates an initialized Graph ready for fluent Code-First construction.
func NewGraph() *Graph {
	return &Graph{
		Nodes: make(map[string]*Node),
		Edges: make([]*Edge, 0),
		Vars:  make(map[string]string),
	}
}

// AddNode registers a node on the graph and returns the graph for chaining.
func (g *Graph) AddNode(n *Node) *Graph {
	if n == nil {
		return g
	}
	if g.Nodes == nil {
		g.Nodes = make(map[string]*Node)
	}
	if n.Type == "" {
		n.Type = NodeTypeDefault
	}
	if n.Label == "" {
		n.Label = n.ID
	}
	if _, exists := g.Nodes[n.ID]; !exists {
		g.NodeOrder = append(g.NodeOrder, n.ID)
	}
	g.Nodes[n.ID] = n
	return g
}

// AddEdge appends a directed edge to the graph and returns the graph for chaining.
func (g *Graph) AddEdge(e *Edge) *Graph {
	if e == nil {
		return g
	}
	g.Edges = append(g.Edges, e)
	return g
}

// SetVar sets a graph-level variable and returns the graph for chaining.
func (g *Graph) SetVar(k, v string) *Graph {
	if g.Vars == nil {
		g.Vars = make(map[string]string)
	}
	g.Vars[k] = v
	return g
}

// Validate checks that node IDs are non-empty and all edge endpoints exist.
func (g *Graph) Validate() error {
	if g == nil || len(g.Nodes) == 0 {
		return fmt.Errorf("%w: graph has no nodes", ErrInvalidGraph)
	}
	for id, n := range g.Nodes {
		if strings.TrimSpace(id) == "" || n == nil || strings.TrimSpace(n.ID) == "" {
			return fmt.Errorf("%w: node id cannot be empty", ErrInvalidGraph)
		}
		if n.ID != id {
			return fmt.Errorf("%w: node map key %q does not match node.ID %q", ErrInvalidGraph, id, n.ID)
		}
	}
	for _, edge := range g.Edges {
		if edge == nil {
			return fmt.Errorf("%w: nil edge", ErrInvalidEdge)
		}
		if _, ok := g.Nodes[edge.From]; !ok {
			return fmt.Errorf("%w: source node %q undefined", ErrInvalidEdge, edge.From)
		}
		if _, ok := g.Nodes[edge.To]; !ok {
			return fmt.Errorf("%w: target node %q undefined", ErrInvalidEdge, edge.To)
		}
	}
	return nil
}

// Attachment represents file/artifact metadata attached to a node input.
type Attachment struct {
	FileID      string    `json:"file_id"`
	Name        string    `json:"name"`
	Size        int64     `json:"size"`
	MimeType    string    `json:"mime_type,omitempty"`
	StoragePath string    `json:"storage_path,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// NodeAttempt captures a historical execution or suspension attempt snapshot for a node.
type NodeAttempt struct {
	Attempt       int            `json:"attempt"`
	Status        string         `json:"status"`
	Inputs        map[string]any `json:"inputs,omitempty"`
	Outputs       map[string]any `json:"outputs,omitempty"`
	HumanFeedback string         `json:"human_feedback,omitempty"`
	StartedAt     time.Time      `json:"started_at"`
	EndedAt       time.Time      `json:"ended_at"`
}

// NodeData captures the dynamic execution state of a single node in a workflow run.
type NodeData struct {
	NodeID             string           `json:"node_id"`
	Status             string           `json:"status"`
	Attempts           int              `json:"attempts,omitempty"`
	StartedAt          *time.Time       `json:"started_at,omitempty"`
	Inputs             map[string]any   `json:"inputs,omitempty"`
	Outputs            map[string]any   `json:"outputs,omitempty"`
	Attachments        []Attachment     `json:"attachments,omitempty"`
	PendingInteraction *InteractionSpec `json:"pending_interaction,omitempty"`
	History            []NodeAttempt    `json:"history,omitempty"`
	UpdatedAt          time.Time        `json:"updated_at"`
}

// EdgeTrace captures the runtime evaluation result of a directed graph edge.
type EdgeTrace struct {
	From      string    `json:"from"`
	To        string    `json:"to"`
	Condition string    `json:"condition,omitempty"`
	Taken     bool      `json:"taken"`
	UpdatedAt time.Time `json:"updated_at"`
}

// WorkflowState captures the dynamic execution snapshot of a workflow run.
type WorkflowState struct {
	RunID       string               `json:"run_id"`
	WorkflowID  string               `json:"workflow_id"`
	Status      string               `json:"status"`
	StepCount   int                  `json:"step_count,omitempty"`
	CurrentNode string               `json:"current_node,omitempty"`
	Nodes       map[string]*NodeData `json:"nodes"`
	EdgeTraces  []EdgeTrace          `json:"edge_traces,omitempty"`
	UpdatedAt   time.Time            `json:"updated_at"`
}

// NewWorkflowState initializes an empty WorkflowState container.
func NewWorkflowState(runID, workflowID string) *WorkflowState {
	return &WorkflowState{
		RunID:      runID,
		WorkflowID: workflowID,
		Status:     StatusPending,
		Nodes:      make(map[string]*NodeData),
		UpdatedAt:  time.Now().UTC(),
	}
}

// WorkflowRunMeta stores metadata and topology source for a workflow run.
type WorkflowRunMeta struct {
	ID           string     `json:"id"`
	WorkflowID   string     `json:"workflow_id"`
	Name         string     `json:"name"`
	Status       string     `json:"status"`
	GraphVersion int        `json:"graph_version,omitempty"`
	Graph        *Graph     `json:"graph,omitempty"`
	D2Source     string     `json:"d2_source,omitempty"`
	Fingerprint  string     `json:"fingerprint,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at"`
	EndedAt      *time.Time `json:"ended_at,omitempty"`
}

// ResumeRequest configures how a suspended or finished workflow run should resume or rewind.
type ResumeRequest struct {
	NodeID     string                    `json:"node_id,omitempty"`
	Approved   bool                      `json:"approved"`
	Comment    string                    `json:"comment,omitempty"`
	RewindTo   string                    `json:"rewind_to,omitempty"`
	Inputs     map[string]any            `json:"inputs,omitempty"`
	NodeInputs map[string]map[string]any `json:"node_inputs,omitempty"`
}
