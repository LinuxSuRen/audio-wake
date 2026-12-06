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

func TestNativeChatAliasesNonASCIIAndLongToolNames(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if len(req.Tools) != 3 || req.Tools[1].Function.Name != "audio_wake_tool_0" || req.Tools[2].Function.Name != "audio_wake_tool_1" {
			t.Errorf("tool definitions = %+v", req.Tools)
		}
		fmt.Fprint(w, `{"choices":[{"message":{"tool_calls":[{"id":"id","type":"function","function":{"name":"audio_wake_tool_0","arguments":"{}"}}]}}]}`)
	}))
	defer server.Close()
	cfg := defaultConfig()
	cfg.LLMURL = server.URL
	tools := []ToolInfo{{Name: "家居__开灯"}, {Name: strings.Repeat("x", 65)}}
	reply, err := newLLMClient(cfg).nativeChat(context.Background(), nil, tools)
	if err != nil || len(reply.ToolCalls) != 1 || reply.ToolCalls[0].toolName() != tools[0].Name {
		t.Fatalf("reply = %+v, error = %v", reply, err)
	}
}
