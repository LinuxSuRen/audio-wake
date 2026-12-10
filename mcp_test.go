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

func TestSwitchDevicesMatchingTextReturnsAmbiguousBestMatches(t *testing.T) {
	result := `{"switches":[
		{"name":"camera-left","alias":"摄像头左"},
		{"name":"camera-right","alias":"摄像头右"}
	]}`
	matches := switchDevicesMatchingText(result, "打开摄像头")
	if got := switchDeviceNames(matches); strings.Join(got, ",") != "摄像头右,摄像头左" {
		t.Fatalf("ambiguous candidates = %v, want both matching aliases", got)
	}

	if got := switchNameInText(result, "打开摄像头"); got != "" {
		t.Fatalf("ambiguous text resolved to %q instead of asking the user", got)
	}
}

func TestPreflightSwitchNameRequiresDeviceList(t *testing.T) {
	app := newApp(defaultConfig(), "")
	target := mcpBinding{info: ToolInfo{Name: "panel__get_switch", Original: "get_switch"}}
	_, err := app.preflightSwitchName(context.Background(), newMCPManager(), target, map[string]any{"name": "摄像头"}, "打开摄像头")
	if err == nil || !strings.Contains(err.Error(), "list_switches") {
		t.Fatalf("preflight error = %v, want missing-list error", err)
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

func newSwitchPanelManager(t *testing.T) *mcpManager {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_switches",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"bluetooth_switches":[{"name":"美的蓝牙风扇"}],"switches":[{"alias":"摄像头","pin":3},{"pin":2},{"pin":4}]}`}}}, nil, nil
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: "set_switch",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"name": map[string]any{"type": "string"}, "on": map[string]any{"type": "boolean"}},
			"required":   []string{"on"},
		},
	}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{}, nil, nil
	})
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(httpServer.Close)
	cfg := defaultConfig()
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: httpServer.URL}}
	mgr := newMCPManager()
	if report := mgr.Connect(context.Background(), cfg); report.Servers != 1 {
		t.Fatalf("connect: %+v", report)
	}
	t.Cleanup(func() { mgr.Close() })
	return mgr
}

func TestPreflightSwitchNameFallsBackToModelProvidedName(t *testing.T) {
	mgr := newSwitchPanelManager(t)
	app := newApp(defaultConfig(), "")
	binding, ok := mgr.Lookup("panel__set_switch")
	if !ok {
		t.Fatal("set_switch binding not found")
	}
	args := map[string]any{"name": "摄像头开关", "on": true}
	check, err := app.preflightSwitchName(context.Background(), mgr, binding, args, "好的")
	if err != nil {
		t.Fatalf("preflight error: %v", err)
	}
	if !check.Checked || !check.Matches {
		t.Fatalf("check = %+v, want fuzzy fallback to match the listed alias", check)
	}
	if got := args["name"]; got != "摄像头" {
		t.Fatalf("name = %v, want rewritten to listed alias 摄像头", got)
	}
}

func TestSwitchNameCheckMessageListsAvailableNames(t *testing.T) {
	check := switchNameCheck{
		Checked: true,
		List:    ToolInfo{Name: "panel__list_switches"},
		Result:  `{"switches":[{"alias":"摄像头"},{"name":"灯"}]}`,
	}
	msg := switchNameCheckMessage("摄像头开关", check)
	if !strings.Contains(msg, "摄像头、灯") {
		t.Fatalf("message = %q, want parsed candidate names listed", msg)
	}
}

func newTwoCameraSwitchManager(t *testing.T) *mcpManager {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_switches",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"switches":[{"alias":"摄像头前"},{"alias":"摄像头后"},{"alias":"走廊灯"}]}`}}}, nil, nil
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: "set_switch",
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"name": map[string]any{"type": "string"}, "on": map[string]any{"type": "boolean"}},
			"required":   []string{"on"},
		},
	}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{}, nil, nil
	})
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(httpServer.Close)
	cfg := defaultConfig()
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: httpServer.URL}}
	mgr := newMCPManager()
	if report := mgr.Connect(context.Background(), cfg); report.Servers != 1 {
		t.Fatalf("connect: %+v", report)
	}
	t.Cleanup(func() { mgr.Close() })
	return mgr
}

