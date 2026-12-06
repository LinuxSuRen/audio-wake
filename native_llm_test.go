package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNativeChatUsesToolsAndPreservesCall(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Tools []json.RawMessage `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Tools) != 2 {
			t.Errorf("tools = %d, error = %v", len(request.Tools), err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-1","type":"function","function":{"name":"server__tool","arguments":"{}"}}]}}]}`))
	}))
	defer server.Close()
	cfg := defaultConfig()
	cfg.LLMURL = server.URL
	got, err := newLLMClient(cfg).nativeChat(context.Background(), []nativeMessage{{Role: "user", Content: "测试"}}, []ToolInfo{
		{Name: "server__tool", InputSchema: map[string]any{"type": "object"}},
	})
	if err != nil || len(got.ToolCalls) != 1 || got.ToolCalls[0].ID != "call-1" {
		t.Fatalf("message = %+v, error = %v", got, err)
	}
}

func TestNativeChatRejectsParallelCalls(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"tool_calls":[{},{}]}}]}`))
	}))
	defer server.Close()
	cfg := defaultConfig()
	cfg.LLMURL = server.URL
	if _, err := newLLMClient(cfg).nativeChat(context.Background(), nil, nil); err == nil {
		t.Fatal("parallel calls accepted")
	}
}
