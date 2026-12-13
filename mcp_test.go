package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMultipleMCPServersDiscoverAndRouteSameNamedTools(t *testing.T) {
	var calls [2]atomic.Int32
	var endpoints []string
	for index := range calls {
		server := mcp.NewServer(&mcp.Implementation{Name: "server", Version: "1"}, nil)
		mcp.AddTool(server, &mcp.Tool{Name: "ping"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			calls[index].Add(1)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
		})
		httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
		defer httpServer.Close()
		endpoints = append(endpoints, httpServer.URL)
	}
	cfg := defaultConfig()
	cfg.MCPServers = []MCPServerConfig{{Name: "first", URL: endpoints[0]}, {Name: "second", URL: endpoints[1]}}
	manager := newMCPManager()
	defer manager.Close()
	report := manager.Connect(context.Background(), cfg)
	if report.Servers != 2 || report.Tools != 2 || len(report.Warnings) != 0 {
		t.Fatalf("connect = %+v", report)
	}
	for _, name := range []string{"first__ping", "second__ping"} {
		if _, _, err := manager.Call(context.Background(), name, map[string]any{}); err != nil {
			t.Fatal(err)
		}
	}
	if calls[0].Load() != 1 || calls[1].Load() != 1 {
		t.Fatal("same-named tools were routed to the wrong server")
	}
	cfg.LLMMaxTools = 1
	report = manager.Connect(context.Background(), cfg)
	if report.Servers != 2 || report.Tools != 2 || len(report.Warnings) != 0 {
		t.Fatalf("catalog discovery = %+v", report)
	}
	page, selected, err := manager.searchTools("ping", 0, cfg.LLMMaxTools)
	if err != nil || len(page.Results) != 1 || !page.HasMore || len(selected) != 1 {
		t.Fatalf("bounded search = %+v, selected=%d, error=%v", page, len(selected), err)
	}
}

func TestConnectMissingKeepsWorkingSessionsAndAddsLateServer(t *testing.T) {
	makeServer := func(toolName string) *mcp.Server {
		server := mcp.NewServer(&mcp.Implementation{Name: toolName, Version: "1"}, nil)
		mcp.AddTool(server, &mcp.Tool{Name: toolName}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
		})
		return server
	}
	firstServer := makeServer("first_tool")
	first := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return firstServer }, nil))
	defer first.Close()

	var secondAvailable atomic.Bool
	secondServer := makeServer("second_tool")
	secondHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return secondServer }, nil)
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !secondAvailable.Load() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		secondHandler.ServeHTTP(w, r)
	}))
	defer second.Close()

	cfg := defaultConfig()
	cfg.MCPServers = []MCPServerConfig{
		{Name: "first", URL: first.URL},
		{Name: "second", URL: second.URL},
	}
	mgr := newMCPManager()
	defer mgr.Close()

	rep := mgr.Connect(context.Background(), cfg)
	if rep.Servers != 1 || rep.Tools != 1 || len(rep.Warnings) != 1 {
		t.Fatalf("initial connect = %+v", rep)
	}
	before, ok := mgr.Lookup("first__first_tool")
	if !ok {
		t.Fatal("first tool was not loaded")
	}

	secondAvailable.Store(true)
	rep = mgr.ConnectMissing(context.Background(), cfg)
	if rep.Servers != 2 || rep.Tools != 2 || len(rep.Warnings) != 0 {
		t.Fatalf("incremental connect = %+v", rep)
	}
	after, ok := mgr.Lookup("first__first_tool")
	if !ok || after.session != before.session {
		t.Fatal("working MCP session was replaced during incremental connect")
	}
	for _, name := range []string{"first__first_tool", "second__second_tool"} {
		if _, _, err := mgr.Call(context.Background(), name, map[string]any{}); err != nil {
			t.Fatalf("call %s: %v", name, err)
		}
	}
}

func TestMCPMemoryRecommendation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	app := newApp(defaultConfig(), path)
	response := httptest.NewRecorder()
	app.handleMCPRecommendations(response, httptest.NewRequest(http.MethodGet, "/api/mcp/recommendations", nil))
	var result struct {
		Recommendations []struct {
			Config MCPServerConfig `json:"config"`
		} `json:"recommendations"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || len(result.Recommendations) != 1 {
		t.Fatalf("response: %s, error=%v", response.Body.String(), err)
	}
	server := result.Recommendations[0].Config
	if !strings.Contains(strings.Join(server.Args, " "), "@modelcontextprotocol/server-memory") ||
		len(server.Env) != 1 || server.Env[0] != "MEMORY_FILE_PATH="+filepath.Join(filepath.Dir(path), ".audio-wake-mcp-memory.jsonl") {
		t.Fatalf("recommendation = %+v", server)
	}
	cfg := defaultConfig()
	cfg.MCPServers = []MCPServerConfig{server}
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestFailedCallInvalidatesToolsWithoutRetry(t *testing.T) {
	var available atomic.Bool
	available.Store(true)
	var calls atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "ping"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{}, nil, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !available.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer httpServer.Close()
	cfg := defaultConfig()
	cfg.MCPServers = []MCPServerConfig{{Name: "test", URL: httpServer.URL}}
	mgr := newMCPManager()
	defer mgr.Close()
	if rep := mgr.Connect(context.Background(), cfg); rep.Tools != 1 {
		t.Fatalf("connect = %+v", rep)
	}
	available.Store(false)
	if _, _, err := mgr.Call(context.Background(), "test__ping", map[string]any{}); err == nil {
		t.Fatal("call unexpectedly succeeded")
	}
	if calls.Load() != 0 || len(mgr.Tools()) != 0 {
		t.Fatalf("calls = %d, tools = %+v", calls.Load(), mgr.Tools())
	}
	available.Store(true)
	if rep := mgr.Connect(context.Background(), cfg); rep.Tools != 1 {
		t.Fatalf("reconnect = %+v", rep)
	}
}

func TestConnectMCPSessionSendsConfiguredHeaders(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "ping"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{}, nil, nil
	})
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, nil)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mcpHandler.ServeHTTP(w, r)
	}))
	defer httpServer.Close()

	ctx := context.Background()
	session, err := connectMCPSession(ctx, MCPServerConfig{
		Type:    "http",
		URL:     httpServer.URL,
		Headers: map[string]string{"Authorization": "Bearer test-token"},
	})
	if err != nil {
		t.Fatalf("connectMCPSession: %v", err)
	}
	defer session.Close()

	result, err := session.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(result.Tools) != 1 || result.Tools[0].Name != "ping" {
		t.Fatalf("tools = %+v", result.Tools)
	}
}
