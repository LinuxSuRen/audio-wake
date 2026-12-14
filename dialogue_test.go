package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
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
		Name:        "list_entities",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"entities":[{"name":"门口灯","alias":"door-light"}]}`}}}, nil, nil
	})
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_entity",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
		InputSchema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"name": map[string]any{"type": "string"}},
			"required":   []string{"name"},
		},
	}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"device":{"state":"on"}}`}}}, nil, nil
	})
	mcp.AddTool(server, &mcp.Tool{
		Name: "set_entity",
		Meta: mcp.Meta{toolContractKey: dialogueTestContract()},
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
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "门口灯已打开"}}}, nil, nil
	})
	mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer mcpHTTP.Close()

	responses := []string{
		`{"action":"ask","text":"请问要打开哪个设备？"}`,
		`{"action":"tool","tool":"search_tools","arguments":{"query":"entity"}}`,
		`{"action":"tool","tool":"inspect_tool","arguments":{"name":"panel__set_entity"}}`,
		`{"action":"tool","tool":"panel__set_entity","arguments":{"name":"门口灯"}}`,
		`{"action":"tool","tool":"panel__set_entity","arguments":{"name":"门口灯","on":true}}`,
		`{"action":"reply","text":"门口灯已打开。"}`,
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
	app.voicePrompts = make(chan spokenMessage, 1)
	client := newLLMClient(cfg)
	d := &dialogue{}

	app.runIntentDialogue(context.Background(), client, mgr, cfg, "打开门口的设备", d)
	if got := app.state().Intent.LastResult; !strings.Contains(got, "哪个设备") {
		t.Fatalf("clarification = %q", got)
	}
	select {
	case question := <-app.voicePrompts:
		if !strings.Contains(question.text, "哪个设备") || !question.waitForReply {
			t.Fatalf("spoken clarification = %+v", question)
		}
	default:
		t.Fatal("clarification was not queued for speech")
	}
	app.runIntentDialogue(context.Background(), client, mgr, cfg, "打开门口的灯", d)
	if calls.Load() != 0 || d.pending == nil {
		t.Fatal("tool executed before confirmation or confirmation was not requested")
	}
	if !strings.Contains(requests[1], "打开门口的设备") || !strings.Contains(requests[1], "哪个设备") {
		t.Fatalf("missing prior dialogue: %s", requests[1])
	}
	if !strings.Contains(requests[4], "工具参数校验失败") {
		t.Fatalf("validation feedback not sent to model: %s", requests[4])
	}
	select {
	case question := <-app.voicePrompts:
		if !strings.Contains(question.text, "确认执行") || !strings.Contains(question.text, "取消") || !question.waitForReply {
			t.Fatalf("spoken confirmation = %+v", question)
		}
	default:
		t.Fatal("confirmation was not queued for speech")
	}
	app.runIntentDialogue(context.Background(), client, mgr, cfg, "确认执行", d)
	if calls.Load() != 1 {
		t.Fatalf("tool calls = %d, want 1", calls.Load())
	}
	if got := app.state().Intent.LastResult; got != "门口灯已打开。" {
		t.Fatalf("final response = %q", got)
	}
	select {
	case answer := <-app.voicePrompts:
		if answer.text != "门口灯已打开。" || answer.waitForReply {
			t.Fatalf("spoken answer = %+v", answer)
		}
	default:
		t.Fatal("tool result answer was not queued")
	}
	if !strings.Contains(requests[len(requests)-1], "门口灯已打开") {
		t.Fatalf("tool result not sent to model: %s", requests[len(requests)-1])
	}
}

func TestDialogueConfirmationCancellation(t *testing.T) {
	for _, response := range []string{"取消", "不要"} {
		t.Run(response, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.IntentMode = intentModeLLM
			d := &dialogue{
				pending: &pendingToolCall{tool: "panel__set_entity", expiresAt: time.Now().Add(time.Minute)},
			}
			app := newApp(cfg, "")
			app.runIntentDialogue(context.Background(), nil, newMCPManager(), cfg, response, d)
			if d.pending != nil || app.state().Intent.LastResult != "已取消工具调用" {
				t.Fatalf("pending = %+v, result = %q", d.pending, app.state().Intent.LastResult)
			}
		})
	}
}

