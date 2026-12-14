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
		switch modelCalls {
		case 1:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"search-1","type":"function","function":{"name":"search_tools","arguments":"{\"query\":\"switch\"}"}}]}}]}`)
			return
		case 2:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"inspect-1","type":"function","function":{"name":"inspect_tool","arguments":"{\"name\":\"panel__switch\"}"}}]}}]}`)
			return
		case 3:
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
	// 验证确认流程本身，需显式开启“同一人确认”。
	cfg.ConfirmSamePerson = true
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
	app.runNativeIntentDialogue(context.Background(), newLLMClient(cfg), mgr, cfg, "确认打开灯", dialogue)
	if calls.Load() != 1 || app.state().Intent.LastResult != "灯已打开。" {
		t.Fatalf("calls = %d, status = %+v", calls.Load(), app.state().Intent)
	}
}

func TestNativeDialogueExplicitConfirmationWaiverAppliesOnlyToCurrentAction(t *testing.T) {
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
	var modelCalls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch modelCalls.Add(1) {
		case 1, 5:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"search-switch","type":"function","function":{"name":"search_tools","arguments":"{\"query\":\"switch\"}"}}]}}]}`)
		case 2, 6:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"inspect-switch","type":"function","function":{"name":"inspect_tool","arguments":"{\"name\":\"panel__switch\"}"}}]}}]}`)
		case 3, 7:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"switch-call","type":"function","function":{"name":"panel__switch","arguments":"{\"name\":\"摄像头\"}"}}]}}]}`)
		default:
			fmt.Fprint(w, `{"choices":[{"message":{"content":"<speak>摄像头已打开。</speak>"}}]}`)
		}
	}))
	defer model.Close()

	cfg := defaultConfig()
	cfg.IntentMode, cfg.LLMURL = intentModeLLM, model.URL
	// 验证确认流程本身，需显式开启“同一人确认”。
	cfg.ConfirmSamePerson = true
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
	ctx := context.WithValue(context.Background(), speakerTurnKey{}, speakerTurn{
		Speaker: speakerIdentity{ID: "owner", Name: "张三", Reliable: true},
	})
	client := newLLMClient(cfg)
	app.runNativeIntentDialogue(ctx, client, mgr, cfg, "打开摄像头，不用确认", dialogue)
	if calls.Load() != 1 || dialogue.pending != nil || dialogue.confirmationWaived {
		t.Fatalf("explicit waiver did not execute exactly once: calls=%d, dialogue=%+v", calls.Load(), dialogue)
	}
	if answer := <-app.voicePrompts; answer.waitForReply {
		t.Fatalf("explicit waiver still requested confirmation: %+v", answer)
	}

	app.runNativeIntentDialogue(ctx, client, mgr, cfg, "打开摄像头", dialogue)
	if calls.Load() != 1 || dialogue.pending == nil {
		t.Fatalf("confirmation waiver leaked to a later action: calls=%d, pending=%+v", calls.Load(), dialogue.pending)
	}
	if question := <-app.voicePrompts; !question.waitForReply || !strings.Contains(question.text, "确认执行") {
		t.Fatalf("later action should require confirmation: %+v", question)
	}
}

func TestNativeDialogueLooksUpSwitchNameBeforeExecution(t *testing.T) {
	var listCalls, switchCalls, modelCalls atomic.Int32
	switchNames := make(chan string, 1)
	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_switches",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
	}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
		listCalls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"switches":[{"name":"摄像头","pin":17}]}`}}}, nil, nil
	})
	mcp.AddTool(server, &mcp.Tool{Name: "set_switch", InputSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string"},
			"on":   map[string]any{"type": "boolean"},
		},
		"required": []string{"name", "on"},
	}}, func(_ context.Context, _ *mcp.CallToolRequest, args map[string]any) (*mcp.CallToolResult, any, error) {
		switchCalls.Add(1)
		switchNames <- args["name"].(string)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "已打开摄像头"}}}, nil, nil
	})
	mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer mcpHTTP.Close()

	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch modelCalls.Add(1) {
		case 1:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"search-switches","type":"function","function":{"name":"search_tools","arguments":"{\"query\":\"switch\"}"}}]}}]}`)
			return
		case 2:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"inspect-switch","type":"function","function":{"name":"inspect_tool","arguments":"{\"name\":\"panel__set_switch\"}"}}]}}]}`)
			return
		case 3:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"wrong-name","type":"function","function":{"name":"panel__set_switch","arguments":"{\"name\":\"摄像头开关\",\"on\":true}"}}]}}]}`)
			return
		default:
			var request struct {
				Messages []struct {
					Role      string `json:"role"`
					ToolCalls []struct {
						Function struct {
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			foundCorrectedCall := false
			for _, message := range request.Messages {
				for _, toolCall := range message.ToolCalls {
					var args map[string]any
					if json.Unmarshal([]byte(toolCall.Function.Arguments), &args) == nil && args["name"] == "摄像头" {
						foundCorrectedCall = true
					}
				}
			}
			if !foundCorrectedCall {
				t.Error("model history did not use the alias from list_switches")
			}
			fmt.Fprint(w, `{"choices":[{"message":{"content":"<speak>摄像头已打开。</speak>"}}]}`)
		}
	}))
	defer model.Close()

	cfg := defaultConfig()
	cfg.IntentMode, cfg.LLMURL = intentModeLLM, model.URL
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: mcpHTTP.URL}}
	mgr := newMCPManager()
	if report := mgr.Connect(context.Background(), cfg); report.Servers != 1 {
		t.Fatalf("connect: %+v", report)
	}
	defer mgr.Close()

	app := newApp(cfg, "")
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 1)
	d := &nativeDialogue{}
	app.runNativeIntentDialogue(context.Background(), newLLMClient(cfg), mgr, cfg, "打开我的摄像头，不用确认", d)
	if got := modelCalls.Load(); got != 4 {
		t.Fatalf("model calls = %d, want 4", got)
	}
	if got := listCalls.Load(); got != 2 {
		t.Fatalf("switch-list calls = %d, want 2 (lookup before planning and execution)", got)
	}
	if got := switchCalls.Load(); got != 1 {
		t.Fatalf("switch calls = %d, want 1", got)
	}
	if got := <-switchNames; got != "摄像头" {
		t.Fatalf("switch name = %q, want listed name 摄像头", got)
	}
	if d.confirmationWaived || d.pending != nil {
		t.Fatalf("confirmation waiver or pending call leaked: %+v", d)
	}
	if answer := <-app.voicePrompts; answer.waitForReply {
		t.Fatalf("explicit waiver still requested confirmation: %+v", answer)
	}
}

func TestNativeDialogueLooksUpSwitchNameBeforeGettingState(t *testing.T) {
	var listCalls, getCalls, modelCalls atomic.Int32
	switchNames := make(chan string, 1)
	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_switches",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
	}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
		listCalls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"switches":[{"name":"camera-1","alias":"摄像头"}]}`}}}, nil, nil
	})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_switch",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string"},
			},
			"required": []string{"name"},
		},
	}, func(_ context.Context, _ *mcp.CallToolRequest, args map[string]any) (*mcp.CallToolResult, any, error) {
		getCalls.Add(1)
		switchNames <- args["name"].(string)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "摄像头已打开"}}}, nil, nil
	})
	mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer mcpHTTP.Close()

	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch modelCalls.Add(1) {
		case 1:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"search-switches","type":"function","function":{"name":"search_tools","arguments":"{\"query\":\"switch\"}"}}]}}]}`)
		case 2:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"inspect-switch","type":"function","function":{"name":"inspect_tool","arguments":"{\"name\":\"panel__get_switch\"}"}}]}}]}`)
		case 3:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"guessed-name","type":"function","function":{"name":"panel__get_switch","arguments":"{\"name\":\"摄像头开关\"}"}}]}}]}`)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"<speak>摄像头已经打开。</speak>"}}]}`)
	}))
	defer model.Close()

	cfg := defaultConfig()
	cfg.IntentMode, cfg.LLMURL = intentModeLLM, model.URL
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: mcpHTTP.URL}}
	mgr := newMCPManager()
	if report := mgr.Connect(context.Background(), cfg); report.Servers != 1 {
		t.Fatalf("connect: %+v", report)
	}
	defer mgr.Close()

	app := newApp(cfg, "")
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 1)
	app.runNativeIntentDialogue(context.Background(), newLLMClient(cfg), mgr, cfg, "打开我的摄像头", &nativeDialogue{})
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("list_switches calls = %d, want 1 before get_switch", got)
	}
	if got := getCalls.Load(); got != 1 {
		t.Fatalf("get_switch calls = %d, want 1", got)
	}
	if got := <-switchNames; got != "摄像头" {
		t.Fatalf("get_switch name = %q, want listed alias 摄像头", got)
	}
	if got := modelCalls.Load(); got != 4 {
		t.Fatalf("model calls = %d, want 4", got)
	}
}

