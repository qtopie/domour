package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
)

const (
	streamableHTTPProtocolVersion = "2025-03-26"
	mcpSessionIDHeader            = "Mcp-Session-Id"
	mcpProtocolVersionHeader      = "MCP-Protocol-Version"
	maxErrorSnippetBytes          = 4096
	maxSSEScanTokenBytes          = 4 * 1024 * 1024
)

// StreamableHTTPClient implements the MCP Client interface over the Streamable HTTP (2025-03-26) transport.
type StreamableHTTPClient struct {
	endpointURL string
	headers     map[string]string
	httpClient  *http.Client

	mu              sync.RWMutex
	sessionID       string
	protocolVersion string
	initialized     bool
	closed          bool

	nextID    int64
	closeOnce sync.Once
}

// NewStreamableHTTPClient creates a new MCP Streamable HTTP client targeting endpointURL with optional custom HTTP headers.
func NewStreamableHTTPClient(endpointURL string, headers map[string]string) *StreamableHTTPClient {
	var clonedHeaders map[string]string
	if len(headers) > 0 {
		clonedHeaders = make(map[string]string, len(headers))
		for k, v := range headers {
			if trimmedKey := strings.TrimSpace(k); trimmedKey != "" {
				clonedHeaders[trimmedKey] = strings.TrimSpace(v)
			}
		}
	}
	return &StreamableHTTPClient{
		endpointURL: strings.TrimSpace(endpointURL),
		headers:     clonedHeaders,
		httpClient:  &http.Client{Timeout: 30 * time.Second},
	}
}

// Initialize performs the Streamable HTTP initialize handshake and sends notifications/initialized.
func (c *StreamableHTTPClient) Initialize(ctx context.Context) error {
	c.mu.RLock()
	if c.closed {
		c.mu.RUnlock()
		return fmt.Errorf("mcp streamable-http client closed")
	}
	if c.initialized {
		c.mu.RUnlock()
		return nil
	}
	c.mu.RUnlock()

	req := JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      atomic.AddInt64(&c.nextID, 1),
		Method:  "initialize",
		Params: InitializeParams{
			ProtocolVersion: streamableHTTPProtocolVersion,
			Capabilities:    ClientCapabilities{},
			ClientInfo: ImplementationInfo{
				Name:    "domour",
				Version: "1.0.0",
			},
		},
	}

	rpcResp, err := c.doPost(ctx, req, true)
	if err != nil {
		return fmt.Errorf("streamable-http initialize: %w", err)
	}

	negotiatedVersion := streamableHTTPProtocolVersion
	if rpcResp != nil && rpcResp.Result != nil {
		var initRes InitializeResult
		if err := decodeRPCResult(rpcResp.Result, &initRes); err == nil && strings.TrimSpace(initRes.ProtocolVersion) != "" {
			negotiatedVersion = strings.TrimSpace(initRes.ProtocolVersion)
		}
	}

	c.mu.Lock()
	c.protocolVersion = negotiatedVersion
	c.mu.Unlock()

	notif := JSONRPCRequest{
		JSONRPC: "2.0",
		Method:  "notifications/initialized",
	}
	if _, err := c.doPost(ctx, notif, false); err != nil {
		return fmt.Errorf("streamable-http notifications/initialized: %w", err)
	}

	c.mu.Lock()
	c.initialized = true
	c.mu.Unlock()
	return nil
}

// ListTools lists all tools exposed by the Streamable HTTP MCP server.
func (c *StreamableHTTPClient) ListTools(ctx context.Context) ([]ToolDefinition, error) {
	req := JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      atomic.AddInt64(&c.nextID, 1),
		Method:  "tools/list",
	}
	rpcResp, err := c.doPost(ctx, req, true)
	if err != nil {
		return nil, fmt.Errorf("list tools: %w", err)
	}

	var result ListToolsResult
	if rpcResp.Result != nil {
		if err := decodeRPCResult(rpcResp.Result, &result); err != nil {
			return nil, fmt.Errorf("unmarshal list tools result: %w", err)
		}
	}
	return result.Tools, nil
}

// CallTool invokes a named tool on the Streamable HTTP MCP server.
func (c *StreamableHTTPClient) CallTool(ctx context.Context, name string, arguments map[string]interface{}) (*CallToolResult, error) {
	req := JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      atomic.AddInt64(&c.nextID, 1),
		Method:  "tools/call",
		Params: CallToolParams{
			Name:      name,
			Arguments: arguments,
		},
	}
	rpcResp, err := c.doPost(ctx, req, true)
	if err != nil {
		return nil, fmt.Errorf("call tool %s: %w", name, err)
	}

	var result CallToolResult
	if rpcResp.Result != nil {
		if err := decodeRPCResult(rpcResp.Result, &result); err != nil {
			return nil, fmt.Errorf("unmarshal call tool result: %w", err)
		}
	}
	return &result, nil
}

// Close sends a best-effort DELETE to terminate the MCP session and closes idle HTTP connections.
func (c *StreamableHTTPClient) Close() error {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		sessionID := c.sessionID
		c.closed = true
		c.initialized = false
		c.mu.Unlock()

		if sessionID != "" && c.endpointURL != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.endpointURL, nil); err == nil {
				c.applyCommonHeaders(ctx, req, sessionID, "")
				if resp, err := c.httpClient.Do(req); err == nil {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorSnippetBytes))
					_ = resp.Body.Close()
				}
			}
		}

		c.httpClient.CloseIdleConnections()
	})
	return nil
}

