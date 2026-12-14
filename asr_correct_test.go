package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newCorrectorTestClient(t *testing.T, handler http.HandlerFunc) (*llmClient, *[]string) {
	t.Helper()
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		raw, _ := json.Marshal(req)
		bodies = append(bodies, string(raw))
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	cfg := defaultConfig()
	cfg.LLMURL = server.URL
	cfg.LLMModel = "test-model"
	return newLLMClient(cfg), &bodies
}

func TestCorrectTranscriptionFixesHomophoneWithContext(t *testing.T) {
	client, bodies := newCorrectorTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"text\":\"打开客厅灯\"}"}}]}`)
	})
	got, err := client.correctTranscription(context.Background(), "打开客厅的灯", []string{"打开客厅左边的灯", "关闭走廊灯"})
	if err != nil {
		t.Fatalf("correctTranscription error: %v", err)
	}
	if got != "打开客厅灯" {
		t.Fatalf("corrected = %q, want 打开客厅灯", got)
	}
	if len(*bodies) == 1 {
		body := (*bodies)[0]
		for _, want := range []string{"打开客厅左边的灯", "识别结果：打开客厅的灯"} {
			if !strings.Contains(body, want) {
				t.Fatalf("request missing %q: %s", want, body)
			}
		}
	}
}

func TestCorrectSpeechTextFallsBackOnError(t *testing.T) {
	client, _ := newCorrectorTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	app := newApp(defaultConfig(), "")
	if got := app.correctSpeechText(context.Background(), client, "打开客厅的灯"); got != "打开客厅的灯" {
		t.Fatalf("correctSpeechText = %q, want original on error", got)
	}
}

func TestCorrectSpeechTextIgnoresEmptyAndRunawayOutput(t *testing.T) {
	app := newApp(defaultConfig(), "")
	for _, tc := range []struct{ reply, input, want string }{
		{`{"text":""}`, "打开客厅的灯", "打开客厅的灯"},
		{`{"text":"好的，我来帮您打开客厅灯，请稍等片刻。"}`, "打开客厅的灯", "打开客厅的灯"},
	} {
		client, _ := newCorrectorTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			fmt.Fprintf(w, `{"choices":[{"message":{"content":%s}}]}`, strings.ReplaceAll(tc.reply, `"`, `\"`))
		})
		if got := app.correctSpeechText(context.Background(), client, tc.input); got != tc.want {
			t.Fatalf("reply %q: correctSpeechText = %q, want %q", tc.reply, got, tc.want)
		}
	}
}

func TestCorrectSpeechTextSkipsWithoutClient(t *testing.T) {
	app := newApp(defaultConfig(), "")
	if got := app.correctSpeechText(context.Background(), nil, "打开客厅的灯"); got != "打开客厅的灯" {
		t.Fatalf("correctSpeechText without client = %q, want original", got)
	}
}

func TestRecentSpeechContextKeepsChronologicalOrder(t *testing.T) {
	app := newApp(defaultConfig(), "")
	app.log("info", "系统启动")
	app.log("speech", "第一句")
	app.log("tool", "工具完成")
	app.log("speech", "第二句")
	app.log("speech", "第三句")
	got := app.recentSpeechContext(2)
	if strings.Join(got, "|") != "第二句|第三句" {
		t.Fatalf("recentSpeechContext = %v, want [第二句 第三句]", got)
	}
}

func TestConversationAndDiagnosticsAreIndependent(t *testing.T) {
	app := newApp(defaultConfig(), "")
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 1)
	ctx := context.WithValue(context.Background(), speakerTurnKey{}, speakerTurn{
		Speaker: speakerIdentity{ID: "speaker-a", Name: "张三"}, RequestID: "request-a",
	})
	app.logFor(ctx, "speech", "你好")
	app.log("error", "模型连接测试失败: HTTP 401")
	app.requestSpokenAnswer(ctx, "你好，有什么可以帮忙？")

	state := app.state()
	if len(state.Conversation) != 2 || state.Conversation[0].Text != "你好" ||
		state.Conversation[1].Text != "你好，有什么可以帮忙？" || state.Conversation[1].SpeakerID != "speaker-a" {
		t.Fatalf("conversation = %+v", state.Conversation)
	}
	if len(state.Logs) != 1 || state.Logs[0].Text != "模型连接测试失败: HTTP 401" {
		t.Fatalf("diagnostic logs = %+v", state.Logs)
	}
	app.ClearConversation()
	if state = app.state(); len(state.Conversation) != 0 || len(state.Logs) != 1 {
		t.Fatalf("clearing conversation affected diagnostics: %+v", state)
	}
	app.logFor(ctx, "speech", "再见")
	app.ClearLogs()
	if state = app.state(); len(state.Logs) != 0 || len(state.Conversation) != 1 {
		t.Fatalf("clearing diagnostics affected conversation: %+v", state)
	}
}