func TestNativeDialogueClarifiesAmbiguousSwitchNameBeforeGettingState(t *testing.T) {
	var listCalls, getCalls, modelCalls atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_switches",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
	}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
		listCalls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"switches":[
			{"name":"camera-left","alias":"摄像头左"},
			{"name":"camera-right","alias":"摄像头右"}
		]}`}}}, nil, nil
	})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_switch",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string"},
			},
			"required": []string{"name"},
		},
	}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
		getCalls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "开关状态"}}}, nil, nil
	})
	mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer mcpHTTP.Close()

	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch modelCalls.Add(1) {
		case 1:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"search-switches","type":"function","function":{"name":"search_tools","arguments":"{\"query\":\"switch\"}"}}]}}]}`)
		case 2:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"inspect-switch","type":"function","function":{"name":"inspect_tool","arguments":"{\"name\":\"panel__get_switch\"}"}}]}}]}`)
		case 3:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"guessed-name","type":"function","function":{"name":"panel__get_switch","arguments":"{\"name\":\"摄像头左\"}"}}]}}]}`)
		case 4:
			var request struct {
				Messages []nativeMessage `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			foundCandidates := false
			for _, message := range request.Messages {
				if message.Role == "system" && strings.Contains(message.Content, "摄像头左") && strings.Contains(message.Content, "摄像头右") {
					foundCandidates = true
				}
			}
			if !foundCandidates {
				t.Error("model was not told to clarify between both listed devices")
			}
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"clarify","type":"function","function":{"name":"audio_wake_clarify","arguments":"{}"}}]}}]}`)
		default:
			fmt.Fprint(w, `{"choices":[{"message":{"content":"<speak>你指的是左边还是右边的摄像头？</speak>"}}]}`)
		}
	}))
	defer model.Close()

	cfg := defaultConfig()
	cfg.IntentMode, cfg.LLMURL = intentModeLLM, model.URL
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: mcpHTTP.URL}}
	mgr := newMCPManager()
	if report := mgr.Connect(context.Background(), cfg); report.Servers != 1 {
		t.Fatalf("connect: %+v", report)
	}
	defer mgr.Close()

	app := newApp(cfg, "")
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 1)
	app.runNativeIntentDialogue(context.Background(), newLLMClient(cfg), mgr, cfg, "打开摄像头", &nativeDialogue{})
	if got := getCalls.Load(); got != 0 {
		t.Fatalf("get_switch calls = %d, want no call for an ambiguous device", got)
	}
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("list_switches calls = %d, want 1", got)
	}
	if got := modelCalls.Load(); got != 5 {
		t.Fatalf("model calls = %d, want 5", got)
	}
	select {
	case question := <-app.voicePrompts:
		if !question.waitForReply || question.text != "你指的是左边还是右边的摄像头？" {
			t.Fatalf("clarification = %+v", question)
		}
	default:
		t.Fatal("clarification was not queued for speech")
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
			var modelCalls atomic.Int32
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				message := map[string]any{"content": "<speak>已经记下了。</speak>"}
				if mode == "legacy" {
					content := `{"action":"reply","text":"已经记下了。"}`
					switch modelCalls.Add(1) {
					case 1:
						content = `{"action":"tool","tool":"search_tools","arguments":{"query":"memory"}}`
					case 2:
						content = `{"action":"tool","tool":"inspect_tool","arguments":{"name":"memory__create_entities"}}`
					case 3:
						content = fmt.Sprintf(`{"action":"tool","tool":"memory__create_entities","arguments":%s}`, raw)
					}
					message["content"] = content
				} else if mode == "native" {
					call := func(id, name, arguments string) map[string]any {
						return map[string]any{"tool_calls": []any{map[string]any{
							"id": id, "type": "function",
							"function": map[string]any{"name": name, "arguments": arguments},
						}}}
					}
					switch modelCalls.Add(1) {
					case 1:
						message = call("search-memory", "search_tools", `{"query":"memory"}`)
					case 2:
						message = call("inspect-memory", "inspect_tool", `{"name":"memory__create_entities"}`)
					case 3:
						message = call("memory-call", "memory__create_entities", string(raw))
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": message}}})
			}))
			defer model.Close()
			cfg := defaultConfig()
			cfg.IntentMode = intentModeLLM
			cfg.LLMURL = model.URL
			// 验证确认流程本身，需显式开启“同一人确认”。
			cfg.ConfirmSamePerson = true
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