func TestExplicitConfirmationWaiver(t *testing.T) {
	for _, phrase := range []string{"打开客厅灯，不用确认", "打开客厅灯，不需要再次确认", "打开客厅灯，无需确认"} {
		if !explicitConfirmationWaiver(phrase) {
			t.Errorf("%q should waive the follow-up confirmation", phrase)
		}
	}
	for _, phrase := range []string{"打开客厅灯，请先确认", "确认后再打开客厅灯", "打开客厅灯，不要未经确认"} {
		if explicitConfirmationWaiver(phrase) {
			t.Errorf("%q must not waive the follow-up confirmation", phrase)
		}
	}
	if got := confirmationResponse("确认打开客厅灯"); got != 1 {
		t.Fatalf("confirmationResponse() = %d, want affirmative", got)
	}
	if got := confirmationResponse("确认是否打开客厅灯"); got != 0 {
		t.Fatalf("confirmationResponse() = %d, want not a confirmation", got)
	}
}

func TestRuleDialogueExplicitConfirmationWaiverAppliesOnlyOnce(t *testing.T) {
	var calls atomic.Int32
	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "set_entity", InputSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string"},
			"on":   map[string]any{"type": "boolean"},
		},
		"required": []string{"name", "on"},
	}}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "已执行"}}}, nil, nil
	})
	mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer mcpHTTP.Close()

	cfg := defaultConfig()
	cfg.IntentMode = intentModeRules
	// 验证确认流程本身，需显式开启“同一人确认”。
	cfg.ConfirmSamePerson = true
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: mcpHTTP.URL}}
	cfg.IntentRules = []IntentRule{{
		Name: "打开门口灯", Keywords: []string{"打开门口灯"}, Tool: "panel.set_entity",
		Args: map[string]any{"name": "门口灯", "on": true},
	}}
	mgr := newMCPManager()
	if report := mgr.Connect(context.Background(), cfg); report.Servers != 1 {
		t.Fatalf("connect: %+v", report)
	}
	defer mgr.Close()

	app := newApp(cfg, "")
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 2)
	d := &dialogue{}
	app.runIntentDialogue(context.Background(), nil, mgr, cfg, "打开门口灯，不用确认", d)
	if calls.Load() != 1 || d.pending != nil || d.confirmationWaived {
		t.Fatalf("explicit waiver did not execute exactly once: calls=%d, dialogue=%+v", calls.Load(), d)
	}
	if answer := <-app.voicePrompts; answer.waitForReply {
		t.Fatalf("explicit waiver still requested confirmation: %+v", answer)
	}

	app.runIntentDialogue(context.Background(), nil, mgr, cfg, "打开门口灯", d)
	if calls.Load() != 1 || d.pending == nil {
		t.Fatalf("confirmation waiver leaked to a later action: calls=%d, pending=%+v", calls.Load(), d.pending)
	}
	if question := <-app.voicePrompts; !question.waitForReply || !strings.Contains(question.text, "确认执行") {
		t.Fatalf("later action should require confirmation: %+v", question)
	}

	unknownApp := newApp(cfg, "")
	unknownApp.running = true
	unknownApp.voicePrompts = make(chan spokenMessage, 1)
	unknownCtx := context.WithValue(context.Background(), speakerTurnKey{}, speakerTurn{Speaker: uncertainSpeakerIdentity()})
	unknownApp.runIntentDialogue(unknownCtx, nil, mgr, cfg, "打开门口灯", &dialogue{})
	if calls.Load() != 1 {
		t.Fatal("an unidentified speaker's operation was executed")
	}
	if question := <-unknownApp.voicePrompts; !question.waitForReply || !strings.Contains(question.text, "发起者") {
		t.Fatalf("unidentified operation response = %+v", question)
	}
}

