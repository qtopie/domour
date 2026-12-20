package schema

import (
	"errors"
	"sort"
	"strings"
)

// RoleType represents the role of a chat message participant.
type RoleType string

const (
	System    RoleType = "system"
	User      RoleType = "user"
	Assistant RoleType = "assistant"
	Tool      RoleType = "tool"
)

// ChatMessagePartType identifies the content type of a multimodal message part.
type ChatMessagePartType string

const (
	ChatMessagePartTypeText     ChatMessagePartType = "text"
	ChatMessagePartTypeImageURL ChatMessagePartType = "image_url"
)

// ImageURLDetail controls image resolution detail hints sent to vision models.
type ImageURLDetail string

const (
	ImageURLDetailAuto ImageURLDetail = "auto"
	ImageURLDetailLow  ImageURLDetail = "low"
	ImageURLDetailHigh ImageURLDetail = "high"
)

// MessagePartCommon stores common media locator fields for multimodal parts.
type MessagePartCommon struct {
	URL        *string `json:"url,omitempty"`
	Base64Data *string `json:"base64data,omitempty"`
	MIMEType   string  `json:"mime_type,omitempty"`
}

// MessageInputImage describes an image input part.
type MessageInputImage struct {
	MessagePartCommon
	Detail ImageURLDetail `json:"detail,omitempty"`
}

// MessageInputPart represents a single multimodal part in a user message.
type MessageInputPart struct {
	Type  ChatMessagePartType `json:"type"`
	Text  string              `json:"text,omitempty"`
	Image *MessageInputImage  `json:"image,omitempty"`
}

// FunctionCall holds the function name and JSON-encoded arguments for a tool call.
type FunctionCall struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

// ToolCall represents a model-requested tool invocation or streamed delta chunk.
type ToolCall struct {
	Index    *int         `json:"index,omitempty"`
	ID       string       `json:"id,omitempty"`
	Type     string       `json:"type,omitempty"`
	Function FunctionCall `json:"function"`
}

// TokenUsage records token counts reported by a model provider.
type TokenUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// ResponseMeta captures completion metadata and token usage for a model response.
type ResponseMeta struct {
	FinishReason string      `json:"finish_reason,omitempty"`
	Usage        *TokenUsage `json:"usage,omitempty"`
}

// Message is Domour's native neutral message structure for LLM conversations.
type Message struct {
	Role                  RoleType           `json:"role"`
	Content               string             `json:"content,omitempty"`
	ReasoningContent      string             `json:"reasoning_content,omitempty"`
	UserInputMultiContent []MessageInputPart `json:"user_input_multi_content,omitempty"`
	Name                  string             `json:"name,omitempty"`
	ToolCalls             []ToolCall         `json:"tool_calls,omitempty"`
	ToolCallID            string             `json:"tool_call_id,omitempty"`
	ToolName              string             `json:"tool_name,omitempty"`
	ResponseMeta          *ResponseMeta      `json:"response_meta,omitempty"`
	Extra                 map[string]any     `json:"extra,omitempty"`
}

// SystemMessage constructs a system message.
func SystemMessage(content string) *Message {
	return &Message{
		Role:    System,
		Content: content,
	}
}

// UserMessage constructs a user message.
func UserMessage(content string) *Message {
	return &Message{
		Role:    User,
		Content: content,
	}
}

// AssistantMessage constructs an assistant message with optional tool calls.
func AssistantMessage(content string, toolCalls []ToolCall) *Message {
	var copiedCalls []ToolCall
	if len(toolCalls) > 0 {
		copiedCalls = append([]ToolCall(nil), toolCalls...)
	}
	return &Message{
		Role:      Assistant,
		Content:   content,
		ToolCalls: copiedCalls,
	}
}

// ToolMessage constructs a tool execution result message.
func ToolMessage(content, toolCallID string) *Message {
	return &Message{
		Role:       Tool,
		Content:    content,
		ToolCallID: toolCallID,
	}
}

