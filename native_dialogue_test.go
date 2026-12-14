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

func TestNativeDialogueSelfCorrectsUninspectedTool(t *testing.T) {
	var calls atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "set_switch", InputSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string"},
			"on":   map[string]any{"type": "boolean"},
		},
		"required": []string{"name", "on"},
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
			// 跳过搜索/检查，直接调用未检查的工具。
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"bad-1","type":"function","function":{"name":"panel__set_switch","arguments":"{\"name\":\"灯\",\"on\":true}"}}]}}]}`)
			return
		case 2:
			// 纠正后先搜索。
			var request struct {
				Messages []nativeMessage `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			found := false
			for _, message := range request.Messages {
				if message.Role == "user" && strings.Contains(message.Content, "尚未检查") {
					found = true
				}
			}
			if !found {
				t.Errorf("missing self-correction prompt: %+v", request.Messages)
			}
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"search-1","type":"function","function":{"name":"search_tools","arguments":"{\"query\":\"switch\"}"}}]}}]}`)
			return
		case 3:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"inspect-1","type":"function","function":{"name":"inspect_tool","arguments":"{\"name\":\"panel__set_switch\"}"}}]}}]}`)
			return
		case 4:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"call-1","type":"function","function":{"name":"panel__set_switch","arguments":"{\"name\":\"灯\",\"on\":true}"}}]}}]}`)
			return
		default:
			fmt.Fprint(w, `{"choices":[{"message":{"content":"<speak>灯已打开。</speak>"}}]}`)
		}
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
	app.voicePrompts = make(chan spokenMessage, 1)
	app.runNativeIntentDialogue(context.Background(), newLLMClient(cfg), mgr, cfg, "打开灯", &nativeDialogue{})

	if calls.Load() != 1 {
		t.Fatalf("switch called %d times, want 1 after self-correction", calls.Load())
	}
	if app.state().Intent.LastResult != "灯已打开。" {
		t.Fatalf("last result = %+v, want 灯已打开。", app.state().Intent)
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
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"switch-call","type":"function","function":{"name":"panel__switch","arguments":"{\"name\":\"门口灯\"}"}}]}}]}`)
		default:
			fmt.Fprint(w, `{"choices":[{"message":{"content":"<speak>门口灯已打开。</speak>"}}]}`)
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
	app.runNativeIntentDialogue(ctx, client, mgr, cfg, "打开门口灯，不用确认", dialogue)
	if calls.Load() != 1 || dialogue.pending != nil || dialogue.confirmationWaived {
		t.Fatalf("explicit waiver did not execute exactly once: calls=%d, dialogue=%+v", calls.Load(), dialogue)
	}
	if answer := <-app.voicePrompts; answer.waitForReply {
		t.Fatalf("explicit waiver still requested confirmation: %+v", answer)
	}

	app.runNativeIntentDialogue(ctx, client, mgr, cfg, "打开门口灯", dialogue)
	if calls.Load() != 1 || dialogue.pending == nil {
		t.Fatalf("confirmation waiver leaked to a later action: calls=%d, pending=%+v", calls.Load(), dialogue.pending)
	}
	if question := <-app.voicePrompts; !question.waitForReply || !strings.Contains(question.text, "确认执行") {
		t.Fatalf("later action should require confirmation: %+v", question)
	}
}

func nativeContractTestServer(t *testing.T, listResult string, contract map[string]any, writeHandler func(map[string]any) string, readHandler func(map[string]any) string) (*httptest.Server, *atomic.Int32, *atomic.Int32) {
	t.Helper()
	var listCalls, entityCalls atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_entities",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
	}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
		listCalls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: listResult}}}, nil, nil
	})
	writeTool := &mcp.Tool{Name: "set_entity", InputSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string"},
			"on":   map[string]any{"type": "boolean"},
		},
		"required": []string{"name", "on"},
	}}
	if contract != nil {
		writeTool.Meta = mcp.Meta{toolContractKey: contract}
	}
	mcp.AddTool(server, writeTool, func(_ context.Context, _ *mcp.CallToolRequest, args map[string]any) (*mcp.CallToolResult, any, error) {
		entityCalls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: writeHandler(args)}}}, nil, nil
	})
	readTool := &mcp.Tool{
		Name:        "get_entity",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"name": map[string]any{"type": "string"}},
			"required":   []string{"name"},
		},
	}
	if contract != nil {
		readTool.Meta = mcp.Meta{toolContractKey: contract}
	}
	mcp.AddTool(server, readTool, func(_ context.Context, _ *mcp.CallToolRequest, args map[string]any) (*mcp.CallToolResult, any, error) {
		entityCalls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: readHandler(args)}}}, nil, nil
	})
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(httpServer.Close)
	return httpServer, &listCalls, &entityCalls
}

