package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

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
	llmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"content":"{\"tool\":\"demo__echo\",\"arguments\":{\"text\":\"测试\"}}"}}]}`)
	}))
	defer llmServer.Close()

	server := mcp.NewServer(&mcp.Implementation{Name: "demo", Version: "1.0"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "echo",
		Description: "回显一段文字",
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
	if got.LastTool != "demo.echo" {
		t.Fatalf("LastTool = %q", got.LastTool)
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

func TestLLMAPIKeyHeader(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"{\"tool\":\"none\",\"arguments\":{}}"}}]}`)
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

func TestLLMEndpoint(t *testing.T) {
	cases := map[string]string{
		"http://127.0.0.1:8080":                           "http://127.0.0.1:8080/v1/chat/completions",
		"http://127.0.0.1:8080/v1":                        "http://127.0.0.1:8080/v1/chat/completions",
		"https://api.openai.com/v1":                       "https://api.openai.com/v1/chat/completions",
		"https://api.openai.com/v1/chat/completions":      "https://api.openai.com/v1/chat/completions",
		"https://example.com/openai/v1/chat/completions/": "https://example.com/openai/v1/chat/completions",
	}
	for in, want := range cases {
		cfg := defaultConfig()
		cfg.LLMURL = in
		if got := newLLMClient(cfg).endpoint(); got != want {
			t.Errorf("%s: endpoint = %q, want %q", in, got, want)
		}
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