// ConcatMessages merges a sequence of streamed message chunks into a single Message.
func ConcatMessages(msgs []*Message) (*Message, error) {
	var (
		nonNilCount   int
		contentBuf    strings.Builder
		reasoningBuf  strings.Builder
		role          RoleType
		name          string
		toolCallID    string
		toolName      string
		finishReason  string
		usage         *TokenUsage
		indexedCalls  = make(map[int]*ToolCall)
		unindexedList []*ToolCall
		unindexedByID = make(map[string]*ToolCall)
	)

	for _, msg := range msgs {
		if msg == nil {
			continue
		}
		nonNilCount++

		if msg.Role != "" {
			role = msg.Role
		}
		if msg.Name != "" {
			name = msg.Name
		}
		if msg.ToolCallID != "" {
			toolCallID = msg.ToolCallID
		}
		if msg.ToolName != "" {
			toolName = msg.ToolName
		}

		if msg.Content != "" {
			contentBuf.WriteString(msg.Content)
		}
		if msg.ReasoningContent != "" {
			reasoningBuf.WriteString(msg.ReasoningContent)
		}

		for _, tc := range msg.ToolCalls {
			if tc.Index != nil {
				idx := *tc.Index
				bucket, exists := indexedCalls[idx]
				if !exists {
					idxCopy := idx
					bucket = &ToolCall{Index: &idxCopy}
					indexedCalls[idx] = bucket
				}
				mergeToolCall(bucket, tc)
				continue
			}

			if tc.ID != "" {
				if existing, ok := unindexedByID[tc.ID]; ok {
					mergeToolCall(existing, tc)
					continue
				}
			}

			copied := tc
			unindexedList = append(unindexedList, &copied)
			if copied.ID != "" {
				unindexedByID[copied.ID] = &copied
			}
		}

		if msg.ResponseMeta != nil {
			if msg.ResponseMeta.FinishReason != "" {
				finishReason = msg.ResponseMeta.FinishReason
			}
			if msg.ResponseMeta.Usage != nil {
				u := *msg.ResponseMeta.Usage
				usage = &u
			}
		}
	}

	if nonNilCount == 0 {
		return nil, errors.New("no messages to concat")
	}

	if role == "" {
		role = Assistant
	}

	var mergedToolCalls []ToolCall
	if len(indexedCalls) > 0 {
		indices := make([]int, 0, len(indexedCalls))
		for idx := range indexedCalls {
			indices = append(indices, idx)
		}
		sort.Ints(indices)
		for _, idx := range indices {
			mergedToolCalls = append(mergedToolCalls, *indexedCalls[idx])
		}
	}
	for _, tc := range unindexedList {
		mergedToolCalls = append(mergedToolCalls, *tc)
	}

	var meta *ResponseMeta
	if finishReason != "" || usage != nil {
		meta = &ResponseMeta{
			FinishReason: finishReason,
			Usage:        usage,
		}
	}

	return &Message{
		Role:             role,
		Content:          contentBuf.String(),
		ReasoningContent: reasoningBuf.String(),
		Name:             name,
		ToolCalls:        mergedToolCalls,
		ToolCallID:       toolCallID,
		ToolName:         toolName,
		ResponseMeta:     meta,
	}, nil
}

func mergeToolCall(dst *ToolCall, src ToolCall) {
	if dst.ID == "" && src.ID != "" {
		dst.ID = src.ID
	}
	if dst.Type == "" && src.Type != "" {
		dst.Type = src.Type
	}
	if src.Function.Name != "" {
		if dst.Function.Name == "" {
			dst.Function.Name = src.Function.Name
		} else if dst.Function.Name != src.Function.Name {
			dst.Function.Name += src.Function.Name
		}
	}
	if src.Function.Arguments != "" {
		dst.Function.Arguments += src.Function.Arguments
	}
}
