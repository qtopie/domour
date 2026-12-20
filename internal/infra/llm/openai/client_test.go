package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/qtopie/domour/ark/schema"
)

func TestGenerate_TextReasoningToolsAndMultimodal(t *testing.T) {
	t.Parallel()

	var capturedAuth string
	var capturedBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Fatalf("path = %q, want /v1/chat/completions", r.URL.Path)
		}
		capturedAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"choices": [{
				"index": 0,
				"message": {
					"role": "assistant",
					"reasoning_content": "checking file",
					"content": "Calling tool",
					"tool_calls": [{
						"id": "call_1",
						"type": "function",
						"function": {"name": "read_file", "arguments": "{\"path\":\"main.go\"}"}
					}]
				},
				"finish_reason": "tool_calls"
			}],
			"usage": {"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15}
		}`))
	}))
	defer srv.Close()

	client, err := NewChatModel(t.Context(), &Config{
		APIKey:  "sk-secret-key",
		BaseURL: srv.URL + "/v1",
		Model:   "deepseek-reasoner",
	})
	if err != nil {
		t.Fatalf("NewChatModel error = %v", err)
	}

	imgURL := "https://example.com/a.png"
	b64 := "AAAA"
	input := []*schema.Message{
		{
			Role: schema.User,
			UserInputMultiContent: []schema.MessageInputPart{
				{Type: schema.ChatMessagePartTypeText, Text: "describe"},
				{Type: schema.ChatMessagePartTypeImageURL, Image: &schema.MessageInputImage{
					MessagePartCommon: schema.MessagePartCommon{URL: &imgURL},
					Detail:            schema.ImageURLDetailHigh,
				}},
				{Type: schema.ChatMessagePartTypeImageURL, Image: &schema.MessageInputImage{
					MessagePartCommon: schema.MessagePartCommon{Base64Data: &b64, MIMEType: "image/png"},
				}},
			},
		},
	}
	tools := []*schema.ToolInfo{
		{
			Name: "read_file",
			Desc: "Read file",
			ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
				"path": {Type: schema.String, Required: true},
			}),
		},
	}

	msg, err := client.Generate(t.Context(), input, schema.WithTools(tools))
	if err != nil {
		t.Fatalf("Generate error = %v", err)
	}
	if capturedAuth != "Bearer sk-secret-key" {
		t.Fatalf("Authorization = %q", capturedAuth)
	}
	if msg.ReasoningContent != "checking file" || msg.Content != "Calling tool" {
		t.Fatalf("unexpected msg content: %+v", msg)
	}
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Function.Name != "read_file" {
		t.Fatalf("ToolCalls = %+v", msg.ToolCalls)
	}
	if msg.ResponseMeta == nil || msg.ResponseMeta.FinishReason != "tool_calls" || msg.ResponseMeta.Usage.TotalTokens != 15 {
		t.Fatalf("ResponseMeta = %+v", msg.ResponseMeta)
	}

	reqMsgs := capturedBody["messages"].([]any)
	parts := reqMsgs[0].(map[string]any)["content"].([]any)
	if len(parts) != 3 {
		t.Fatalf("len(content parts) = %d, want 3", len(parts))
	}
	b64Part := parts[2].(map[string]any)["image_url"].(map[string]any)["url"].(string)
	if b64Part != "data:image/png;base64,AAAA" {
		t.Fatalf("base64 data url = %q", b64Part)
	}
}

func TestStream_LargeSSELineChunkedToolsAndUsage(t *testing.T) {
	t.Parallel()

	largeText := strings.Repeat("x", 96*1024) // > 64KB bufio.Scanner limit

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode stream request: %v", err)
		}
		if req["stream"] != true {
			t.Fatalf("stream = %v, want true", req["stream"])
		}
		so, _ := req["stream_options"].(map[string]any)
		if so == nil || so["include_usage"] != true {
			t.Fatalf("stream_options = %#v, want include_usage=true", req["stream_options"])
		}

		w.Header().Set("Content-Type", "text/event-stream")
		flusher, _ := w.(http.Flusher)

		send := func(line string) {
			_, _ = io.WriteString(w, line+"\n")
			if flusher != nil {
				flusher.Flush()
			}
		}

		send(`data: {"choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"step 1 "}}]}`)
		send(fmt.Sprintf(`data: {"choices":[{"index":0,"delta":{"content":%q}}]}`, largeText))
		send(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"c0","type":"function","function":{"name":"read_file","arguments":"{\"path\":"}}]}}]}`)
		send(`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a.go\"}"}},{"index":1,"id":"c1","type":"function","function":{"name":"list_dir","arguments":"{}"}}]}}]}`)
		send(`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)
		send(`data: {"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":25,"total_tokens":125}}`)
		send(`data: [DONE]`)
	}))
	defer srv.Close()

	client, err := NewChatModel(t.Context(), &Config{
		APIKey:  "sk-stream",
		BaseURL: srv.URL,
		Model:   "gpt-4o",
	})
	if err != nil {
		t.Fatalf("NewChatModel error = %v", err)
	}

	sr, err := client.Stream(t.Context(), []*schema.Message{schema.UserMessage("go")})
	if err != nil {
		t.Fatalf("Stream error = %v", err)
	}
	defer sr.Close()

	var chunks []*schema.Message
	for {
		chunk, recvErr := sr.Recv()
		if recvErr == io.EOF {
			break
		}
		if recvErr != nil {
			t.Fatalf("Recv error = %v", recvErr)
		}
		chunks = append(chunks, chunk)
	}

	merged, err := schema.ConcatMessages(chunks)
	if err != nil {
		t.Fatalf("ConcatMessages error = %v", err)
	}
	if merged.ReasoningContent != "step 1 " {
		t.Fatalf("ReasoningContent = %q", merged.ReasoningContent)
	}
	if len(merged.Content) != len(largeText) {
		t.Fatalf("len(Content) = %d, want %d", len(merged.Content), len(largeText))
	}
	if len(merged.ToolCalls) != 2 {
		t.Fatalf("len(ToolCalls) = %d, want 2", len(merged.ToolCalls))
	}
	if merged.ToolCalls[0].Function.Arguments != `{"path":"a.go"}` {
		t.Fatalf("ToolCalls[0] = %+v", merged.ToolCalls[0])
	}
	if merged.ToolCalls[1].Function.Name != "list_dir" {
		t.Fatalf("ToolCalls[1] = %+v", merged.ToolCalls[1])
	}
	if merged.ResponseMeta == nil || merged.ResponseMeta.FinishReason != "tool_calls" || merged.ResponseMeta.Usage.TotalTokens != 125 {
		t.Fatalf("ResponseMeta = %+v", merged.ResponseMeta)
	}
}

