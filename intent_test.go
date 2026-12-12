package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// setMCPRetryInterval 调整后台重连的等待时间，便于测试快速触发。
// 必须等 worker 退出后再恢复，避免数据竞争。
func setMCPRetryInterval(t *testing.T, initial, maxDelay time.Duration) {
	t.Helper()
	oldInitial, oldMax := mcpRetryInitialDelay, mcpRetryMaxDelay
	mcpRetryInitialDelay, mcpRetryMaxDelay = initial, maxDelay
	t.Cleanup(func() {
		mcpRetryInitialDelay, mcpRetryMaxDelay = oldInitial, oldMax
	})
}

func TestIntentWorkerReconnectsAndHandlesOriginalRequest(t *testing.T) {
	// 本用例验证指令到达时的立即重连，关闭后台定时重连以免互相干扰。
	setMCPRetryInterval(t, time.Hour, time.Hour)

	var available atomic.Bool
	var calls atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name: "status", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "正常"}}}, nil, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !available.Load() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer httpServer.Close()

	cfg := defaultConfig()
	cfg.IntentMode = intentModeRules
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: httpServer.URL}}
	cfg.IntentRules = []IntentRule{
		{Keywords: []string{"状态"}, Tool: "panel.status"},
		{Keywords: []string{"状态"}, Command: "echo", CommandArgs: []string{"fallback"}},
	}
	app := newApp(cfg, "")
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 8)
	jobs := make(chan intentRequest, 1)
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go app.runIntentWorker(ctx, cfg, jobs, done)
	defer func() { cancel(); <-done }()

	select {
	case msg := <-app.voicePrompts:
		if !strings.Contains(msg.text, "持续尝试") {
			t.Fatalf("startup message = %q", msg.text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("startup failure was not spoken")
	}
	jobs <- newIntentRequest("其他请求", speakerIdentity{})
	for _, expected := range []string{"重新连接", "设备控制不可用"} {
		select {
		case msg := <-app.voicePrompts:
			if !strings.Contains(msg.text, expected) {
				t.Fatalf("message = %q, want %q", msg.text, expected)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("missing message %q", expected)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("tool called while server unavailable")
	}
	available.Store(true)
	jobs <- newIntentRequest("查询状态", speakerIdentity{})
	for _, expected := range []string{"重新连接", "已连接"} {
		select {
		case msg := <-app.voicePrompts:
			if !strings.Contains(msg.text, expected) {
				t.Fatalf("message = %q, want %q", msg.text, expected)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("missing message %q", expected)
		}
	}
	deadline := time.After(5 * time.Second)
	for calls.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("original request was not executed")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if got := app.state().Intent.Tools; len(got) != 1 || got[0].Name != "panel__status" {
		t.Fatalf("tools = %+v", got)
	}
}

func TestIntentWorkerKeepsRetryingMCPAfterStartup(t *testing.T) {
	// 启动时 MCP 服务还没就绪：助手应先正常启动，并在后台持续重连，
	// 连接成功后自动加载工具，无需重新开始监听。
	setMCPRetryInterval(t, 20*time.Millisecond, 40*time.Millisecond)

	var available atomic.Bool
	var calls atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name: "status", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "正常"}}}, nil, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !available.Load() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer httpServer.Close()

	cfg := defaultConfig()
	cfg.IntentMode = intentModeRules
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: httpServer.URL}}
	cfg.IntentRules = []IntentRule{{Keywords: []string{"状态"}, Tool: "panel.status"}}
	app := newApp(cfg, "")
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 8)
	jobs := make(chan intentRequest, 1)
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go app.runIntentWorker(ctx, cfg, jobs, done)
	defer func() { cancel(); <-done }()

	select {
	case msg := <-app.voicePrompts:
		if !strings.Contains(msg.text, "持续尝试") {
			t.Fatalf("startup message = %q", msg.text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("startup failure was not spoken")
	}
	if tools := app.state().Intent.Tools; len(tools) != 0 {
		t.Fatalf("tools loaded before MCP was available: %+v", tools)
	}

	available.Store(true)
	deadline := time.After(5 * time.Second)
	for {
		tools := app.state().Intent.Tools
		if len(tools) == 1 && tools[0].Name == "panel__status" {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("MCP tools were not loaded by background retry; tools = %+v", tools)
		case <-time.After(10 * time.Millisecond):
		}
	}

	jobs <- newIntentRequest("查询状态", speakerIdentity{})
	deadline = time.After(5 * time.Second)
	for calls.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("request was not handled after background reconnect")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestIntentWorkerLocalCommandDoesNotReconnectMCP(t *testing.T) {
	// 本用例验证本地命令不会触发同步重连，关闭后台定时重连以免统计被打扰。
	setMCPRetryInterval(t, time.Hour, time.Hour)

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "not ready", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	cfg := defaultConfig()
	cfg.IntentMode = intentModeRules
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: server.URL}}
	cfg.IntentRules = []IntentRule{{Keywords: []string{"本地"}, Command: "echo", CommandArgs: []string{"ok"}}}
	app := newApp(cfg, "")
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 8)
	jobs := make(chan intentRequest, 1)
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go app.runIntentWorker(ctx, cfg, jobs, done)
	defer func() { cancel(); <-done }()
	select {
	case <-app.voicePrompts:
	case <-time.After(5 * time.Second):
		t.Fatal("startup connection did not finish")
	}
	initial := requests.Load()
	jobs <- newIntentRequest("本地", speakerIdentity{})
	deadline := time.After(5 * time.Second)
	for app.state().Intent.LastAt == "" {
		select {
		case <-deadline:
			t.Fatal("local command was not executed")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if got := requests.Load(); got != initial {
		t.Fatalf("local command caused an MCP reconnect: requests %d -> %d", initial, got)
	}
	if got := app.state().Intent.LastResult; !strings.Contains(got, "ok") {
		t.Fatalf("command result = %q", got)
	}
}

func TestNoMCPToolsIsSpokenInRuleMode(t *testing.T) {
	cfg := defaultConfig()
	cfg.IntentMode = intentModeRules
	cfg.IntentRules = []IntentRule{{Keywords: []string{"开灯"}, Tool: "panel.light"}}
	app := newApp(cfg, "")
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 1)
	app.runIntent(context.Background(), nil, newMCPManager(), cfg, "开灯")
	select {
	case msg := <-app.voicePrompts:
		if !strings.Contains(msg.text, "设备控制不可用") {
			t.Fatalf("message = %q", msg.text)
		}
	default:
		t.Fatal("missing tools were not spoken")
	}
}

