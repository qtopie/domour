package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/qtopie/domour/ark/schema"
)

const (
	defaultOpenAIBaseURL    = "https://api.openai.com/v1"
	defaultAzureAPIVersion  = "2024-06-01"
	maxErrorBodyBytes       = 4096
	sseReaderBufferBytes    = 64 * 1024
	defaultStreamChannelCap = 64
)

// Config configures the pure-Go OpenAI-compatible HTTP/SSE ChatModel client.
type Config struct {
	APIKey       string
	BaseURL      string
	Model        string
	ByAzure      bool
	APIVersion   string
	HTTPClient   *http.Client
	IncludeUsage *bool
}

// ChatModel implements schema.ChatModel against any OpenAI Chat Completions compatible endpoint.
type ChatModel struct {
	cfg          Config
	httpClient   *http.Client
	includeUsage bool
}

// NewChatModel constructs a stateless OpenAI-compatible ChatModel.
func NewChatModel(_ context.Context, cfg *Config) (*ChatModel, error) {
	if cfg == nil {
		return nil, errors.New("openai config is required")
	}

	copied := *cfg
	copied.APIKey = strings.TrimSpace(copied.APIKey)
	copied.BaseURL = strings.TrimSpace(copied.BaseURL)
	copied.Model = strings.TrimSpace(copied.Model)
	copied.APIVersion = strings.TrimSpace(copied.APIVersion)

	if copied.ByAzure {
		if copied.BaseURL == "" {
			return nil, errors.New("azure base URL is required")
		}
		if copied.APIVersion == "" {
			copied.APIVersion = defaultAzureAPIVersion
		}
	} else if copied.BaseURL == "" {
		copied.BaseURL = defaultOpenAIBaseURL
	}

	httpClient := copied.HTTPClient
	if httpClient == nil {
		httpClient = http.DefaultClient
	}

	includeUsage := true
	if copied.IncludeUsage != nil {
		includeUsage = *copied.IncludeUsage
	}

	return &ChatModel{
		cfg:          copied,
		httpClient:   httpClient,
		includeUsage: includeUsage,
	}, nil
}

// Generate performs a non-streaming chat completion request.
func (m *ChatModel) Generate(ctx context.Context, input []*schema.Message, opts ...schema.Option) (*schema.Message, error) {
	callOpts := schema.ApplyOptions(opts...)
	modelName := strings.TrimSpace(callOpts.Model)
	if modelName == "" {
		modelName = m.cfg.Model
	}

	resp, err := m.doRequest(ctx, modelName, input, callOpts, false)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read chat completion response: %w", err)
	}

	var parsed chatCompletionResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode chat completion response: %w", err)
	}
	if parsed.Error != nil {
		return nil, fmt.Errorf("openai-compatible API error: %s", m.scrubAPIKey(parsed.Error.Message))
	}
	if len(parsed.Choices) == 0 {
		return nil, errors.New("openai-compatible API returned no choices")
	}

	choice := parsed.Choices[0]
	role := schema.RoleType(choice.Message.Role)
	if role == "" {
		role = schema.Assistant
	}

	msg := &schema.Message{
		Role:             role,
		Content:          choice.Message.Content,
		ReasoningContent: choice.Message.ReasoningContent,
		ToolCalls:        convertWireToolCalls(choice.Message.ToolCalls),
	}
	if choice.FinishReason != "" || parsed.Usage != nil {
		msg.ResponseMeta = &schema.ResponseMeta{
			FinishReason: choice.FinishReason,
			Usage:        convertWireUsage(parsed.Usage),
		}
	}
	return msg, nil
}

// Stream performs a streaming Server-Sent Events (SSE) chat completion request.
func (m *ChatModel) Stream(ctx context.Context, input []*schema.Message, opts ...schema.Option) (*schema.StreamReader[*schema.Message], error) {
	callOpts := schema.ApplyOptions(opts...)
	modelName := strings.TrimSpace(callOpts.Model)
	if modelName == "" {
		modelName = m.cfg.Model
	}

	streamCtx, cancel := context.WithCancel(ctx)
	resp, err := m.doRequest(streamCtx, modelName, input, callOpts, true)
	if err != nil {
		cancel()
		return nil, err
	}

	sr, sw := schema.Pipe[*schema.Message](defaultStreamChannelCap)
	go func() {
		select {
		case <-sw.Done():
			cancel()
		case <-streamCtx.Done():
		}
	}()
	go m.readSSEStream(streamCtx, cancel, resp.Body, sw)
	return sr, nil
}

