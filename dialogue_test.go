package main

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

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestDialogueClarificationValidationAndConfirmation(t *testing.T) {
	var calls atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "set_switch",
		Description: "打开或关闭开关",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string"},
				"on":   map[string]any{"type": "boolean"},
			},
			"required": []string{"name", "on"},
		},
	}, func(ctx context.Context, req *mcp.CallToolRequest, args map[string]any) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "灯已打开"}}}, nil, nil
	})
	mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer mcpHTTP.Close()

	responses := []string{
		`{"action":"ask","text":"请问要打开哪个设备？"}`,
		`{"action":"tool","tool":"panel__set_switch","arguments":{"name":"灯"}}`,
		`{"action":"tool","tool":"panel__set_switch","arguments":{"name":"灯","on":true}}`,
		`{"action":"reply","text":"灯已打开。"}`,
	}
	var requests []string
	llmHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		raw, _ := json.Marshal(req)
		requests = append(requests, string(raw))
		if len(requests) > len(responses) {
			http.Error(w, "unexpected model request", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
			"message": map[string]string{"content": responses[len(requests)-1]},
		}}})
	}))
	defer llmHTTP.Close()

	cfg := defaultConfig()
	cfg.IntentMode = intentModeLLM
	cfg.LLMURL = llmHTTP.URL
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: mcpHTTP.URL}}
	mgr := newMCPManager()
	if report := mgr.Connect(context.Background(), cfg); report.Servers != 1 {
		t.Fatalf("connect: %+v", report)
	}
	defer mgr.Close()
	app := newApp(cfg, "")
	app.running = true
	app.voicePrompts = make(chan string, 1)
	client := newLLMClient(cfg)
	d := &dialogue{}

	app.runIntentDialogue(context.Background(), client, mgr, cfg, "打开设备", d)
	if got := app.state().Intent.LastResult; !strings.Contains(got, "哪个设备") {
		t.Fatalf("clarification = %q", got)
	}
	select {
	case question := <-app.voicePrompts:
		if !strings.Contains(question, "哪个设备") {
			t.Fatalf("spoken clarification = %q", question)
		}
	default:
		t.Fatal("clarification was not queued for speech")
	}
	app.runIntentDialogue(context.Background(), client, mgr, cfg, "打开灯", d)
	if calls.Load() != 0 || d.pending == nil {
		t.Fatal("tool executed before confirmation or confirmation was not requested")
	}
	if !strings.Contains(requests[1], "打开设备") || !strings.Contains(requests[1], "哪个设备") {
		t.Fatalf("missing prior dialogue: %s", requests[1])
	}
	if !strings.Contains(requests[2], "工具参数校验失败") {
		t.Fatalf("validation feedback not sent to model: %s", requests[2])
	}
	select {
	case question := <-app.voicePrompts:
		if !strings.Contains(question, "灯") || !strings.Contains(question, "打开") {
			t.Fatalf("spoken confirmation = %q", question)
		}
	default:
		t.Fatal("confirmation was not queued for speech")
	}
	app.runIntentDialogue(context.Background(), client, mgr, cfg, "确认执行", d)
	if calls.Load() != 1 {
		t.Fatalf("tool calls = %d, want 1", calls.Load())
	}
	if got := app.state().Intent.LastResult; got != "灯已打开。" {
		t.Fatalf("final response = %q", got)
	}
	if !strings.Contains(requests[3], "灯已打开") {
		t.Fatalf("tool result not sent to model: %s", requests[3])
	}
}

func TestDialogueConfirmationCancellation(t *testing.T) {
	for _, response := range []string{"取消", "不要"} {
		t.Run(response, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.IntentMode = intentModeLLM
			d := &dialogue{
				pending: &pendingToolCall{tool: "panel__set_switch", expiresAt: time.Now().Add(time.Minute)},
			}
			app := newApp(cfg, "")
			app.runIntentDialogue(context.Background(), nil, newMCPManager(), cfg, response, d)
			if d.pending != nil || app.state().Intent.LastResult != "已取消工具调用" {
				t.Fatalf("pending = %+v, result = %q", d.pending, app.state().Intent.LastResult)
			}
		})
	}
}

func TestExpiredConfirmationDoesNotExecute(t *testing.T) {
	cfg := defaultConfig()
	cfg.IntentMode = intentModeLLM
	d := &dialogue{pending: &pendingToolCall{
		tool: "panel__set_switch", expiresAt: time.Now().Add(-time.Second),
	}}
	app := newApp(cfg, "")
	app.runIntentDialogue(context.Background(), nil, newMCPManager(), cfg, "确认执行", d)
	if d.pending != nil || !strings.Contains(app.state().Intent.LastResult, "已过期") {
		t.Fatalf("pending = %+v, result = %q", d.pending, app.state().Intent.LastResult)
	}
}

func TestDialogueToolFailureDoesNotRetry(t *testing.T) {
	var calls atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "set_switch"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{
			IsError: true,
			Content: []mcp.Content{&mcp.TextContent{Text: "设备不可用"}},
		}, nil, nil
	})
	mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer mcpHTTP.Close()
	cfg := defaultConfig()
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: mcpHTTP.URL}}
	mgr := newMCPManager()
	if report := mgr.Connect(context.Background(), cfg); report.Servers != 1 {
		t.Fatalf("connect: %+v", report)
	}
	defer mgr.Close()
	app := newApp(cfg, "")
	d := &dialogue{}
	if app.recordDialogueToolResult(context.Background(), mgr, d, "panel__set_switch", map[string]any{}) {
		t.Fatal("tool failure allowed automatic continuation")
	}
	if calls.Load() != 1 || !strings.Contains(app.state().Intent.LastError, "返回错误") {
		t.Fatalf("calls = %d, error = %q", calls.Load(), app.state().Intent.LastError)
	}
}

func TestDialogueInvalidDecisionsAreBounded(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		fmt.Fprint(w, `{"choices":[{"message":{"content":"not JSON"}}]}`)
	}))
	defer srv.Close()
	cfg := defaultConfig()
	cfg.LLMURL = srv.URL
	d := &dialogue{}
	d.add("user", "你好")
	if _, err := newLLMClient(cfg).decide(context.Background(), d, nil); err == nil {
		t.Fatal("invalid responses were accepted")
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want 2", requests)
	}
}
