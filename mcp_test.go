package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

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