func TestAzureEndpointAndHeaders(t *testing.T) {
	t.Parallel()

	var gotPath, gotQuery, gotAPIKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotAPIKey = r.Header.Get("api-key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"azure-ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	client, err := NewChatModel(t.Context(), &Config{
		APIKey:     "az-key",
		BaseURL:    srv.URL,
		Model:      "gpt-4o-deploy",
		ByAzure:    true,
		APIVersion: "2024-06-01",
	})
	if err != nil {
		t.Fatalf("NewChatModel error = %v", err)
	}

	msg, err := client.Generate(t.Context(), []*schema.Message{schema.UserMessage("hi")})
	if err != nil {
		t.Fatalf("Generate error = %v", err)
	}
	if msg.Content != "azure-ok" {
		t.Fatalf("Content = %q, want azure-ok", msg.Content)
	}
	if gotPath != "/openai/deployments/gpt-4o-deploy/chat/completions" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotQuery != "api-version=2024-06-01" {
		t.Fatalf("query = %q", gotQuery)
	}
	if gotAPIKey != "az-key" {
		t.Fatalf("api-key header = %q", gotAPIKey)
	}
}

func TestHTTPErrorScrubsAPIKeyAndContextCancel(t *testing.T) {
	t.Parallel()

	const secret = "sk-very-secret-12345"
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"invalid key ` + secret + `","code":"invalid_api_key"}}`))
	}))
	defer errSrv.Close()

	client, err := NewChatModel(t.Context(), &Config{
		APIKey:  secret,
		BaseURL: errSrv.URL,
		Model:   "gpt-4o",
	})
	if err != nil {
		t.Fatalf("NewChatModel error = %v", err)
	}

	_, err = client.Generate(t.Context(), []*schema.Message{schema.UserMessage("hi")})
	if err == nil {
		t.Fatal("expected error for 401 response")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked API key: %v", err)
	}
	if !strings.Contains(err.Error(), "status 401") {
		t.Fatalf("expected status 401 in error, got: %v", err)
	}

	// Context cancellation during Stream
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer slowSrv.Close()

	slowClient, err := NewChatModel(t.Context(), &Config{
		APIKey:  secret,
		BaseURL: slowSrv.URL,
		Model:   "gpt-4o",
	})
	if err != nil {
		t.Fatalf("NewChatModel error = %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	sr, err := slowClient.Stream(ctx, []*schema.Message{schema.UserMessage("hi")})
	if err != nil {
		t.Fatalf("Stream error = %v", err)
	}
	defer sr.Close()

	first, err := sr.Recv()
	if err != nil || first.Content != "hi" {
		t.Fatalf("first Recv = (%+v, %v)", first, err)
	}
	cancel()

	done := make(chan error, 1)
	go func() {
		for {
			_, rErr := sr.Recv()
			if rErr != nil {
				done <- rErr
				return
			}
		}
	}()

	select {
	case rErr := <-done:
		if rErr == nil {
			t.Fatal("expected error or EOF after cancel")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not terminate after context cancellation")
	}
}

func TestMultiTurnReasoningContentAndDataURIPassthrough(t *testing.T) {
	t.Parallel()

	var capturedBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`))
	}))
	defer srv.Close()

	client, err := NewChatModel(t.Context(), &Config{
		APIKey:  "sk-test",
		BaseURL: srv.URL,
		Model:   "deepseek-reasoner",
	})
	if err != nil {
		t.Fatalf("NewChatModel error = %v", err)
	}

	alreadyPrefixed := "data:image/png;base64,BBBB"
	input := []*schema.Message{
		{
			Role: schema.User,
			UserInputMultiContent: []schema.MessageInputPart{
				{
					Type: schema.ChatMessagePartTypeImageURL,
					Image: &schema.MessageInputImage{
						MessagePartCommon: schema.MessagePartCommon{
							Base64Data: &alreadyPrefixed,
							MIMEType:   "image/png",
						},
					},
				},
			},
		},
		{
			Role:             schema.Assistant,
			ReasoningContent: "need to check tool",
			ToolCalls: []schema.ToolCall{
				{ID: "tc1", Type: "function", Function: schema.FunctionCall{Name: "ping", Arguments: "{}"}},
			},
		},
		schema.ToolMessage("pong", "tc1"),
	}

	if _, err := client.Generate(t.Context(), input); err != nil {
		t.Fatalf("Generate error = %v", err)
	}

	msgs := capturedBody["messages"].([]any)
	imgURL := msgs[0].(map[string]any)["content"].([]any)[0].(map[string]any)["image_url"].(map[string]any)["url"].(string)
	if imgURL != alreadyPrefixed {
		t.Fatalf("data URI was double-prefixed: got %q, want %q", imgURL, alreadyPrefixed)
	}
	if rc, _ := msgs[1].(map[string]any)["reasoning_content"].(string); rc != "need to check tool" {
		t.Fatalf("assistant reasoning_content = %q, want %q", rc, "need to check tool")
	}
}

func TestStream_EarlyReaderCloseCancelsHTTPRequest(t *testing.T) {
	t.Parallel()

	handlerDone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(handlerDone)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"first\"}}]}\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	client, err := NewChatModel(t.Context(), &Config{
		APIKey:  "sk-test",
		BaseURL: srv.URL,
		Model:   "gpt-4o",
	})
	if err != nil {
		t.Fatalf("NewChatModel error = %v", err)
	}

	sr, err := client.Stream(t.Context(), []*schema.Message{schema.UserMessage("hi")})
	if err != nil {
		t.Fatalf("Stream error = %v", err)
	}

	first, err := sr.Recv()
	if err != nil || first.Content != "first" {
		t.Fatalf("first Recv = (%+v, %v)", first, err)
	}
	sr.Close()

	select {
	case <-handlerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("early sr.Close() did not cancel upstream HTTP request promptly")
	}
}
