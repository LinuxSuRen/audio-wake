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

func testSpeakerIdentity(t *testing.T, path, name string, vector []float32) speakerIdentity {
	t.Helper()
	store := newSpeakerStore(path)
	if err := store.bindModel(strings.Repeat("a", 64), len(vector)); err != nil {
		t.Fatal(err)
	}
	r := &speakerRecognizer{store: store, dimension: len(vector), opts: speakerOptions{
		MatchThreshold: .7, NewThreshold: .4, Margin: .1,
	}}
	identity, err := r.identifyEmbedding(vector)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Rename(identity.ID, name); err != nil {
		t.Fatal(err)
	}
	identity.Name = name
	return identity
}

func TestSpeakerWorkerIsolatesHistoryAndUnknownTurns(t *testing.T) {
	var requests [][]nativeMessage
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []nativeMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		requests = append(requests, request.Messages)
		text := request.Messages[len(request.Messages)-1].Content
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{
			"message": map[string]string{"content": "<speak>回答：" + text + "</speak>"},
		}}})
	}))
	defer server.Close()
	cfg := defaultConfig()
	cfg.IntentMode, cfg.LLMURL, cfg.MemoryEnabled = intentModeLLM, server.URL, true
	path := filepath.Join(t.TempDir(), "settings.json")
	app := newApp(cfg, path)
	a := testSpeakerIdentity(t, path, "张三", []float32{1, 0, 0})
	b := testSpeakerIdentity(t, path, "李四", []float32{0, 1, 0})
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 4)
	jobs, done := make(chan intentRequest, 1), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go app.runIntentWorker(ctx, cfg, jobs, done)
	defer func() { cancel(); <-done }()
	inputs := []struct {
		text     string
		identity speakerIdentity
	}{
		{"张三第一条", a}, {"李四第一条", b}, {"张三第二条", a},
		{"不确定第一条", uncertainSpeakerIdentity()}, {"不确定第二条", uncertainSpeakerIdentity()},
	}
	for _, input := range inputs {
		request := newIntentRequest(input.text, input.identity)
		jobs <- request
		select {
		case spoken := <-app.voicePrompts:
			if spoken.speakerID != input.identity.ID || spoken.requestID != request.RequestID {
				t.Fatalf("answer routed to wrong owner: %+v", spoken)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no reply")
		}
	}
	if len(requests) != 5 {
		t.Fatalf("requests = %d", len(requests))
	}
	for index, messages := range requests {
		raw, _ := json.Marshal(messages)
		content := string(raw)
		if index == 1 && strings.Contains(content, "张三") {
			t.Fatal("张三's context leaked to 李四")
		}
		if index == 2 && (!strings.Contains(content, "张三第一条") || strings.Contains(content, "李四")) {
			t.Fatal("returning speaker did not receive only their own history")
		}
		if index >= 3 && (strings.Contains(content, "张三") || strings.Contains(content, "李四")) {
			t.Fatal("private history leaked into uncertain request")
		}
		if index == 4 && strings.Contains(content, "不确定第一条") {
			t.Fatal("uncertain requests shared history")
		}
	}
	for _, check := range []struct {
		id    string
		turns int64
	}{{a.ID, 2}, {b.ID, 1}} {
		got, err := speakerMemoryStore(path, check.id).load("")
		if err != nil || got.Turn != check.turns {
			t.Fatalf("memory for %s: %+v, %v", check.id, got, err)
		}
	}
	legacy, err := app.memory.load("")
	if err != nil || legacy.Turn != 0 {
		t.Fatalf("legacy changed: %+v, %v", legacy, err)
	}
}

func TestSpeakerMemoryAPIRequiresSelectionAndPartitionsEdits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	app := newApp(defaultConfig(), path)
	a := testSpeakerIdentity(t, path, "同名", []float32{1, 0, 0})
	b := testSpeakerIdentity(t, path, "同名", []float32{0, 1, 0})
	for _, speaker := range []speakerIdentity{a, b} {
		if err := speakerMemoryStore(path, speaker.ID).commit(emptyMemory, memoryTurn{ID: 1, User: speaker.ID, Assistant: "回答"}, false, 0); err != nil {
			t.Fatal(err)
		}
	}
	response := httptest.NewRecorder()
	app.handleMemory(response, httptest.NewRequest(http.MethodGet, "/api/memory", nil))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("implicit selection status = %d", response.Code)
	}
	response = httptest.NewRecorder()
	app.handleMemoryHistory(response, httptest.NewRequest(http.MethodGet, "/api/memory/history?speakerId="+a.ID, nil))
	if response.Code != http.StatusOK || strings.Contains(response.Body.String(), b.ID) || !strings.Contains(response.Body.String(), a.ID) {
		t.Fatalf("history not isolated: %s", response.Body.String())
	}
	response = httptest.NewRecorder()
	body := fmt.Sprintf(`{"id":%q,"delete":true}`, a.ID)
	app.handleSpeakerEdit(response, httptest.NewRequest(http.MethodPost, "/api/speakers/edit", strings.NewReader(body)))
	if response.Code != http.StatusOK {
		t.Fatalf("delete: %s", response.Body.String())
	}
	got, err := speakerMemoryStore(path, b.ID).load("")
	if err != nil || got.Turn != 1 {
		t.Fatalf("other speaker affected: %+v, %v", got, err)
	}
	response = httptest.NewRecorder()
	app.handleMemory(response, httptest.NewRequest(http.MethodGet, "/api/memory?speakerId="+a.ID, nil))
	if response.Code != http.StatusBadRequest {
		t.Fatal("deleted speaker remained selectable")
	}
}