func (m *ChatModel) readSSEStream(ctx context.Context, cancel context.CancelFunc, body io.ReadCloser, sw *schema.StreamWriter[*schema.Message]) {
	defer cancel()
	defer body.Close()
	defer sw.Close()

	reader := bufio.NewReaderSize(body, sseReaderBufferBytes)
	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if strings.HasPrefix(trimmed, "data:") {
				payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if payload == "[DONE]" {
					return
				}
				if payload != "" {
					msg, stop, parseErr := m.parseSSEChunk(ctx, payload)
					if parseErr != nil {
						sw.Send(nil, parseErr)
						return
					}
					if msg != nil {
						if closed := sw.Send(msg, nil); closed {
							return
						}
					}
					if stop {
						return
					}
				}
			}
		}

		if readErr != nil {
			if readErr == io.EOF {
				return
			}
			if ctx.Err() != nil {
				sw.Send(nil, ctx.Err())
				return
			}
			sw.Send(nil, fmt.Errorf("read SSE stream: %w", readErr))
			return
		}
	}
}

func (m *ChatModel) parseSSEChunk(ctx context.Context, payload string) (*schema.Message, bool, error) {
	var chunk chatCompletionStreamResponse
	if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
		slog.WarnContext(ctx, "Skipping malformed SSE chunk from OpenAI-compatible endpoint", "error", err)
		return nil, false, nil
	}
	if chunk.Error != nil {
		return nil, true, fmt.Errorf("openai-compatible stream error: %s", m.scrubAPIKey(chunk.Error.Message))
	}

	msg := &schema.Message{}
	hasData := false

	if len(chunk.Choices) > 0 {
		choice := chunk.Choices[0]
		if choice.Delta.Role != "" {
			msg.Role = schema.RoleType(choice.Delta.Role)
		}
		if choice.Delta.Content != "" {
			msg.Content = choice.Delta.Content
			hasData = true
		}
		if choice.Delta.ReasoningContent != "" {
			msg.ReasoningContent = choice.Delta.ReasoningContent
			hasData = true
		}
		if len(choice.Delta.ToolCalls) > 0 {
			msg.ToolCalls = convertWireToolCalls(choice.Delta.ToolCalls)
			hasData = true
		}
		if choice.FinishReason != "" {
			msg.ResponseMeta = &schema.ResponseMeta{
				FinishReason: choice.FinishReason,
			}
			hasData = true
		}
	}

	if chunk.Usage != nil {
		if msg.ResponseMeta == nil {
			msg.ResponseMeta = &schema.ResponseMeta{}
		}
		msg.ResponseMeta.Usage = convertWireUsage(chunk.Usage)
		hasData = true
	}

	if !hasData {
		return nil, false, nil
	}
	if msg.Role == "" {
		msg.Role = schema.Assistant
	}
	return msg, false, nil
}

func (m *ChatModel) doRequest(ctx context.Context, modelName string, input []*schema.Message, callOpts schema.CallOptions, stream bool) (*http.Response, error) {
	payload, err := m.buildRequestPayload(modelName, input, callOpts, stream)
	if err != nil {
		return nil, fmt.Errorf("build chat completion request: %w", err)
	}

	rawBody, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal chat completion request: %w", err)
	}

	endpoint := m.endpointURL(modelName)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
	if err != nil {
		return nil, fmt.Errorf("create HTTP request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	if m.cfg.APIKey != "" {
		if m.cfg.ByAzure {
			req.Header.Set("api-key", m.cfg.APIKey)
		} else {
			req.Header.Set("Authorization", "Bearer "+m.cfg.APIKey)
		}
	}

	slog.DebugContext(ctx, "Sending OpenAI-compatible chat completion request",
		"endpoint", endpoint,
		"model", modelName,
		"stream", stream,
		"message_count", len(input),
		"tool_count", len(callOpts.Tools),
	)

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("send chat completion request: %w", m.scrubError(err))
	}

	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return nil, m.formatHTTPError(resp.StatusCode, errBody)
	}

	return resp, nil
}