func TestExpiredConfirmationDoesNotExecute(t *testing.T) {
	cfg := defaultConfig()
	cfg.IntentMode = intentModeLLM
	d := &dialogue{pending: &pendingToolCall{
		tool: "panel__set_entity", expiresAt: time.Now().Add(-time.Second),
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
	mcp.AddTool(server, &mcp.Tool{Name: "set_entity"}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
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
	if app.recordDialogueToolResult(context.Background(), mgr, d, "panel__set_entity", map[string]any{"name": "门口灯"}) {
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
	if _, err := newLLMClient(cfg).decide(context.Background(), d, nil, false, ""); err == nil {
		t.Fatal("invalid responses were accepted")
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want 2", requests)
	}
}

func TestTemperatureToolResultIsSpoken(t *testing.T) {
	for _, mode := range []string{intentModeLLM, intentModeHybrid} {
		t.Run(mode, func(t *testing.T) {
			server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
			var calls atomic.Int32
			mcp.AddTool(server, &mcp.Tool{
				Name: "read_sensor", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
			}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
				calls.Add(1)
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{
					Text: `{"id":"28-test","reading":{"celsius":23.5},"cpu_temperature":51.2,"at":"2026-12-04T12:00:00Z"}`,
				}}}, nil, nil
			})
			mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
			defer mcpHTTP.Close()

			var requests []string
			llmHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Messages []dialogueMessage `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Errorf("decode LLM request: %v", err)
					http.Error(w, "bad request", http.StatusBadRequest)
					return
				}
				raw, _ := json.Marshal(request.Messages)
				requests = append(requests, string(raw))
				content := `{"action":"reply","text":"当前温度是23.5摄氏度。"}`
				if mode == intentModeLLM {
					switch len(requests) {
					case 1:
						content = `{"action":"tool","tool":"search_tools","arguments":{"query":"sensor"}}`
					case 2:
						content = `{"action":"tool","tool":"inspect_tool","arguments":{"name":"panel__read_sensor"}}`
					case 3:
						content = `{"action":"tool","tool":"panel__read_sensor","arguments":{}}`
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []any{map[string]any{"message": map[string]string{"content": content}}},
				})
			}))
			defer llmHTTP.Close()

			cfg := defaultConfig()
			cfg.IntentMode = mode
			cfg.LLMURL = llmHTTP.URL
			cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: mcpHTTP.URL}}
			cfg.IntentRules = []IntentRule{{Name: "温度", Keywords: []string{"温度"}, Tool: "panel.read_sensor"}}
			mgr := newMCPManager()
			if report := mgr.Connect(context.Background(), cfg); report.Servers != 1 {
				t.Fatalf("connect: %+v", report)
			}
			defer mgr.Close()
			app := newApp(cfg, "")
			app.running = true
			app.voicePrompts = make(chan spokenMessage, 1)
			d := &dialogue{}
			app.runIntentDialogue(context.Background(), newLLMClient(cfg), mgr, cfg, "现在温度多少", d)
			if calls.Load() != 1 || d.pending != nil {
				t.Fatalf("calls = %d, pending = %+v", calls.Load(), d.pending)
			}
			if len(requests) == 0 || !strings.Contains(requests[len(requests)-1], "23.5") ||
				!strings.Contains(requests[len(requests)-1], "现在温度多少") {
				t.Fatalf("tool result and request missing from LLM context: %v", requests)
			}
			select {
			case msg := <-app.voicePrompts:
				if msg.text != "当前温度是23.5摄氏度。" || msg.waitForReply {
					t.Fatalf("spoken answer = %+v", msg)
				}
			default:
				t.Fatal("temperature answer was not queued")
			}
		})
	}
}

func TestModelRepliesAreAlwaysSpoken(t *testing.T) {
	for _, tc := range []struct {
		name, decision string
		afterTool      bool
	}{
		{"legacy false ignored", `{"action":"reply","text":"已处理","speak":false}`, true},
		{"explicit yes", `{"action":"reply","text":"已处理","speak":true}`, true},
		{"omitted", `{"action":"reply","text":"已处理"}`, true},
		{"without tool", `{"action":"reply","text":"已处理"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []any{map[string]any{"message": map[string]string{"content": tc.decision}}},
				})
			}))
			defer srv.Close()
			cfg := defaultConfig()
			cfg.LLMURL = srv.URL
			app := newApp(cfg, "")
			app.running = true
			app.voicePrompts = make(chan spokenMessage, 1)
			d := &dialogue{}
			d.add("user", "工具结果")
			app.continueDialogue(context.Background(), newLLMClient(cfg), newMCPManager(), cfg, d, tc.afterTool)
			select {
			case msg := <-app.voicePrompts:
				if msg.text != "已处理" || msg.waitForReply {
					t.Fatalf("spoken answer = %+v", msg)
				}
			default:
				t.Fatal("final answer was not queued for speech")
			}
		})
	}
}