func (c *StreamableHTTPClient) applyCommonHeaders(ctx context.Context, req *http.Request, sessionID, protocolVersion string) {
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	if sessionID != "" {
		req.Header.Set(mcpSessionIDHeader, sessionID)
	}
	if protocolVersion != "" {
		req.Header.Set(mcpProtocolVersionHeader, protocolVersion)
	}
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(req.Header))
}

func (c *StreamableHTTPClient) doPost(ctx context.Context, payload JSONRPCRequest, expectResponse bool) (*JSONRPCResponse, error) {
	c.mu.RLock()
	closed := c.closed
	sessionID := c.sessionID
	protocolVersion := c.protocolVersion
	c.mu.RUnlock()

	if closed {
		return nil, fmt.Errorf("mcp streamable-http client closed")
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal request %s: %w", payload.Method, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpointURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("create request %s: %w", payload.Method, err)
	}
	c.applyCommonHeaders(ctx, req, sessionID, protocolVersion)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if sid := strings.TrimSpace(resp.Header.Get(mcpSessionIDHeader)); sid != "" {
		c.mu.Lock()
		c.sessionID = sid
		c.mu.Unlock()
	}

	if resp.StatusCode >= http.StatusBadRequest {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorSnippetBytes))
		return nil, fmt.Errorf("mcp streamable-http %s returned status %d: %s", payload.Method, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}

	if !expectResponse {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorSnippetBytes))
		return nil, nil
	}

	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent {
		return nil, fmt.Errorf("mcp streamable-http %s returned empty response (status %d)", payload.Method, resp.StatusCode)
	}

	targetID := NormalizeID(payload.ID)
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))

	var rpcResp *JSONRPCResponse
	if strings.Contains(contentType, "text/event-stream") {
		rpcResp, err = parseSSERPCResponse(resp.Body, targetID)
	} else {
		rpcResp, err = parseJSONRPCResponse(resp.Body, targetID)
	}
	if err != nil {
		return nil, err
	}

	if rpcResp.Error != nil {
		return nil, fmt.Errorf("mcp error (%d): %s", rpcResp.Error.Code, rpcResp.Error.Message)
	}
	return rpcResp, nil
}

func parseJSONRPCResponse(r io.Reader, targetID string) (*JSONRPCResponse, error) {
	body, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty json-rpc response body")
	}

	if trimmed[0] == '[' {
		var batch []JSONRPCResponse
		if err := json.Unmarshal(trimmed, &batch); err != nil {
			return nil, fmt.Errorf("decode json-rpc batch response: %w", err)
		}
		for i := range batch {
			if batch[i].ID != nil && NormalizeID(batch[i].ID) == targetID {
				return &batch[i], nil
			}
		}
		return nil, fmt.Errorf("matching response id %q not found in batch", targetID)
	}

	var single JSONRPCResponse
	if err := json.Unmarshal(trimmed, &single); err != nil {
		return nil, fmt.Errorf("decode json-rpc response: %w", err)
	}
	if targetID != "" && single.ID != nil && NormalizeID(single.ID) != targetID {
		return nil, fmt.Errorf("response id mismatch: got %q, want %q", NormalizeID(single.ID), targetID)
	}
	return &single, nil
}

func parseSSERPCResponse(r io.Reader, targetID string) (*JSONRPCResponse, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), maxSSEScanTokenBytes)

	var dataLines []string
	flushEvent := func() (*JSONRPCResponse, bool, error) {
		if len(dataLines) == 0 {
			return nil, false, nil
		}
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = nil
		if payload == "" {
			return nil, false, nil
		}

		// Fast check if this event is a JSON-RPC notification (no ID) or mismatched ID.
		trimmed := []byte(payload)
		if len(trimmed) > 0 && trimmed[0] == '[' {
			var batch []JSONRPCResponse
			if err := json.Unmarshal(trimmed, &batch); err != nil {
				return nil, false, nil
			}
			for i := range batch {
				if batch[i].ID != nil && NormalizeID(batch[i].ID) == targetID {
					return &batch[i], true, nil
				}
			}
			return nil, false, nil
		}

		var candidate JSONRPCResponse
		if err := json.Unmarshal(trimmed, &candidate); err != nil {
			return nil, false, nil
		}
		if candidate.ID == nil || NormalizeID(candidate.ID) != targetID {
			return nil, false, nil
		}
		return &candidate, true, nil
	}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			if resp, matched, err := flushEvent(); err != nil {
				return nil, err
			} else if matched {
				return resp, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "data:") {
			val := strings.TrimPrefix(line, "data:")
			val = strings.TrimPrefix(val, " ")
			dataLines = append(dataLines, val)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read sse response stream: %w", err)
	}
	if resp, matched, err := flushEvent(); err != nil {
		return nil, err
	} else if matched {
		return resp, nil
	}

	return nil, fmt.Errorf("sse stream ended without response for id %q", targetID)
}

func decodeRPCResult(raw interface{}, target interface{}) error {
	bytesData, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(bytesData, target)
}