func (m *ChatModel) endpointURL(modelName string) string {
	base := strings.TrimRight(m.cfg.BaseURL, "/")
	if m.cfg.ByAzure {
		return fmt.Sprintf("%s/openai/deployments/%s/chat/completions?api-version=%s",
			base,
			url.PathEscape(modelName),
			url.QueryEscape(m.cfg.APIVersion),
		)
	}
	if strings.HasSuffix(base, "/chat/completions") {
		return base
	}
	return base + "/chat/completions"
}

func (m *ChatModel) buildRequestPayload(modelName string, input []*schema.Message, callOpts schema.CallOptions, stream bool) (*chatCompletionRequest, error) {
	wireMsgs := make([]wireMessage, 0, len(input))
	for _, msg := range input {
		if msg == nil {
			continue
		}
		wm := wireMessage{
			Role:             string(msg.Role),
			ReasoningContent: msg.ReasoningContent,
			Name:             msg.Name,
			ToolCallID:       msg.ToolCallID,
		}
		if len(msg.UserInputMultiContent) > 0 {
			parts := make([]wireContentPart, 0, len(msg.UserInputMultiContent))
			for _, part := range msg.UserInputMultiContent {
				switch part.Type {
				case schema.ChatMessagePartTypeText:
					parts = append(parts, wireContentPart{
						Type: "text",
						Text: part.Text,
					})
				case schema.ChatMessagePartTypeImageURL:
					if part.Image == nil {
						continue
					}
					imgURL := resolvePartImageURL(part.Image)
					if imgURL == "" {
						continue
					}
					parts = append(parts, wireContentPart{
						Type: "image_url",
						ImageURL: &wireImageURL{
							URL:    imgURL,
							Detail: string(part.Image.Detail),
						},
					})
				}
			}
			wm.Content = parts
		} else if msg.Content != "" || len(msg.ToolCalls) == 0 {
			wm.Content = msg.Content
		}

		if len(msg.ToolCalls) > 0 {
			wm.ToolCalls = make([]wireToolCall, 0, len(msg.ToolCalls))
			for _, tc := range msg.ToolCalls {
				tcType := tc.Type
				if tcType == "" {
					tcType = "function"
				}
				wm.ToolCalls = append(wm.ToolCalls, wireToolCall{
					ID:   tc.ID,
					Type: tcType,
					Function: wireFunctionCall{
						Name:      tc.Function.Name,
						Arguments: tc.Function.Arguments,
					},
				})
			}
		}

		wireMsgs = append(wireMsgs, wm)
	}

	var wireTools []wireTool
	for _, t := range callOpts.Tools {
		if t == nil {
			continue
		}
		var params map[string]any
		if t.ParamsOneOf != nil {
			var err error
			params, err = t.ParamsOneOf.ToJSONSchema()
			if err != nil {
				return nil, fmt.Errorf("convert tool %q schema: %w", t.Name, err)
			}
		}
		if params == nil {
			params = map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			}
		}
		wireTools = append(wireTools, wireTool{
			Type: "function",
			Function: wireToolFunction{
				Name:        t.Name,
				Description: t.Desc,
				Parameters:  params,
			},
		})
	}

	req := &chatCompletionRequest{
		Model:       modelName,
		Messages:    wireMsgs,
		Tools:       wireTools,
		Temperature: callOpts.Temperature,
		MaxTokens:   callOpts.MaxTokens,
		Stream:      stream,
	}
	if stream && m.includeUsage {
		req.StreamOptions = &wireStreamOptions{IncludeUsage: true}
	}
	return req, nil
}

func resolvePartImageURL(img *schema.MessageInputImage) string {
	if img == nil {
		return ""
	}
	if img.URL != nil && strings.TrimSpace(*img.URL) != "" {
		return strings.TrimSpace(*img.URL)
	}
	if img.Base64Data != nil {
		b64 := strings.TrimSpace(*img.Base64Data)
		if b64 != "" {
			if strings.HasPrefix(b64, "data:") {
				return b64
			}
			mimeType := strings.TrimSpace(img.MIMEType)
			if mimeType == "" {
				mimeType = "application/octet-stream"
			}
			return fmt.Sprintf("data:%s;base64,%s", mimeType, b64)
		}
	}
	return ""
}