func TestRouteWithFakeLLM(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = string(body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"{\"tool\":\"demo__echo\",\"arguments\":{\"text\":\"你好\"}}"}}]}`)
	}))
	defer srv.Close()

	cfg := defaultConfig()
	cfg.LLMURL = srv.URL
	cfg.LLMModel = "test"
	client := newLLMClient(cfg)
	tools := []ToolInfo{{
		Name:        "demo__echo",
		Server:      "demo",
		Original:    "echo",
		Description: "回显一段文字",
		Args:        "text(string,必填)",
	}}

	res, err := client.Route(context.Background(), "重复一遍你好", tools)
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if res.Tool != "demo__echo" {
		t.Fatalf("tool = %q", res.Tool)
	}
	if res.Arguments["text"] != "你好" {
		t.Fatalf("arguments = %#v", res.Arguments)
	}
	for _, want := range []string{`"response_format"`, `demo__echo`, `"enum"`, "回显一段文字"} {
		if !strings.Contains(got, want) {
			t.Errorf("request body missing %q: %s", want, got)
		}
	}
}

func TestParseIntentJSON(t *testing.T) {
	cases := []struct {
		in   string
		tool string
		arg  string
	}{
		{`{"tool":"none","arguments":{}}`, "none", ""},
		{"```json\n{\"tool\":\"a__b\",\"arguments\":{\"x\":1}}\n```", "a__b", "x"},
		{`好的：{"tool_name":"c__d","params":{"q":"hi"}}`, "c__d", "q"},
	}
	for _, tc := range cases {
		got, err := parseIntentJSON(tc.in)
		if err != nil {
			t.Fatalf("%s: %v", tc.in, err)
		}
		if got.Tool != tc.tool {
			t.Errorf("%s: tool = %q, want %q", tc.in, got.Tool, tc.tool)
		}
		if tc.arg != "" {
			if _, ok := got.Arguments[tc.arg]; !ok {
				t.Errorf("%s: missing arg %q in %#v", tc.in, tc.arg, got.Arguments)
			}
		}
	}
}