func TestWantsAllDevices(t *testing.T) {
	for text, want := range map[string]bool{
		"打开所有摄像头":  true,
		"把摄像头全部关掉": true,
		"摄像头都打开":   true,
		"打开摄像头":    false,
		"关闭走廊灯":    false,
		"":         false,
		"确认":       false,
	} {
		if got := wantsAllDevices(text); got != want {
			t.Errorf("wantsAllDevices(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestPreflightAllowsAllDevicesWithExactName(t *testing.T) {
	mgr := newTwoCameraSwitchManager(t)
	app := newApp(defaultConfig(), "")
	binding, ok := mgr.Lookup("panel__set_switch")
	if !ok {
		t.Fatal("set_switch binding not found")
	}

	args := map[string]any{"name": "摄像头前", "on": true}
	check, err := app.preflightSwitchName(context.Background(), mgr, binding, args, "打开所有摄像头")
	if err != nil {
		t.Fatalf("preflight error: %v", err)
	}
	if !check.Checked || !check.Matches || check.Ambiguous {
		t.Fatalf("exact name under all-marker: check = %+v, want allowed", check)
	}
	if got, want := strings.Join(check.All, ","), "摄像头前,摄像头后"; got != want {
		t.Fatalf("All = %v, want %v", got, want)
	}
	if got := args["name"]; got != "摄像头前" {
		t.Fatalf("name = %v, want unchanged exact name", got)
	}
}

func TestPreflightAllDevicesMessageInstructsPerDeviceCalls(t *testing.T) {
	mgr := newTwoCameraSwitchManager(t)
	app := newApp(defaultConfig(), "")
	binding, _ := mgr.Lookup("panel__set_switch")

	args := map[string]any{"name": "摄像头", "on": true}
	check, err := app.preflightSwitchName(context.Background(), mgr, binding, args, "打开所有摄像头")
	if err != nil {
		t.Fatalf("preflight error: %v", err)
	}
	if check.Checked && (check.Matches || check.Ambiguous) {
		t.Fatalf("fuzzy name under all-marker: check = %+v, want blocked without ambiguity", check)
	}
	msg := switchNameCheckMessage("摄像头", check)
	if !strings.Contains(msg, "摄像头前、摄像头后") || !strings.Contains(msg, "分别调用一次") {
		t.Fatalf("message = %q, want per-device instruction with all candidates", msg)
	}
}

func TestPreflightKeepsAmbiguityWithoutAllMarker(t *testing.T) {
	mgr := newTwoCameraSwitchManager(t)
	app := newApp(defaultConfig(), "")
	binding, _ := mgr.Lookup("panel__set_switch")

	for _, tc := range []struct{ name, userText string }{
		{"摄像头前", "打开摄像头"},
		{"摄像头", "打开摄像头"},
	} {
		args := map[string]any{"name": tc.name, "on": true}
		check, err := app.preflightSwitchName(context.Background(), mgr, binding, args, tc.userText)
		if err != nil {
			t.Fatalf("preflight error: %v", err)
		}
		if check.Checked && (check.Matches || !check.Ambiguous || len(check.All) > 0) {
			t.Fatalf("name=%q user=%q: check = %+v, want ambiguous clarification", tc.name, tc.userText, check)
		}
	}
}

func TestPreflightAcceptsOrdinalReplyWithExactName(t *testing.T) {
	mgr := newTwoCameraSwitchManager(t)
	app := newApp(defaultConfig(), "")
	binding, ok := mgr.Lookup("panel__set_switch")
	if !ok {
		t.Fatal("set_switch binding not found")
	}
	// 用户用序号回答澄清问题，话术本身不含设备名；
	// 模型按序号映射出的精确名称必须被放行。
	args := map[string]any{"name": "摄像头后", "on": true}
	check, err := app.preflightSwitchName(context.Background(), mgr, binding, args, "第二个")
	if err != nil {
		t.Fatalf("preflight error: %v", err)
	}
	if !check.Checked || !check.Matches || check.Ambiguous || len(check.All) > 0 {
		t.Fatalf("ordinal reply: check = %+v, want allowed via model-provided exact name", check)
	}
	if got := args["name"]; got != "摄像头后" {
		t.Fatalf("name = %v, want 摄像头后", got)
	}
}