func nativeEntityPreflightContract() map[string]any {
	return map[string]any{
		"version": 1,
		"preflight": map[string]any{
			"type": "entity-list", "listTool": "list_entities", "argField": "name",
			"nameField": "name", "aliasFields": []any{"alias"},
			"onAmbiguous": "clarify", "onMiss": "reject", "fanOut": true,
		},
	}
}

func TestNativeDialogueLooksUpEntityNameBeforeExecution(t *testing.T) {
	var modelCalls atomic.Int32
	entityNames := make(chan string, 1)
	mcpHTTP, listCalls, entityCalls := nativeContractTestServer(t,
		`{"entities":[{"name":"客厅灯","pin":17}]}`,
		nativeEntityPreflightContract(),
		func(args map[string]any) string {
			entityNames <- args["name"].(string)
			return "已打开"
		},
		func(args map[string]any) string { return "" },
	)

	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch modelCalls.Add(1) {
		case 1:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"search-entities","type":"function","function":{"name":"search_tools","arguments":"{\"query\":\"entity\"}"}}]}}]}`)
			return
		case 2:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"inspect-entity","type":"function","function":{"name":"inspect_tool","arguments":"{\"name\":\"panel__set_entity\"}"}}]}}]}`)
			return
		case 3:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"wrong-name","type":"function","function":{"name":"panel__set_entity","arguments":"{\"name\":\"客厅的灯\",\"on\":true}"}}]}}]}`)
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
					if json.Unmarshal([]byte(toolCall.Function.Arguments), &args) == nil && args["name"] == "客厅灯" {
						foundCorrectedCall = true
					}
				}
			}
			if !foundCorrectedCall {
				t.Error("model history did not use the name from list_entities")
			}
			fmt.Fprint(w, `{"choices":[{"message":{"content":"<speak>客厅灯已打开。</speak>"}}]}`)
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
	app.runNativeIntentDialogue(context.Background(), newLLMClient(cfg), mgr, cfg, "打开我的客厅灯，不用确认", d)
	if got := modelCalls.Load(); got != 4 {
		t.Fatalf("model calls = %d, want 4", got)
	}
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("entity-list calls = %d, want 1 (preflight reuses the TTL cache)", got)
	}
	if got := entityCalls.Load(); got != 1 {
		t.Fatalf("entity calls = %d, want 1", got)
	}
	if got := <-entityNames; got != "客厅灯" {
		t.Fatalf("entity name = %q, want listed name 客厅灯", got)
	}
	if d.confirmationWaived || d.pending != nil {
		t.Fatalf("confirmation waiver or pending call leaked: %+v", d)
	}
	if answer := <-app.voicePrompts; answer.waitForReply {
		t.Fatalf("explicit waiver still requested confirmation: %+v", answer)
	}
}

func TestNativeDialogueLooksUpEntityNameBeforeGettingState(t *testing.T) {
	var modelCalls atomic.Int32
	entityNames := make(chan string, 1)
	mcpHTTP, listCalls, entityCalls := nativeContractTestServer(t,
		`{"entities":[{"name":"客厅灯","alias":"lamp"}]}`,
		nativeEntityPreflightContract(),
		func(args map[string]any) string { return "" },
		func(args map[string]any) string {
			entityNames <- args["name"].(string)
			return "已打开"
		},
	)

	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch modelCalls.Add(1) {
		case 1:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"search-entities","type":"function","function":{"name":"search_tools","arguments":"{\"query\":\"entity\"}"}}]}}]}`)
		case 2:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"inspect-entity","type":"function","function":{"name":"inspect_tool","arguments":"{\"name\":\"panel__get_entity\"}"}}]}}]}`)
		case 3:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"guessed-name","type":"function","function":{"name":"panel__get_entity","arguments":"{\"name\":\"客厅的灯\"}"}}]}}]}`)
			return
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"<speak>客厅灯已经打开。</speak>"}}]}`)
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
	app.runNativeIntentDialogue(context.Background(), newLLMClient(cfg), mgr, cfg, "打开客厅的灯", &nativeDialogue{})
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("list_entities calls = %d, want 1 before get_entity", got)
	}
	if got := entityCalls.Load(); got != 1 {
		t.Fatalf("get_entity calls = %d, want 1", got)
	}
	if got := <-entityNames; got != "客厅灯" {
		t.Fatalf("get_entity name = %q, want listed name 客厅灯", got)
	}
	if got := modelCalls.Load(); got != 4 {
		t.Fatalf("model calls = %d, want 4", got)
	}
}

func TestNativeDialogueClarifiesAmbiguousEntityNameBeforeGettingState(t *testing.T) {
	var modelCalls atomic.Int32
	mcpHTTP, listCalls, entityCalls := nativeContractTestServer(t,
		`{"entities":[
			{"name":"门口左灯","alias":"lamp-left"},
			{"name":"门口右灯","alias":"lamp-right"}
		]}`,
		nativeEntityPreflightContract(),
		func(args map[string]any) string { return "" },
		func(args map[string]any) string { return "实体状态" },
	)

	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch modelCalls.Add(1) {
		case 1:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"search-entities","type":"function","function":{"name":"search_tools","arguments":"{\"query\":\"entity\"}"}}]}}]}`)
		case 2:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"inspect-entity","type":"function","function":{"name":"inspect_tool","arguments":"{\"name\":\"panel__get_entity\"}"}}]}}]}`)
		case 3:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"guessed-name","type":"function","function":{"name":"panel__get_entity","arguments":"{\"name\":\"门口左灯\"}"}}]}}]}`)
		case 4:
			var request struct {
				Messages []nativeMessage `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			foundCandidates := false
			for _, message := range request.Messages {
				if message.Role == "system" && strings.Contains(message.Content, "左灯") && strings.Contains(message.Content, "右灯") {
					foundCandidates = true
				}
			}
			if !foundCandidates {
				t.Error("model was not told to clarify between both listed entities")
			}
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"clarify","type":"function","function":{"name":"audio_wake_clarify","arguments":"{}"}}]}}]}`)
		default:
			fmt.Fprint(w, `{"choices":[{"message":{"content":"<speak>你指的是门口左灯还是门口右灯？</speak>"}}]}`)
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
	app.runNativeIntentDialogue(context.Background(), newLLMClient(cfg), mgr, cfg, "打开门口的灯", &nativeDialogue{})
	if got := entityCalls.Load(); got != 0 {
		t.Fatalf("get_entity calls = %d, want no call for an ambiguous entity", got)
	}
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("list_entities calls = %d, want 1", got)
	}
	if got := modelCalls.Load(); got != 5 {
		t.Fatalf("model calls = %d, want 5", got)
	}
	select {
	case question := <-app.voicePrompts:
		if !question.waitForReply || question.text != "你指的是门口左灯还是门口右灯？" {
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

// TestNativeDialogueRejectsStateClaimWithoutToolCall 回归：模型未调用任何工具
// 却宣称“已关闭/回读确认正常”这类状态结论（复述历史或记忆）时，
// 系统不得照念，必须要求重新调用工具，最终以失败提示收尾。
func TestNativeDialogueRejectsStateClaimWithoutToolCall(t *testing.T) {
	var requests atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		fmt.Fprint(w, `{"choices":[{"message":{"content":"<speak>卧室摄像头已经关闭了，回读确认状态正常。</speak>"}}]}`)
	}))
	defer model.Close()

	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name: "read_state", InputSchema: map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}}},
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"state":"off"}`}}}, nil, nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	mcpHTTP := httptest.NewServer(handler)
	defer mcpHTTP.Close()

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
	app.runNativeIntentDialogue(context.Background(), newLLMClient(cfg), mgr, cfg, "关闭卧室摄像头不用确认", &nativeDialogue{})

	if got := app.state().Intent.LastResult; strings.Contains(got, "已经关闭") {
		t.Fatalf("false confirmation spoken: %q", got)
	}
	message := <-app.voicePrompts
	if strings.Contains(message.text, "已经关闭") || strings.Contains(message.text, "回读确认") {
		t.Fatalf("spoken text repeats unverified claim: %q", message.text)
	}
	if requests.Load() < 2 {
		t.Fatalf("model requests = %d, want a re-prompt without tool call", requests.Load())
	}
}
