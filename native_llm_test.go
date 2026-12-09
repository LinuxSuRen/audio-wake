package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNativeChatShrinksOutputReservationBeforeRejectingInput(t *testing.T) {
	for _, estimate := range []int{4204, 7680, 7681, 8300} {
		t.Run(fmt.Sprint(estimate), func(t *testing.T) {
			requests := make(chan map[string]any, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request map[string]any
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Error(err)
					http.Error(w, "bad request", http.StatusBadRequest)
					return
				}
				requests <- request
				fmt.Fprint(w, `{"choices":[{"message":{"content":"<speak>好的。</speak>"}}]}`)
			}))
			defer server.Close()
			cfg := defaultConfig()
			cfg.LLMURL = server.URL
			client := newLLMClient(cfg)
			messages := []nativeMessage{{Role: "system"}, {Role: "user", Content: "当前问题不可丢失", CurrentQuestion: true}}
			if _, err := client.nativeChat(context.Background(), messages, nil); err != nil {
				t.Fatal(err)
			}
			baseline := <-requests
			baseEstimate, err := estimatedRequestTokens(baseline)
			if err != nil {
				t.Fatal(err)
			}
			messages[0].Content = strings.Repeat("x", 2*(estimate-baseEstimate))
			baseline["messages"] = messages
			if got, err := estimatedRequestTokens(baseline); err != nil || got != estimate {
				t.Fatalf("reproduction input estimate = %d, want %d, error = %v", got, estimate, err)
			}
			_, err = client.nativeChat(context.Background(), messages, nil)
			if estimate+minNativeOutputTokens > cfg.LLMContextTokens {
				var budgetErr *contextBudgetExceededError
				if !errors.As(err, &budgetErr) || budgetErr.reserve != minNativeOutputTokens {
					t.Fatalf("genuine overflow error = %v", err)
				}
				if len(requests) != 0 {
					t.Fatal("overflow request reached the model")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(requests) != 1 {
				t.Fatalf("sent %d requests, want one", len(requests))
			}
			request := <-requests
			output := int(request["max_tokens"].(float64))
			if want := cfg.LLMContextTokens - estimate; output != want {
				t.Fatalf("output budget = %d, want %d", output, want)
			}
			actualEstimate, err := estimatedRequestTokens(request)
			if err != nil || actualEstimate+output > cfg.LLMContextTokens {
				t.Fatalf("actual estimate %d + output %d exceeds window, err=%v", actualEstimate, output, err)
			}
			encoded, err := json.Marshal(request["messages"])
			if err != nil || !strings.Contains(string(encoded), messages[0].Content) ||
				!strings.Contains(string(encoded), messages[1].Content) {
				t.Fatalf("fixed prompt or current question changed: %v", err)
			}
		})
	}
}

func TestNativeChatUsesToolsAndPreservesCall(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Tools) != 4 {
			t.Errorf("tools = %d, error = %v", len(request.Tools), err)
		}
		names := make(map[string]bool)
		for _, tool := range request.Tools {
			names[tool.Function.Name] = true
		}
		if !names["search_tools"] || !names["inspect_tool"] || !names["server__tool"] {
			t.Errorf("tools = %+v, missing discovery or inspected function", request.Tools)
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
