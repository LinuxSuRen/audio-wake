package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPConfigCanBeSavedWhileListening(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	cfg := defaultConfig()
	cfg.LLMModel = "keep-this-model"
	app := newApp(cfg, path)
	app.running = true
	servers := []MCPServerConfig{{Name: "panel", Type: "http", URL: "http://127.0.0.1:12345"}}

	body, err := json.Marshal(map[string]any{"mcpServers": servers, "mcpAutoRun": false})
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	app.handleMCPConfig(response, httptest.NewRequest(http.MethodPost, "/api/mcp/config", strings.NewReader(string(body))))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", response.Code, response.Body)
	}
	saved, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.MCPServers) != 1 || saved.MCPServers[0].Name != "panel" || saved.LLMModel != "keep-this-model" || saved.MCPAutoRun {
		t.Fatalf("saved config = %+v", saved)
	}
	if !app.state().Running {
		t.Fatal("saving MCP configuration stopped listening")
	}
}

func TestMCPConfigHandlerRequiresServersAndValidates(t *testing.T) {
	app := newApp(defaultConfig(), filepath.Join(t.TempDir(), "settings.json"))
	app.running = true
	for _, input := range []string{
		`{}`,
		`{"mcpServers":[{"name":"bad"}],"mcpAutoRun":true}`,
		`{"mcpServers":[]}`,
	} {
		response := httptest.NewRecorder()
		app.handleMCPConfig(response, httptest.NewRequest(http.MethodPost, "/api/mcp/config", strings.NewReader(input)))
		if response.Code != http.StatusBadRequest {
			t.Errorf("input %s: status = %d, body = %s", input, response.Code, response.Body)
		}
	}
}

func TestVoiceMCPReloadUsesSavedConfiguration(t *testing.T) {
	makeServer := func(toolName string) *httptest.Server {
		server := mcp.NewServer(&mcp.Implementation{Name: toolName, Version: "1"}, nil)
		mcp.AddTool(server, &mcp.Tool{Name: toolName}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{}, nil, nil
		})
		handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
		return httptest.NewServer(handler)
	}
	first := makeServer("old_tool")
	defer func() {
		first.CloseClientConnections()
		first.Close()
	}()
	second := makeServer("new_tool")
	defer func() {
		second.CloseClientConnections()
		second.Close()
	}()

	cfg := defaultConfig()
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", Type: "http", URL: first.URL}}
	app := newApp(cfg, filepath.Join(t.TempDir(), "settings.json"))
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 2)
	jobs := make(chan intentRequest, 1)
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go app.runIntentWorker(ctx, cfg, jobs, done)
	defer func() {
		cancel()
		<-done
	}()

	waitForTool := func(name string) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			for _, tool := range app.state().Intent.Tools {
				if tool.Original == name {
					return
				}
			}
			select {
			case <-deadline:
				t.Fatalf("tool %q was not loaded; current tools: %+v", name, app.state().Intent.Tools)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	waitForTool("old_tool")
	sendRefresh := func(want string) {
		t.Helper()
		jobs <- newIntentRequest("重新加载 MCP 工具", speakerIdentity{})
		select {
		case reply := <-app.voicePrompts:
			if !strings.Contains(reply.text, want) {
				t.Fatalf("refresh reply = %q, want %q", reply.text, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("voice refresh did not reply")
		}
	}
	if err := app.UpdateMCPConfig([]MCPServerConfig{{Name: "panel", Type: "http", URL: "http://127.0.0.1:1"}}, false); err != nil {
		t.Fatal(err)
	}
	sendRefresh("保留原有工具")
	waitForTool("old_tool")
	if err := app.UpdateMCPConfig([]MCPServerConfig{{Name: "panel", Type: "http", URL: second.URL}}, false); err != nil {
		t.Fatal(err)
	}
	sendRefresh("发现 1 个工具")
	waitForTool("new_tool")
}

func TestMCPReloadVoiceCommandMatching(t *testing.T) {
	for _, text := range []string{"重新加载 MCP 工具", "请刷新MCP", "加载最新的 MCP"} {
		if !isMCPReloadRequest(text) {
			t.Errorf("did not match %q", text)
		}
	}
	if isMCPReloadRequest("帮我打开 MCP 配置") {
		t.Fatal("matched an unrelated MCP request")
	}
}

func TestVoiceMCPReloadWaitsForPendingToolConfirmation(t *testing.T) {
	var calls atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "switch", InputSchema: map[string]any{
		"type":       "object",
		"properties": map[string]any{"name": map[string]any{"type": "string"}},
		"required":   []string{"name"},
	}}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{}, nil, nil
	})
	mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer func() {
		mcpHTTP.CloseClientConnections()
		mcpHTTP.Close()
	}()
	var modelCalls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch modelCalls.Add(1) {
		case 1:
			_, _ = fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"search-switch","type":"function","function":{"name":"search_tools","arguments":"{\"query\":\"switch\"}"}}]}}]}`)
		case 2:
			_, _ = fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"inspect-switch","type":"function","function":{"name":"inspect_tool","arguments":"{\"name\":\"panel__switch\"}"}}]}}]}`)
		case 3:
			_, _ = fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"switch-call","type":"function","function":{"name":"panel__switch","arguments":"{\"name\":\"灯\"}"}}]}}]}`)
		default:
			_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"<speak>灯已打开。</speak>"}}]}`)
		}
	}))
	defer model.Close()

	cfg := defaultConfig()
	cfg.SpeakerEnabled = false
	cfg.IntentMode = intentModeLLM
	cfg.LLMURL = model.URL
	// 验证待确认操作阻塞配置刷新，需显式开启“同一人确认”。
	cfg.ConfirmSamePerson = true
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", Type: "http", URL: mcpHTTP.URL}}
	app := newApp(cfg, filepath.Join(t.TempDir(), "settings.json"))
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 4)
	jobs := make(chan intentRequest, 1)
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go app.runIntentWorker(ctx, cfg, jobs, done)
	defer func() {
		cancel()
		<-done
	}()

	jobs <- newIntentRequest("打开灯", speakerIdentity{})
	select {
	case prompt := <-app.voicePrompts:
		if !prompt.waitForReply {
			t.Fatalf("tool confirmation did not wait for reply: %+v", prompt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("tool confirmation was not requested")
	}
	jobs <- newIntentRequest("重新加载 MCP 工具", speakerIdentity{})
	select {
	case reply := <-app.voicePrompts:
		if !strings.Contains(reply.text, "等待确认") {
			t.Fatalf("refresh reply = %q", reply.text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("pending operation did not block reload")
	}
	if calls.Load() != 0 {
		t.Fatal("tool ran before confirmation")
	}
	jobs <- newIntentRequest("确认打开灯", speakerIdentity{})
	select {
	case reply := <-app.voicePrompts:
		if reply.waitForReply || reply.text != "灯已打开。" {
			t.Fatalf("operation reply = %+v", reply)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("confirmed operation did not finish")
	}
	if calls.Load() != 1 {
		t.Fatalf("tool calls = %d, want 1", calls.Load())
	}
}
