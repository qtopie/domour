package schema

import "context"

// CallOptions stores per-request model invocation overrides.
type CallOptions struct {
	Tools       []*ToolInfo
	ToolsSet    bool
	Model       string
	Temperature *float32
	MaxTokens   *int
}

// Option configures a single ChatModel Generate or Stream call.
type Option func(*CallOptions)

// WithTools passes tool definitions for a single ChatModel call without mutating shared state.
func WithTools(tools []*ToolInfo) Option {
	var copied []*ToolInfo
	if len(tools) > 0 {
		copied = append([]*ToolInfo(nil), tools...)
	}
	return func(o *CallOptions) {
		o.Tools = copied
		o.ToolsSet = true
	}
}

// WithModel overrides the model name for a single ChatModel call.
func WithModel(model string) Option {
	return func(o *CallOptions) {
		o.Model = model
	}
}

// WithTemperature overrides the sampling temperature for a single ChatModel call.
func WithTemperature(t float32) Option {
	return func(o *CallOptions) {
		v := t
		o.Temperature = &v
	}
}

// WithMaxTokens overrides the maximum completion token limit for a single ChatModel call.
func WithMaxTokens(n int) Option {
	return func(o *CallOptions) {
		v := n
		o.MaxTokens = &v
	}
}

// ApplyOptions resolves functional call options into a CallOptions value.
func ApplyOptions(opts ...Option) CallOptions {
	var cfg CallOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

// ChatModel defines Domour's stateless model invocation contract.
type ChatModel interface {
	Generate(ctx context.Context, input []*Message, opts ...Option) (*Message, error)
	Stream(ctx context.Context, input []*Message, opts ...Option) (*StreamReader[*Message], error)
}

// ToolBinder is an optional stateful tool-binding extension implemented by wrappers or mocks.
type ToolBinder interface {
	BindTools(tools []*ToolInfo) error
}