func TestQueuedQuestionsRemainWithTheirSpeaker(t *testing.T) {
	app := newApp(defaultConfig(), "")
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 4)
	a := context.WithValue(context.Background(), speakerTurnKey{}, speakerTurn{Speaker: speakerIdentity{ID: "a", Name: "张三", Reliable: true}, RequestID: "1"})
	b := context.WithValue(context.Background(), speakerTurnKey{}, speakerTurn{Speaker: speakerIdentity{ID: "b", Name: "李四", Reliable: true}, RequestID: "2"})
	app.requestSpokenReply(a, "张三的问题")
	app.requestSpokenReply(b, "李四的问题")
	app.discardQueuedQuestion(b)
	if len(app.voicePrompts) != 1 {
		t.Fatalf("remaining prompts = %d", len(app.voicePrompts))
	}
	if message := <-app.voicePrompts; message.speakerID != "a" || message.text != "张三的问题" {
		t.Fatalf("wrong remaining prompt: %+v", message)
	}
}

func TestSpeakerStoreRejectsUnsafePartitionIDs(t *testing.T) {
	for _, id := range []string{"../outside", `..\outside`, ".", "legacy"} {
		data := freshSpeakerStoreData()
		data.ModelFingerprint, data.Dimension = "model", 2
		data.Speakers = []speakerRecord{{ID: id, Name: "张三", Templates: [][]float32{{1, 0}}}}
		if err := validateSpeakerStoreData(data); err == nil {
			t.Errorf("unsafe memory partition ID accepted: %q", id)
		}
	}
}

func TestSpeakerLocalCommandEntersOnlyItsOwnContext(t *testing.T) {
	cfg := defaultConfig()
	cfg.IntentMode, cfg.MemoryEnabled = intentModeHybrid, true
	cfg.IntentRules = []IntentRule{{Keywords: []string{"查询本地"}, Command: "echo", CommandArgs: []string{"本地结果"}, TimeoutMS: 1000}}
	path := filepath.Join(t.TempDir(), "settings.json")
	app := newApp(cfg, path)
	identity := speakerIdentity{ID: "a", Name: "张三", Reliable: true}
	ctx := context.WithValue(context.Background(), speakerTurnKey{}, speakerTurn{
		Speaker: identity, Memory: speakerMemoryStore(path, "a"),
	})
	dialogue := &nativeDialogue{}
	app.runNativeIntentDialogue(ctx, newLLMClient(cfg), newMCPManager(), cfg, "查询本地", dialogue)
	got, err := speakerMemoryStore(path, "a").load("")
	if err != nil || got.Turn != 1 || len(dialogue.recent) != 2 || !strings.Contains(got.Recent[0].Assistant, "本地结果") {
		t.Fatalf("command not recorded: %+v, recent=%+v, error=%v", got, dialogue.recent, err)
	}
	other, err := speakerMemoryStore(path, "b").load("")
	if err != nil || other.Turn != 0 {
		t.Fatalf("command leaked: %+v, %v", other, err)
	}
}