func TestDescribeToolInput(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"text": map[string]any{"type": "string", "description": "要回显的文字"},
			"mode": map[string]any{"type": "string", "enum": []any{"a", "b"}},
		},
		"required": []any{"text"},
	}
	got := describeToolInput(schema)
	for _, want := range []string{"mode(string:a|b)", "text(string,必填:要回显的文字)"} {
		if !strings.Contains(got, want) {
			t.Errorf("describeToolInput = %q, want %q", got, want)
		}
	}
}

func TestMCPManagerHTTP(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "demo", Version: "1.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "echo",
		Description: "回显一段文字",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"text": map[string]any{"type": "string", "description": "要回显的文字"},
			},
			"required": []string{"text"},
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, args map[string]any) (*mcp.CallToolResult, any, error) {
		msg := "echo: " + args["text"].(string)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: msg}}}, msg, nil
	})
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, nil))
	defer httpServer.Close()

	cfg := defaultConfig()
	cfg.MCPServers = []MCPServerConfig{{Name: "demo", URL: httpServer.URL}}
	mgr := newMCPManager()
	rep := mgr.Connect(context.Background(), cfg)
	defer mgr.Close()
	if rep.Servers != 1 || rep.Tools != 1 {
		t.Fatalf("report = %+v", rep)
	}
	tools := mgr.Tools()
	if len(tools) != 1 || tools[0].Name != "demo__echo" {
		t.Fatalf("tools = %+v", tools)
	}
	if !strings.Contains(tools[0].Args, "text(string,必填") {
		t.Errorf("args = %q", tools[0].Args)
	}
	out, isErr, err := mgr.Call(context.Background(), "demo__echo", map[string]any{"text": "hi"})
	if err != nil || isErr {
		t.Fatalf("Call: out=%q isErr=%v err=%v", out, isErr, err)
	}
	if out != "echo: hi" {
		t.Fatalf("out = %q", out)
	}
}

func TestRunIntentEndToEnd(t *testing.T) {
	requests := 0
	llmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			io.WriteString(w, `{"choices":[{"message":{"content":"{\"action\":\"tool\",\"tool\":\"demo__echo\",\"arguments\":{\"text\":\"测试\"}}"}}]}`)
		} else {
			io.WriteString(w, `{"choices":[{"message":{"content":"{\"action\":\"reply\",\"text\":\"echo: 测试\"}"}}]}`)
		}
	}))
	defer llmServer.Close()

	server := mcp.NewServer(&mcp.Implementation{Name: "demo", Version: "1.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "echo",
		Description: "回显一段文字",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"text": map[string]any{"type": "string"},
			},
			"required": []string{"text"},
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, args map[string]any) (*mcp.CallToolResult, any, error) {
		msg := "echo: " + args["text"].(string)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: msg}}}, nil, nil
	})
	mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, nil))
	defer mcpHTTP.Close()

	cfg := defaultConfig()
	cfg.IntentMode = intentModeLLM
	cfg.LLMURL = llmServer.URL
	cfg.LLMModel = "test"
	cfg.MCPAutoRun = true
	cfg.MCPServers = []MCPServerConfig{{Name: "demo", URL: mcpHTTP.URL}}

	mgr := newMCPManager()
	if rep := mgr.Connect(context.Background(), cfg); rep.Servers != 1 {
		t.Fatalf("connect report = %+v", rep)
	}
	defer mgr.Close()

	app := newApp(cfg, t.TempDir()+"/settings.json")
	app.runIntent(context.Background(), newLLMClient(cfg), mgr, cfg, "重复一遍测试")

	got := app.state().Intent
	if got.LastError != "" {
		t.Fatalf("LastError = %q", got.LastError)
	}
	if got.Source != "llm" {
		t.Fatalf("Source = %q", got.Source)
	}
	if requests != 2 {
		t.Fatalf("LLM requests = %d, want 2", requests)
	}
	if !strings.Contains(got.LastResult, "echo: 测试") {
		t.Fatalf("LastResult = %q", got.LastResult)
	}
}

