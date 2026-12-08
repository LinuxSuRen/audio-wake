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

func TestMemoryToolConfirmationDoesNotSpeakTechnicalDetails(t *testing.T) {
	for _, mode := range []string{"legacy", "native", "native-rule"} {
		t.Run(mode, func(t *testing.T) {
			args := map[string]any{"entities": []any{map[string]any{
				"entityType": "用户", "name": "花花记住", "observations": []any{"用户的名字是花花记住"},
			}}}
			raw, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			server := mcp.NewServer(&mcp.Implementation{Name: "memory", Version: "1"}, nil)
			mcp.AddTool(server, &mcp.Tool{
				Name:  "create_entities",
				Title: "memory__create_entities",
				InputSchema: map[string]any{
					"type": "object", "required": []string{"entities"},
					"properties": map[string]any{"entities": map[string]any{"type": "array", "items": map[string]any{"type": "object"}}},
				},
			}, func(_ context.Context, _ *mcp.CallToolRequest, got map[string]any) (*mcp.CallToolResult, any, error) {
				gotRaw, err := json.Marshal(got)
				if err != nil || string(gotRaw) != string(raw) {
					t.Errorf("tool arguments = %s, error = %v", gotRaw, err)
				}
				calls.Add(1)
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "已保存"}}}, nil, nil
			})
			mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
			defer mcpHTTP.Close()
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				message := map[string]any{"content": "<speak>已经记下了。</speak>"}
				if mode == "legacy" {
					content := `{"action":"reply","text":"已经记下了。"}`
					if calls.Load() == 0 {
						content = fmt.Sprintf(`{"action":"tool","tool":"memory__create_entities","arguments":%s}`, raw)
					}
					message["content"] = content
				} else if calls.Load() == 0 {
					message = map[string]any{"tool_calls": []any{map[string]any{
						"id": "memory-call", "type": "function",
						"function": map[string]any{"name": "memory__create_entities", "arguments": string(raw)},
					}}}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": message}}})
			}))
			defer model.Close()
			cfg := defaultConfig()
			cfg.IntentMode = intentModeLLM
			cfg.LLMURL = model.URL
			cfg.MCPServers = []MCPServerConfig{{Name: "memory", URL: mcpHTTP.URL}}
			if mode == "native-rule" {
				cfg.IntentMode = intentModeHybrid
				cfg.IntentRules = []IntentRule{{Keywords: []string{"记住"}, Tool: "memory.create_entities", Args: args}}
			}
			mgr := newMCPManager()
			if report := mgr.Connect(context.Background(), cfg); report.Servers != 1 {
				t.Fatalf("connect: %+v", report)
			}
			defer mgr.Close()
			app := newApp(cfg, "")
			app.running = true
			app.voicePrompts = make(chan spokenMessage, 2)
			client := newLLMClient(cfg)
			d, nd := &dialogue{}, &nativeDialogue{}
			run := func(text string) {
				if mode == "legacy" {
					app.runIntentDialogue(context.Background(), client, mgr, cfg, text, d)
				} else {
					app.runNativeIntentDialogue(context.Background(), client, mgr, cfg, text, nd)
				}
			}
			run("记住这条信息")
			select {
			case message := <-app.voicePrompts:
				if !message.waitForReply || !strings.Contains(message.text, "确认执行") || !strings.Contains(message.text, "取消") {
					t.Fatalf("missing operation confirmation: %+v", message)
				}
				for _, technical := range []string{"memory", "create_entities", "entities", "entityType", "observations", "{", "["} {
					if strings.Contains(message.text, technical) {
						t.Errorf("technical detail %q was spoken: %q", technical, message.text)
					}
				}
			default:
				t.Fatal("confirmation was not queued")
			}
			if state := app.state(); calls.Load() != 0 || state.Intent.LastTool != "memory.create_entities" || state.Intent.LastArgs != string(raw) {
				t.Fatalf("operation ran early or diagnostic details lost: calls=%d, intent=%+v", calls.Load(), state.Intent)
			}
			run("确认执行")
			if calls.Load() != 1 || app.state().Intent.LastResult != "已经记下了。" {
				t.Fatalf("confirmed operation failed: calls=%d, intent=%+v", calls.Load(), app.state().Intent)
			}
		})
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
