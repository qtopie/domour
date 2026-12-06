package tool

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/qtopie/domour/internal/config"
	"github.com/qtopie/domour/internal/infra/mcp"
)

func TestResolveMCPServerTypeAndValidation(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.MCPServerConfig
		want string
	}{
		{
			name: "explicit streamable-http",
			cfg:  config.MCPServerConfig{Type: "streamable-http", URL: "http://127.0.0.1:9099/mcp"},
			want: "streamable-http",
		},
		{
			name: "alias http",
			cfg:  config.MCPServerConfig{Type: "HTTP", URL: "http://127.0.0.1:9099/mcp"},
			want: "streamable-http",
		},
		{
			name: "alias streamable_http",
			cfg:  config.MCPServerConfig{Type: " streamable_http ", URL: "http://127.0.0.1:9099/custom"},
			want: "streamable-http",
		},
		{
			name: "url only /mcp infers streamable-http",
			cfg:  config.MCPServerConfig{URL: "http://127.0.0.1:9099/mcp"},
			want: "streamable-http",
		},
		{
			name: "url only /sse infers sse",
			cfg:  config.MCPServerConfig{URL: "http://127.0.0.1:8080/sse/"},
			want: "sse",
		},
		{
			name: "command only infers stdio",
			cfg:  config.MCPServerConfig{Command: "wails3", Args: []string{"mcp"}},
			want: "stdio",
		},
		{
			name: "empty config",
			cfg:  config.MCPServerConfig{},
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveMCPServerType(tc.cfg); got != tc.want {
				t.Fatalf("ResolveMCPServerType(%+v) = %q, want %q", tc.cfg, got, tc.want)
			}
		})
	}

	// Verify empty-command stdio config is gracefully skipped during LoadMCPServers without error.
	domourHome := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("DOMOUR_HOME", domourHome)
	t.Chdir(workDir)

	agentsDir := filepath.Join(workDir, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatalf("mkdir .agents: %v", err)
	}
	cfgJSON := `{"mcpServers":{"broken-stdio":{"type":"stdio","command":""}}}`
	if err := os.WriteFile(filepath.Join(agentsDir, "mcp_config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatalf("write mcp_config.json: %v", err)
	}

	mgr := NewManager(WithCleanupInterval(0))
	defer mgr.Close()

	if err := mgr.LoadMCPServers(context.Background()); err != nil {
		t.Fatalf("LoadMCPServers failed on empty-command stdio: %v", err)
	}
	if infos := mgr.List(); len(infos) != 0 {
		t.Fatalf("expected 0 registered tools for broken-stdio, got %+v", infos)
	}
}

func TestLoadMCPServers_StreamableHTTPAndOfflineResilience(t *testing.T) {
	domourHome := t.TempDir()
	workDir := t.TempDir()
	t.Setenv("DOMOUR_HOME", domourHome)
	t.Chdir(workDir)

	// Allocate and immediately close a listener to get a guaranteed unreachable localhost port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen temp port: %v", err)
	}
	deadAddr := ln.Addr().String()
	_ = ln.Close()

	liveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var req mcp.JSONRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode mcp req: %v", err)
		}
		switch req.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "live-sess-1")
			_ = json.NewEncoder(w).Encode(mcp.JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result:  mcp.InitializeResult{ProtocolVersion: "2025-03-26"},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(mcp.JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: mcp.ListToolsResult{
					Tools: []mcp.ToolDefinition{
						{
							Name:        "ping_window",
							Description: "Ping active Wails window",
							InputSchema: map[string]interface{}{
								"type": "object",
								"properties": map[string]interface{}{
									"target": map[string]interface{}{"type": "string"},
								},
							},
						},
					},
				},
			})
		case "tools/call":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(mcp.JSONRPCResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Result: mcp.CallToolResult{
					Content: []mcp.ContentBlock{{Type: "text", Text: "pong-window"}},
				},
			})
		}
	}))
	defer liveSrv.Close()

	agentsDir := filepath.Join(workDir, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatalf("mkdir .agents: %v", err)
	}
	mcpJSON := map[string]interface{}{
		"mcpServers": map[string]interface{}{
			"wails3-app": map[string]interface{}{
				"url": liveSrv.URL + "/mcp",
			},
			"offline-app": map[string]interface{}{
				"url": "http://" + deadAddr + "/mcp",
			},
		},
	}
	raw, _ := json.Marshal(mcpJSON)
	if err := os.WriteFile(filepath.Join(agentsDir, "mcp_config.json"), raw, 0o600); err != nil {
		t.Fatalf("write mcp_config.json: %v", err)
	}

	mgr := NewManager(WithCleanupInterval(0))
	defer mgr.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := mgr.LoadMCPServers(ctx); err != nil {
		t.Fatalf("LoadMCPServers should skip unreachable endpoint gracefully, got err: %v", err)
	}

	res, err := mgr.Execute(ctx, Command{
		ID:     "cmd-mcp-1",
		Action: "wails3-app.ping_window",
		Input:  map[string]interface{}{"target": "main"},
	})
	if err != nil {
		t.Fatalf("Execute wails3-app.ping_window failed: %v", err)
	}
	if res.Observation != "pong-window" {
		t.Fatalf("unexpected observation %q, want %q", res.Observation, "pong-window")
	}
}
