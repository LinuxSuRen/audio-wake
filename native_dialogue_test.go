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

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestNativeDialoguePersistsMemoryBeforeSpeaking(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		response := "<speak>好，我记下了。</speak><memory_update>[摘要]\n- 无\n[事实]\n- 无\n[偏好]\n- 喜欢绿茶\n[任务]\n- 无</memory_update>"
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": response}}}})
	}))
	defer server.Close()
	cfg := defaultConfig()
	cfg.LLMURL = server.URL
	cfg.IntentMode = intentModeLLM
	cfg.MemoryEnabled = true
	app := newApp(cfg, filepath.Join(t.TempDir(), "settings.json"))
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 1)
	app.runNativeIntentDialogue(context.Background(), newLLMClient(cfg), newMCPManager(), cfg, "记住我喜欢绿茶", &nativeDialogue{})
	got, err := app.memory.load("")
	if err != nil || got.Turn != 1 || !strings.Contains(got.Memory, "喜欢绿茶") {
		t.Fatalf("memory = %+v, error = %v", got, err)
	}
	select {
	case spoken := <-app.voicePrompts:
		if spoken.text != "好，我记下了。" {
			t.Fatalf("spoken = %q", spoken.text)
		}
	default:
		t.Fatal("response not spoken")
	}
}

func TestNativeDialogueConfirmsNonReadOnlyTool(t *testing.T) {
	var calls atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "switch", InputSchema: map[string]any{
		"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}}, "required": []string{"name"},
	}}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "已打开"}}}, nil, nil
	})
	mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer mcpHTTP.Close()
	modelCalls := 0
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		modelCalls++
		if modelCalls == 1 {
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"call-1","type":"function","function":{"name":"panel__switch","arguments":"{\"name\":\"灯\"}"}}]}}]}`)
			return
		}
		var request struct {
			Messages []nativeMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		found := false
		for _, message := range request.Messages {
			if message.Role == "tool" && message.ToolCallID == "call-1" && strings.Contains(message.Content, "已打开") {
				found = true
			}
		}
		if !found {
			t.Errorf("missing native tool result: %+v", request.Messages)
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"<speak>灯已打开。</speak>"}}]}`)
	}))
	defer model.Close()
	cfg := defaultConfig()
	cfg.IntentMode = intentModeLLM
	cfg.LLMURL = model.URL
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: mcpHTTP.URL}}
	mgr := newMCPManager()
	if report := mgr.Connect(context.Background(), cfg); report.Servers != 1 {
		t.Fatalf("connect: %+v", report)
	}
	defer mgr.Close()
	app := newApp(cfg, "")
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 2)
	dialogue := &nativeDialogue{}
	app.runNativeIntentDialogue(context.Background(), newLLMClient(cfg), mgr, cfg, "打开灯", dialogue)
	if calls.Load() != 0 || dialogue.pending == nil {
		t.Fatal("tool ran before confirmation")
	}
	question := <-app.voicePrompts
	if !question.waitForReply {
		t.Fatal("confirmation did not wait for reply")
	}
	app.runNativeIntentDialogue(context.Background(), newLLMClient(cfg), mgr, cfg, "确认执行", dialogue)
	if calls.Load() != 1 || app.state().Intent.LastResult != "灯已打开。" {
		t.Fatalf("calls = %d, status = %+v", calls.Load(), app.state().Intent)
	}
}

func TestNativeDialogueRejectsMissingExplicitMemoryUpdate(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"<speak>好，我记下了。</speak>"}}]}`))
	}))
	defer server.Close()
	cfg := defaultConfig()
	cfg.LLMURL = server.URL
	cfg.MemoryEnabled = true
	app := newApp(cfg, filepath.Join(t.TempDir(), "settings.json"))
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 1)
	app.runNativeIntentDialogue(context.Background(), newLLMClient(cfg), newMCPManager(), cfg, "记住我喜欢绿茶", &nativeDialogue{})
	got, err := app.memory.load("")
	if err != nil || got.Turn != 0 {
		t.Fatalf("memory = %+v, error = %v", got, err)
	}
	select {
	case spoken := <-app.voicePrompts:
		if strings.Contains(spoken.text, "记下") {
			t.Fatalf("false success spoken: %q", spoken.text)
		}
	default:
		t.Fatal("missing error announcement")
	}
}