func TestSpeakerCannotConfirmAnotherSpeakersTool(t *testing.T) {
	var calls atomic.Int32
	var modelRequests atomic.Int32
	panel := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(panel, &mcp.Tool{Name: "set"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "完成"}}}, nil, nil
	})
	mcpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return panel }, nil))
	defer mcpServer.Close()
	llmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch modelRequests.Add(1) {
		case 1:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"search-set","type":"function","function":{"name":"search_tools","arguments":"{\"query\":\"set\"}"}}]}}]}`)
			return
		case 2:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"inspect-set","type":"function","function":{"name":"inspect_tool","arguments":"{\"name\":\"panel__set\"}"}}]}}]}`)
			return
		case 3:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"set-1","type":"function","function":{"name":"panel__set","arguments":"{}"}}]}}]}`)
			return
		}
		var request struct {
			Messages []nativeMessage `json:"messages"`
		}

		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, `{"choices":[{"message":{"content":"<speak>已完成。</speak>"}}]}`)
	}))
	defer llmServer.Close()
	cfg := defaultConfig()
	cfg.IntentMode, cfg.LLMURL = intentModeLLM, llmServer.URL
	// 验证待确认操作按发起者隔离，需显式开启“同一人确认”。
	cfg.ConfirmSamePerson = true
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: mcpServer.URL}}
	app := newApp(cfg, filepath.Join(t.TempDir(), "settings.json"))
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 4)
	jobs, done := make(chan intentRequest, 1), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go app.runIntentWorker(ctx, cfg, jobs, done)
	defer func() { cancel(); <-done }()
	a := speakerIdentity{ID: "a", Name: "张三", Reliable: true}
	b := speakerIdentity{ID: "b", Name: "李四", Reliable: true}
	send := func(text string, speaker speakerIdentity) spokenMessage {
		t.Helper()
		jobs <- newIntentRequest(text, speaker)
		select {
		case result := <-app.voicePrompts:
			return result
		case <-time.After(5 * time.Second):
			t.Fatal("no reply")
			return spokenMessage{}
		}
	}
	if question := send("张三开灯", a); !question.waitForReply {
		t.Fatalf("missing confirmation: %+v", question)
	}
	for _, speaker := range []speakerIdentity{b, uncertainSpeakerIdentity()} {
		answer := send("确认打开灯", speaker)
		if !answer.waitForReply || !strings.Contains(answer.text, "发起者") {
			t.Fatalf("foreign confirmation should preserve the owner's pending operation: %+v", answer)
		}
		if strings.Contains(answer.text, "张三") || strings.Contains(answer.text, "panel__set") {
			t.Fatalf("pending operation details leaked to another speaker: %q", answer.text)
		}
	}
	if modelRequests.Load() != 3 {
		t.Fatalf("foreign confirmations were sent to the model: requests=%d", modelRequests.Load())
	}
	if calls.Load() != 0 {
		t.Fatal("another speaker confirmed the operation")
	}
	send("确认打开灯", a)
	if calls.Load() != 1 {
		t.Fatalf("original speaker could not confirm: calls=%d, error=%s", calls.Load(), app.state().Intent.LastError)
	}
}

func TestUnknownSpeakerCannotStartUnownedToolConfirmation(t *testing.T) {
	var calls atomic.Int32
	panel := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(panel, &mcp.Tool{Name: "set"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "完成"}}}, nil, nil
	})
	mcpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return panel }, nil))
	defer mcpServer.Close()
	var modelCalls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch modelCalls.Add(1) {
		case 1:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"search-set","type":"function","function":{"name":"search_tools","arguments":"{\"query\":\"set\"}"}}]}}]}`)
		case 2:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"inspect-set","type":"function","function":{"name":"inspect_tool","arguments":"{\"name\":\"panel__set\"}"}}]}}]}`)
		case 3:
			fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"set-1","type":"function","function":{"name":"panel__set","arguments":"{}"}}]}}]}`)
		default:
			fmt.Fprint(w, `{"choices":[{"message":{"content":"<speak>已完成。</speak>"}}]}`)
		}
	}))
	defer model.Close()

	cfg := defaultConfig()
	cfg.IntentMode, cfg.LLMURL = intentModeLLM, model.URL
	// 验证身份不确定的说话人不能发起待确认操作，需显式开启“同一人确认”。
	cfg.ConfirmSamePerson = true
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: mcpServer.URL}}
	mgr := newMCPManager()
	if report := mgr.Connect(context.Background(), cfg); report.Servers != 1 {
		t.Fatalf("connect: %+v", report)
	}
	defer mgr.Close()

	app := newApp(cfg, "")
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 1)
	ctx := context.WithValue(context.Background(), speakerTurnKey{}, speakerTurn{Speaker: uncertainSpeakerIdentity()})
	d := &nativeDialogue{}
	app.runNativeIntentDialogue(ctx, newLLMClient(cfg), mgr, cfg, "打开灯", d)
	if calls.Load() != 0 || d.pending != nil {
		t.Fatalf("unowned operation was executed or left pending: calls=%d, pending=%+v", calls.Load(), d.pending)
	}
	select {
	case message := <-app.voicePrompts:
		if !message.waitForReply || !strings.Contains(message.text, "发起者") {
			t.Fatalf("unowned confirmation response = %+v", message)
		}
	default:
		t.Fatal("unowned confirmation response was not spoken")
	}
}