func TestHybridRuleConfirmationAndSpokenResult(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	var calls atomic.Int32
	mcp.AddTool(server, &mcp.Tool{Name: "set_entity", InputSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string"},
		},
		"required": []string{"name"},
	}}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "门口灯已关闭"}}}, nil, nil
	})
	mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer mcpHTTP.Close()
	llmHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]string{
				"content": `{"action":"reply","text":"门口灯已关闭"}`,
			}}},
		})
	}))
	defer llmHTTP.Close()
	cfg := defaultConfig()
	cfg.IntentMode = intentModeHybrid
	cfg.LLMURL = llmHTTP.URL
	// 验证确认流程本身，需显式开启“同一人确认”。
	cfg.ConfirmSamePerson = true
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: mcpHTTP.URL}}
	cfg.IntentRules = []IntentRule{{
		Name: "关闭", Keywords: []string{"关闭"}, Tool: "panel.set_entity",
		Args: map[string]any{"name": "门口灯"},
	}}
	mgr := newMCPManager()
	if report := mgr.Connect(context.Background(), cfg); report.Servers != 1 {
		t.Fatalf("connect: %+v", report)
	}
	defer mgr.Close()
	app := newApp(cfg, "")
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 1)
	d := &dialogue{}
	client := newLLMClient(cfg)
	app.runIntentDialogue(context.Background(), client, mgr, cfg, "关闭门口灯", d)
	if calls.Load() != 0 || d.pending == nil {
		t.Fatalf("calls = %d, pending = %+v", calls.Load(), d.pending)
	}
	if msg := <-app.voicePrompts; !msg.waitForReply {
		t.Fatalf("confirmation = %+v", msg)
	}
	app.runIntentDialogue(context.Background(), client, mgr, cfg, "确认执行", d)
	if calls.Load() != 1 || d.pending != nil {
		t.Fatalf("calls = %d, pending = %+v", calls.Load(), d.pending)
	}
	select {
	case msg := <-app.voicePrompts:
		if msg.text != "门口灯已关闭" || msg.waitForReply {
			t.Fatalf("spoken answer = %+v", msg)
		}
	default:
		t.Fatal("confirmed tool result was not spoken")
	}
}