func (m *ChatModel) formatHTTPError(statusCode int, body []byte) error {
	var errResp struct {
		Error *wireAPIError `json:"error"`
	}
	summary := strings.TrimSpace(string(body))
	if json.Unmarshal(body, &errResp) == nil && errResp.Error != nil && strings.TrimSpace(errResp.Error.Message) != "" {
		summary = strings.TrimSpace(errResp.Error.Message)
		if errResp.Error.Code != nil {
			summary = fmt.Sprintf("%s (code=%v)", summary, errResp.Error.Code)
		}
	}
	summary = m.scrubAPIKey(summary)
	if summary == "" {
		summary = http.StatusText(statusCode)
	}
	return fmt.Errorf("openai-compatible API error (status %d): %s", statusCode, summary)
}

func (m *ChatModel) scrubAPIKey(s string) string {
	if m.cfg.APIKey == "" {
		return s
	}
	return strings.ReplaceAll(s, m.cfg.APIKey, "[REDACTED]")
}

func (m *ChatModel) scrubError(err error) error {
	if err == nil || m.cfg.APIKey == "" {
		return err
	}
	msg := err.Error()
	if !strings.Contains(msg, m.cfg.APIKey) {
		return err
	}
	return errors.New(m.scrubAPIKey(msg))
}

func convertWireToolCalls(in []wireToolCall) []schema.ToolCall {
	if len(in) == 0 {
		return nil
	}
	out := make([]schema.ToolCall, 0, len(in))
	for _, tc := range in {
		var idxPtr *int
		if tc.Index != nil {
			v := *tc.Index
			idxPtr = &v
		}
		out = append(out, schema.ToolCall{
			Index: idxPtr,
			ID:    tc.ID,
			Type:  tc.Type,
			Function: schema.FunctionCall{
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			},
		})
	}
	return out
}

func convertWireUsage(u *wireUsage) *schema.TokenUsage {
	if u == nil {
		return nil
	}
	return &schema.TokenUsage{
		PromptTokens:     u.PromptTokens,
		CompletionTokens: u.CompletionTokens,
		TotalTokens:      u.TotalTokens,
	}
}

type chatCompletionRequest struct {
	Model         string             `json:"model"`
	Messages      []wireMessage      `json:"messages"`
	Tools         []wireTool         `json:"tools,omitempty"`
	Temperature   *float32           `json:"temperature,omitempty"`
	MaxTokens     *int               `json:"max_tokens,omitempty"`
	Stream        bool               `json:"stream,omitempty"`
	StreamOptions *wireStreamOptions `json:"stream_options,omitempty"`
}

type wireStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type wireMessage struct {
	Role             string         `json:"role"`
	Content          any            `json:"content,omitempty"`
	ReasoningContent string         `json:"reasoning_content,omitempty"`
	Name             string         `json:"name,omitempty"`
	ToolCalls        []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string         `json:"tool_call_id,omitempty"`
}

type wireContentPart struct {
	Type     string        `json:"type"`
	Text     string        `json:"text,omitempty"`
	ImageURL *wireImageURL `json:"image_url,omitempty"`
}

type wireImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

type wireTool struct {
	Type     string           `json:"type"`
	Function wireToolFunction `json:"function"`
}

type wireToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

type wireToolCall struct {
	Index    *int             `json:"index,omitempty"`
	ID       string           `json:"id,omitempty"`
	Type     string           `json:"type,omitempty"`
	Function wireFunctionCall `json:"function"`
}

type wireFunctionCall struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

type wireUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type wireAPIError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    any    `json:"code"`
}

type wireResponseMessage struct {
	Role             string         `json:"role"`
	Content          string         `json:"content"`
	ReasoningContent string         `json:"reasoning_content"`
	ToolCalls        []wireToolCall `json:"tool_calls"`
}

type chatCompletionResponse struct {
	Choices []struct {
		Index        int                 `json:"index"`
		Message      wireResponseMessage `json:"message"`
		FinishReason string              `json:"finish_reason"`
	} `json:"choices"`
	Usage *wireUsage    `json:"usage"`
	Error *wireAPIError `json:"error"`
}

type chatCompletionStreamResponse struct {
	Choices []struct {
		Index        int                 `json:"index"`
		Delta        wireResponseMessage `json:"delta"`
		FinishReason string              `json:"finish_reason"`
	} `json:"choices"`
	Usage *wireUsage    `json:"usage"`
	Error *wireAPIError `json:"error"`
}
