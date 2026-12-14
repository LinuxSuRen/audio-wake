package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// With ConfirmSamePerson disabled no confirmation is requested at all, so the
// owner check is skipped even for an unidentified speaker.
func TestConfirmationOwnerKnownDisabledSkipsCheck(t *testing.T) {
	cfg := Config{SpeakerEnabled: true, ConfirmSamePerson: false}
	ctx := context.WithValue(context.Background(), speakerTurnKey{}, speakerTurn{})
	if !confirmationOwnerKnown(ctx, cfg) {
		t.Fatal("disabled confirmation must skip the owner check")
	}
}

// With ConfirmSamePerson enabled an unreliable/unknown speaker must be rejected.
func TestConfirmationOwnerKnownStrictMode(t *testing.T) {
	cfg := Config{SpeakerEnabled: true, ConfirmSamePerson: true}
	ctx := context.WithValue(context.Background(), speakerTurnKey{}, speakerTurn{})
	if confirmationOwnerKnown(ctx, cfg) {
		t.Fatal("strict mode must reject an unknown confirmation owner")
	}
	ctx = context.WithValue(context.Background(), speakerTurnKey{}, speakerTurn{Speaker: speakerIdentity{ID: "spk-1", Reliable: true}})
	if !confirmationOwnerKnown(ctx, cfg) {
		t.Fatal("strict mode must accept a reliable owner")
	}
}

// Disabling the speaker engine always accepts confirmations.
func TestConfirmationOwnerKnownSpeakerDisabled(t *testing.T) {
	cfg := Config{SpeakerEnabled: false, ConfirmSamePerson: true}
	if !confirmationOwnerKnown(context.Background(), cfg) {
		t.Fatal("speaker engine disabled must accept confirmations")
	}
}

// The default configuration runs non-read-only rule tools directly, without
// asking for a spoken confirmation.
func TestDisabledConfirmationExecutesRuleToolWithoutPrompt(t *testing.T) {
	var calls atomic.Int32
	panel := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(panel, &mcp.Tool{Name: "set"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "已打开"}}}, nil, nil
	})
	mcpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return panel }, nil))
	defer mcpServer.Close()

	cfg := defaultConfig()
	cfg.IntentMode = intentModeRules
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: mcpServer.URL}}
	cfg.IntentRules = []IntentRule{{
		Name: "打开灯", Keywords: []string{"打开灯"}, Tool: "panel.set",
		Args: map[string]any{},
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
	app.runIntentDialogue(context.Background(), nil, mgr, cfg, "打开灯", d)
	if calls.Load() != 1 || d.pending != nil {
		t.Fatalf("disabled confirmation must run the tool directly: calls=%d, pending=%+v", calls.Load(), d.pending)
	}
	select {
	case message := <-app.voicePrompts:
		if message.waitForReply {
			t.Fatalf("disabled confirmation asked for a reply: %+v", message)
		}
	default:
	}
}

// The default configuration runs non-read-only LLM-selected tools directly,
// without creating a pending confirmation.
func TestDisabledConfirmationExecutesNativeToolWithoutPrompt(t *testing.T) {
	var calls atomic.Int32
	panel := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	mcp.AddTool(panel, &mcp.Tool{Name: "set"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		calls.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "已打开"}}}, nil, nil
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
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: mcpServer.URL}}
	mgr := newMCPManager()
	if report := mgr.Connect(context.Background(), cfg); report.Servers != 1 {
		t.Fatalf("connect: %+v", report)
	}
	defer mgr.Close()

	app := newApp(cfg, "")
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 2)
	d := &nativeDialogue{}
	app.runNativeIntentDialogue(context.Background(), newLLMClient(cfg), mgr, cfg, "打开灯", d)
	if calls.Load() != 1 || d.pending != nil {
		t.Fatalf("disabled confirmation must run the tool directly: calls=%d, pending=%+v", calls.Load(), d.pending)
	}
	select {
	case message := <-app.voicePrompts:
		if message.waitForReply {
			t.Fatalf("disabled confirmation asked for a reply: %+v", message)
		}
	default:
	}
}