func TestBuildIntentSchemaEnum(t *testing.T) {
	schema := buildIntentSchema([]ToolInfo{{Name: "x__y"}})
	raw, _ := json.Marshal(schema)
	if !strings.Contains(string(raw), `"x__y"`) || !strings.Contains(string(raw), `"none"`) {
		t.Fatalf("schema = %s", raw)
	}
}

func TestRunIntentWithRules(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "demo", Version: "1.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "echo",
		Description: "回显一段文字",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"text": map[string]any{"type": "string"},
			},
			"required": []string{"text"},
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, args map[string]any) (*mcp.CallToolResult, any, error) {
		msg := "echo: " + args["text"].(string)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: msg}}}, nil, nil
	})
	mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		return server
	}, nil))
	defer mcpHTTP.Close()

	cfg := defaultConfig()
	cfg.IntentMode = intentModeRules
	cfg.MCPAutoRun = true
	cfg.MCPServers = []MCPServerConfig{{Name: "demo", URL: mcpHTTP.URL}}
	cfg.IntentRules = []IntentRule{{
		Name:     "回显",
		Keywords: []string{"重复"},
		Tool:     "demo.echo",
		Args:     map[string]any{"text": "{rest}"},
	}}

	mgr := newMCPManager()
	if rep := mgr.Connect(context.Background(), cfg); rep.Servers != 1 {
		t.Fatalf("connect report = %+v", rep)
	}
	defer mgr.Close()

	app := newApp(cfg, t.TempDir()+"/settings.json")
	app.runIntent(context.Background(), nil, mgr, cfg, "重复 测试")

	got := app.state().Intent
	if got.Source != "rule" || got.Rule != "回显" {
		t.Fatalf("source/rule = %q/%q", got.Source, got.Rule)
	}
	if got.LastError != "" {
		t.Fatalf("LastError = %q", got.LastError)
	}
	if got.LastTool != "demo.echo" {
		t.Fatalf("LastTool = %q", got.LastTool)
	}
	if !strings.Contains(got.LastResult, "echo: 测试") {
		t.Fatalf("LastResult = %q", got.LastResult)
	}
}

func TestRunIntentWithoutMCPToolsExplainsMissingTools(t *testing.T) {
	requests := 0
	llmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		io.WriteString(w, `{"choices":[{"message":{"content":"{\"action\":\"reply\",\"text\":\"panel__status（查询面板状态）\"}"}}]}`)
	}))
	defer llmServer.Close()

	cfg := defaultConfig()
	cfg.IntentMode = intentModeLLM
	cfg.LLMURL = llmServer.URL
	cfg.LLMModel = "test"
	app := newApp(cfg, "")
	app.runIntent(context.Background(), newLLMClient(cfg), newMCPManager(), cfg, "你能干什么")

	got := app.state().Intent
	if requests != 0 {
		t.Fatalf("LLM requests = %d, want 0 when there are no tools", requests)
	}
	if !strings.Contains(got.LastResult, "没有发现可用的 MCP 工具") {
		t.Fatalf("LastResult = %q", got.LastResult)
	}
}

