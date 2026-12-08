package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestIntentWorkerChatsWithoutMCPTools(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"<speak>你好。</speak>"}}]}`)
	}))
	defer server.Close()
	cfg := defaultConfig()
	cfg.IntentMode = intentModeLLM
	cfg.LLMURL = server.URL
	app := newApp(cfg, "")
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 2)
	jobs := make(chan intentRequest, 1)
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go app.runIntentWorker(ctx, cfg, jobs, done)
	jobs <- newIntentRequest("你好", speakerIdentity{})
	select {
	case spoken := <-app.voicePrompts:
		if spoken.text != "你好。" {
			t.Fatalf("spoken = %q", spoken.text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no spoken answer")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not stop")
	}
}
