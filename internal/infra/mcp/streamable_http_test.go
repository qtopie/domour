package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

func TestStreamableHTTPClient_JSONLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	prevProp := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	defer otel.SetTextMapPropagator(prevProp)

	traceID, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	spanID, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    traceID,
		SpanID:     spanID,
		TraceFlags: trace.FlagsSampled,
	})
	tracedCtx := trace.ContextWithSpanContext(ctx, sc)

	var deleteCalls atomic.Int32
	var seenNotif atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Errorf("missing Authorization header, got %q", got)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		if r.Method == http.MethodDelete {
			if got := r.Header.Get("Mcp-Session-Id"); got != "sess-123" {
				t.Errorf("DELETE missing Mcp-Session-Id, got %q", got)
			}
			deleteCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}

		if tp := r.Header.Get("traceparent"); !strings.Contains(tp, "4bf92f3577b34da6a3ce929d0e0e4736") {
			t.Errorf("expected W3C traceparent with traceID, got %q", tp)
		}

		if r.Method != http.MethodPost {
			t.Errorf("unexpected HTTP method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}

		var req JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}

		switch req.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "sess-123")
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: InitializeResult{
					ProtocolVersion: "2025-03-26",
					ServerInfo:      ImplementationInfo{Name: "wails3-app", Version: "1.0.0"},
				},
			})
		case "notifications/initialized":
			if got := r.Header.Get("Mcp-Session-Id"); got != "sess-123" {
				t.Errorf("notifications/initialized missing Mcp-Session-Id, got %q", got)
			}
			seenNotif.Store(true)
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			if got := r.Header.Get("Mcp-Session-Id"); got != "sess-123" {
				t.Errorf("tools/list missing Mcp-Session-Id, got %q", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: ListToolsResult{
					Tools: []ToolDefinition{
						{
							Name:        "windows_list",
							Description: "List active app windows",
						},
					},
				},
			})
		case "tools/call":
			if got := r.Header.Get("Mcp-Session-Id"); got != "sess-123" {
				t.Errorf("tools/call missing Mcp-Session-Id, got %q", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: CallToolResult{
					Content: []ContentBlock{{Type: "text", Text: "window-main"}},
				},
			})
		default:
			t.Errorf("unexpected method %q", req.Method)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewStreamableHTTPClient(srv.URL+"/mcp", map[string]string{
		"Authorization": "Bearer tok",
	})

	if err := client.Initialize(tracedCtx); err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	// Idempotent Initialize should not error
	if err := client.Initialize(tracedCtx); err != nil {
		t.Fatalf("second Initialize failed: %v", err)
	}
	if !seenNotif.Load() {
		t.Fatalf("expected notifications/initialized to be delivered")
	}

	tools, err := client.ListTools(tracedCtx)
	if err != nil {
		t.Fatalf("ListTools failed: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "windows_list" {
		t.Fatalf("unexpected tools: %+v", tools)
	}

	res, err := client.CallTool(tracedCtx, "windows_list", map[string]interface{}{"detail": true})
	if err != nil {
		t.Fatalf("CallTool failed: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Text != "window-main" {
		t.Fatalf("unexpected CallToolResult: %+v", res)
	}

	// Close must be idempotent and only send DELETE once.
	if err := client.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if got := deleteCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 DELETE call on Close, got %d", got)
	}
}

func TestStreamableHTTPClient_SSEResponseAndErrors(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		var req JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}

		switch req.Method {
		case "initialize":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Mcp-Session-Id", "sse-sess-1")
			w.WriteHeader(http.StatusOK)
			payload, _ := json.Marshal(JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  InitializeResult{ProtocolVersion: "2025-03-26"},
			})
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload)
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			// Emit an intermediate notification before the matching response.
			fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{\"progress\":50}}\n\n")
			payload, _ := json.Marshal(JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  ListToolsResult{Tools: []ToolDefinition{{Name: "dom_query"}}},
			})
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload)
		case "tools/call":
			var params CallToolParams
			rawParams, _ := json.Marshal(req.Params)
			_ = json.Unmarshal(rawParams, &params)
			if params.Name == "bad_status" {
				http.Error(w, "upstream overloaded", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			payload, _ := json.Marshal(JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &JSONRPCError{Code: -32602, Message: "invalid selector"},
			})
			fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload)
		}
	}))
	defer srv.Close()

	client := NewStreamableHTTPClient(srv.URL+"/mcp", nil)
	defer client.Close()

	if err := client.Initialize(ctx); err != nil {
		t.Fatalf("Initialize over SSE failed: %v", err)
	}

	tools, err := client.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools over SSE failed: %v", err)
	}
	if len(tools) != 1 || tools[0].Name != "dom_query" {
		t.Fatalf("unexpected tools from SSE stream: %+v", tools)
	}

	if _, err := client.CallTool(ctx, "dom_query", nil); err == nil || !strings.Contains(err.Error(), "-32602") || !strings.Contains(err.Error(), "invalid selector") {
		t.Fatalf("expected JSON-RPC -32602 error, got %v", err)
	}

	if _, err := client.CallTool(ctx, "bad_status", nil); err == nil || !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("expected HTTP 500 error, got %v", err)
	}
}