func TestRunIntentNoMatchShowsAvailableMCPTools(t *testing.T) {
	var request string
	llmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		request = string(body)
		io.WriteString(w, `{"choices":[{"message":{"content":"{\"action\":\"reply\",\"text\":\"panel__status（查询面板状态）\"}"}}]}`)
	}))
	defer llmServer.Close()

	cfg := defaultConfig()
	cfg.IntentMode = intentModeLLM
	cfg.LLMURL = llmServer.URL
	cfg.LLMModel = "test"
	app := newApp(cfg, "")
	mgr := newMCPManager()
	mgr.tools = []ToolInfo{{Name: "panel__status", Description: "查询面板状态"}}
	app.runIntent(context.Background(), newLLMClient(cfg), mgr, cfg, "你能干什么")

	got := app.state().Intent
	if !strings.Contains(request, "search_tools") || !strings.Contains(request, "inspect_tool") || strings.Contains(request, "panel__status") {
		t.Fatalf("LLM request did not use progressive tool discovery: %s", request)
	}
	if !strings.Contains(got.LastResult, "panel__status（查询面板状态）") {
		t.Fatalf("LastResult = %q", got.LastResult)
	}
	logs := app.state().Logs
	if len(logs) == 0 || !strings.Contains(logs[len(logs)-1].Text, "panel__status（查询面板状态）") {
		t.Fatalf("latest log does not list the MCP tool: %+v", logs)
	}
}

func TestLLMAPIKeyHeader(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"{\"ok\":true}"}}]}`)
	}))
	defer srv.Close()

	cfg := defaultConfig()
	cfg.LLMURL = srv.URL
	cfg.LLMModel = "test"
	cfg.LLMAPIKey = "secret"
	if _, err := newLLMClient(cfg).Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if auth != "Bearer secret" {
		t.Fatalf("Authorization = %q", auth)
	}
}

func TestLLMPingRejectsInvalidHealthResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"服务已连接"}}]}`)
	}))
	defer srv.Close()

	cfg := defaultConfig()
	cfg.LLMURL = srv.URL
	cfg.LLMModel = "test"
	if _, err := newLLMClient(cfg).Ping(context.Background()); err == nil {
		t.Fatal("Ping succeeded with a response that was not valid JSON")
	}
}