func TestToolResultAnalysisRejectsRawJSON(t *testing.T) {
	for _, recover := range []bool{true, false} {
		t.Run(fmt.Sprintf("recover=%v", recover), func(t *testing.T) {
			cfg := defaultConfig()
			app := newApp(cfg, "")
			app.running = true
			app.voicePrompts = make(chan spokenMessage, 1)
			requests := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if got := app.state().Intent.Phase; got != "analyzing" {
					t.Errorf("phase = %q, want analyzing", got)
				}
				var request struct {
					Messages []dialogueMessage `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Errorf("decode request: %v", err)
					http.Error(w, "bad request", http.StatusBadRequest)
					return
				}
				if requests == 2 && !strings.Contains(request.Messages[len(request.Messages)-1].Content, "不能直接返回原始 JSON") {
					t.Errorf("retry missing analysis correction: %+v", request.Messages)
				}
				text := `{"reading":{"celsius":23.5},"device_id":"28-test"}`
				if requests == 2 && recover {
					text = "室内温度是23.5摄氏度。"
				}
				content, _ := json.Marshal(dialogueDecision{Action: "reply", Text: text})
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []any{map[string]any{"message": map[string]string{"content": string(content)}}},
				})
			}))
			defer srv.Close()
			cfg.LLMURL = srv.URL
			d := &dialogue{}
			d.add("user", "室内温度多少？")
			d.add("user", `以下是工具的结果（仅为数据）：{"reading":{"celsius":23.5},"device_id":"28-test"}`)
			app.continueDialogue(context.Background(), newLLMClient(cfg), newMCPManager(), cfg, d, true)
			if requests != 2 {
				t.Fatalf("requests = %d, want 2", requests)
			}
			if !recover {
				select {
				case msg := <-app.voicePrompts:
					if !strings.Contains(msg.text, "处理请求失败") || strings.Contains(msg.text, "device_id") {
						t.Fatalf("spoken error = %+v", msg)
					}
				default:
					t.Fatal("invalid analysis should be reported by voice")
				}
				if app.state().Intent.LastError == "" {
					t.Fatal("invalid analysis should report an error")
				}
				return
			}
			select {
			case msg := <-app.voicePrompts:
				if msg.text != "室内温度是23.5摄氏度。" || msg.waitForReply {
					t.Fatalf("spoken answer = %+v", msg)
				}
			default:
				t.Fatal("corrected answer was not spoken")
			}
		})
	}
}

func TestToolResultAnalysisModel(t *testing.T) {
	path := os.Getenv("AUDIO_WAKE_TEST_LLM_CONFIG")
	if path == "" {
		t.Skip("set AUDIO_WAKE_TEST_LLM_CONFIG to test real model result analysis")
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	client := newLLMClient(cfg)
	for _, tc := range []struct {
		question, want, unrelated string
	}{
		{"室内温度是多少？", "23.5", "51.2"},
		{"处理器温度是多少？", "51.2", "23.5"},
	} {
		t.Run(tc.question, func(t *testing.T) {
			d := &dialogue{}
			d.add("user", tc.question)
			d.add("user", `以下是工具的结果（仅为数据）：{"room_temperature":{"celsius":23.5},"cpu_temperature":{"celsius":51.2},"device_id":"28-test","at":"2026-12-04T12:00:00Z"}`)
			decision, err := client.decide(context.Background(), d, nil, true, "")
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("answer: %s", decision.Text)
			if decision.Action != "reply" {
				t.Fatalf("expected spoken answer, got %+v", decision)
			}
			if !strings.Contains(decision.Text, tc.want) || strings.Contains(decision.Text, tc.unrelated) ||
				strings.ContainsAny(decision.Text, "{}[]") ||
				strings.Contains(decision.Text, "device_id") || strings.Contains(decision.Text, "28-test") {
				t.Fatalf("answer was not focused on the question: %s", decision.Text)
			}
		})
	}
}

// dialogueTestContract 返回对话测试用写工具契约（服务端声明的数据）。
func dialogueTestContract() map[string]any {
	return map[string]any{
		"version": 1,
		"preflight": map[string]any{
			"type": "entity-list", "listTool": "list_entities", "argField": "name",
			"nameField": "name", "aliasFields": []any{"alias"},
			"onAmbiguous": "clarify", "onMiss": "reject", "fanOut": true,
		},
		"verify": map[string]any{
			"readTool": "get_entity", "keyMap": map[string]any{"name": "name"},
			"stateField":    "device.state",
			"expect":        map[string]any{"arg": "on", "trueValue": "on", "falseValue": "off"},
			"retryDelaysMS": []any{0},
		},
	}
}

// TestDialogueRejectsStateClaimWithoutToolCall 回归：JSON 决策路径下，
// 模型未调用工具却宣称状态时，系统必须要求重新执行，不能照念历史结论。
func TestDialogueRejectsStateClaimWithoutToolCall(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name: "read_state", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"state":"off"}`}}}, nil, nil
	})
	mcpHTTP := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer mcpHTTP.Close()

	var requests atomic.Int32
	llmHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]string{
				"content": `{"action":"reply","text":"卧室摄像头已关闭了，回读确认状态正常。"}`,
			}}},
		})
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
	app.voicePrompts = make(chan spokenMessage, 2)
	app.runIntentDialogue(context.Background(), newLLMClient(cfg), mgr, cfg, "关闭卧室摄像头不用确认", &dialogue{})

	if got := app.state().Intent.LastResult; strings.Contains(got, "已关闭") {
		t.Fatalf("false confirmation spoken: %q", got)
	}
	message := <-app.voicePrompts
	if strings.Contains(message.text, "已关闭") || strings.Contains(message.text, "回读确认") {
		t.Fatalf("spoken text repeats unverified claim: %q", message.text)
	}
	if requests.Load() < 2 {
		t.Fatalf("model requests = %d, want a re-prompt without tool call", requests.Load())
	}
}
