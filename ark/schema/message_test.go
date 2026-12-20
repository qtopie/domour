package schema

import "testing"

func intPtr(v int) *int { return &v }

func TestConcatMessages(t *testing.T) {
	t.Parallel()

	chunks := []*Message{
		nil,
		{Role: Assistant, ReasoningContent: "Let me "},
		{Role: Assistant, ReasoningContent: "think.", Content: "Hello "},
		{
			Role:    Assistant,
			Content: "world!",
			ToolCalls: []ToolCall{
				{
					Index: intPtr(0),
					ID:    "call_1",
					Type:  "function",
					Function: FunctionCall{
						Name:      "read_file",
						Arguments: `{"path":`,
					},
				},
			},
		},
		{
			Role: Assistant,
			ToolCalls: []ToolCall{
				{
					Index: intPtr(0),
					Function: FunctionCall{
						Arguments: `"a.go"}`,
					},
				},
				{
					Index: intPtr(1),
					ID:    "call_2",
					Type:  "function",
					Function: FunctionCall{
						Name:      "list_dir",
						Arguments: `{}`,
					},
				},
			},
			ResponseMeta: &ResponseMeta{FinishReason: "tool_calls"},
		},
		{
			ResponseMeta: &ResponseMeta{
				Usage: &TokenUsage{
					PromptTokens:     12,
					CompletionTokens: 8,
					TotalTokens:      20,
				},
			},
		},
	}

	got, err := ConcatMessages(chunks)
	if err != nil {
		t.Fatalf("ConcatMessages error = %v", err)
	}
	if got.Role != Assistant {
		t.Fatalf("Role = %q, want %q", got.Role, Assistant)
	}
	if got.ReasoningContent != "Let me think." {
		t.Fatalf("ReasoningContent = %q, want %q", got.ReasoningContent, "Let me think.")
	}
	if got.Content != "Hello world!" {
		t.Fatalf("Content = %q, want %q", got.Content, "Hello world!")
	}
	if len(got.ToolCalls) != 2 {
		t.Fatalf("len(ToolCalls) = %d, want 2", len(got.ToolCalls))
	}
	if got.ToolCalls[0].ID != "call_1" || got.ToolCalls[0].Function.Name != "read_file" || got.ToolCalls[0].Function.Arguments != `{"path":"a.go"}` {
		t.Fatalf("ToolCalls[0] = %+v", got.ToolCalls[0])
	}
	if got.ToolCalls[1].ID != "call_2" || got.ToolCalls[1].Function.Name != "list_dir" || got.ToolCalls[1].Function.Arguments != `{}` {
		t.Fatalf("ToolCalls[1] = %+v", got.ToolCalls[1])
	}
	if got.ResponseMeta == nil || got.ResponseMeta.FinishReason != "tool_calls" {
		t.Fatalf("FinishReason = %+v, want tool_calls", got.ResponseMeta)
	}
	if got.ResponseMeta.Usage == nil || got.ResponseMeta.Usage.TotalTokens != 20 {
		t.Fatalf("Usage = %+v, want TotalTokens=20", got.ResponseMeta.Usage)
	}
}

func TestConcatMessages_EmptyOrAllNil(t *testing.T) {
	t.Parallel()

	if _, err := ConcatMessages(nil); err == nil {
		t.Fatal("expected error for nil slice")
	}
	if _, err := ConcatMessages([]*Message{nil, nil}); err == nil {
		t.Fatal("expected error for all-nil slice")
	}
}

func TestConcatMessages_UnindexedToolCalls(t *testing.T) {
	t.Parallel()

	got, err := ConcatMessages([]*Message{
		{ToolCalls: []ToolCall{{ID: "tc1", Type: "function", Function: FunctionCall{Name: "grep", Arguments: `{"a":`}}}},
		{ToolCalls: []ToolCall{{ID: "tc1", Function: FunctionCall{Arguments: `1}`}}}},
	})
	if err != nil {
		t.Fatalf("ConcatMessages error = %v", err)
	}
	if len(got.ToolCalls) != 1 || got.ToolCalls[0].Function.Arguments != `{"a":1}` {
		t.Fatalf("ToolCalls = %+v", got.ToolCalls)
	}
}