func TestHandleLLMTestUsesSubmittedSettings(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"<speak>连接成功</speak>"}}]}`)
	}))
	defer srv.Close()

	cfg := defaultConfig()
	cfg.LLMURL = "http://127.0.0.1:1"
	app := newApp(cfg, "")
	body := `{"llmUrl":"` + srv.URL + `","llmModel":"draft-model","llmApiKey":"draft-key","llmTimeoutMs":2000}`
	req := httptest.NewRequest(http.MethodPost, "/api/llm/test", strings.NewReader(body))
	recorder := httptest.NewRecorder()
	app.handleLLMTest(recorder, req)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	if auth != "Bearer draft-key" {
		t.Fatalf("Authorization = %q", auth)
	}
	if !strings.Contains(recorder.Body.String(), "接受工具定义并返回有效 XML") {
		t.Fatalf("response = %s", recorder.Body.String())
	}
}

func TestHandleLLMModels(t *testing.T) {
	var path, auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, auth = r.URL.Path, r.Header.Get("Authorization")
		io.WriteString(w, `{"data":[{"id":"z"},{"id":"a"},{"id":"z"}]}`)
	}))
	defer srv.Close()

	app := newApp(defaultConfig(), "")
	for _, suffix := range []string{"", "/v1", "/v1/chat/completions/"} {
		body := `{"llmUrl":"` + srv.URL + suffix + `","llmApiKey":"draft-key","llmTimeoutMs":2000}`
		recorder := httptest.NewRecorder()
		app.handleLLMModels(recorder, httptest.NewRequest(http.MethodPost, "/api/llm/models", strings.NewReader(body)))
		if recorder.Code != http.StatusOK || recorder.Body.String() != "{\"models\":[\"a\",\"z\"]}\n" {
			t.Fatalf("suffix %q: status = %d, body = %s", suffix, recorder.Code, recorder.Body.String())
		}
		if path != "/v1/models" || auth != "Bearer draft-key" {
			t.Fatalf("path = %q, auth = %q", path, auth)
		}
	}
}

func TestHandleLLMModelsErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bad/v1/models":
			io.WriteString(w, `{"other":[]}`)
		default:
			http.Error(w, "unsupported", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	app := newApp(defaultConfig(), "")
	for _, body := range []string{
		`{"llmUrl":"not-a-url","llmTimeoutMs":2000}`,
		`{"llmUrl":"` + srv.URL + `","llmTimeoutMs":0}`,
		`{"llmUrl":"` + srv.URL + `","llmTimeoutMs":2000}`,
		`{"llmUrl":"` + srv.URL + `/bad","llmTimeoutMs":2000}`,
	} {
		recorder := httptest.NewRecorder()
		app.handleLLMModels(recorder, httptest.NewRequest(http.MethodPost, "/api/llm/models", strings.NewReader(body)))
		if recorder.Code != http.StatusBadRequest || !strings.Contains(recorder.Body.String(), `"error"`) {
			t.Fatalf("body %s: status = %d, response = %s", body, recorder.Code, recorder.Body.String())
		}
	}
}

func TestLLMEndpoint(t *testing.T) {
	cases := map[string]string{
		"http://127.0.0.1:8080":                           "http://127.0.0.1:8080/v1/chat/completions",
		"http://127.0.0.1:8080/v1":                        "http://127.0.0.1:8080/v1/chat/completions",
		"https://api.openai.com/v1":                       "https://api.openai.com/v1/chat/completions",
		"https://api.openai.com/v1/chat/completions":      "https://api.openai.com/v1/chat/completions",
		"https://example.com/openai/v1/chat/completions/": "https://example.com/openai/v1/chat/completions",
		"https://open.bigmodel.cn/api/paas/v4":            "https://open.bigmodel.cn/api/paas/v4/chat/completions",
	}
	for in, want := range cases {
		cfg := defaultConfig()
		cfg.LLMURL = in
		if got := newLLMClient(cfg).endpoint(); got != want {
			t.Errorf("%s: endpoint = %q, want %q", in, got, want)
		}
	}
}

func TestLLMModelsPreserveProviderAPIVersion(t *testing.T) {
	var requestPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"data":[{"id":"glm-4"}]}`)
	}))
	defer srv.Close()

	cfg := defaultConfig()
	cfg.LLMURL = srv.URL + "/api/paas/v4"
	models, err := newLLMClient(cfg).models(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if requestPath != "/api/paas/v4/models" {
		t.Fatalf("models endpoint path = %q, want %q", requestPath, "/api/paas/v4/models")
	}
	if len(models) != 1 || models[0] != "glm-4" {
		t.Fatalf("models = %v, want [glm-4]", models)
	}
}

func TestLLMChatFallsBackForOnlineProviders(t *testing.T) {
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if _, ok := req["chat_template_kwargs"]; ok {
			http.Error(w, "unknown field chat_template_kwargs", http.StatusBadRequest)
			return
		}
		rf, _ := req["response_format"].(map[string]any)
		if rf == nil || rf["type"] != "json_schema" {
			http.Error(w, "response_format must be json_schema", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"{\"tool\":\"none\",\"arguments\":{}}"}}]}`)
	}))
	defer srv.Close()

	cfg := defaultConfig()
	cfg.LLMURL = srv.URL
	cfg.LLMModel = "test"
	res, err := newLLMClient(cfg).Route(context.Background(), "你好", []ToolInfo{{Name: "demo__echo", Description: "回显"}})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if res.Tool != "none" {
		t.Fatalf("tool = %q", res.Tool)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
}
