package main

import "testing"

func TestUsesVolcengineArk(t *testing.T) {
	cases := []struct {
		url  string
		want bool
	}{
		{"https://ark.cn-beijing.volces.com/api/v3", true},
		{"https://ARK.CN-BEIJING.VOLCES.COM/api/v3/", true},
		{"https://ark.cn-beijing.volces.com/api/v3/chat/completions", true},
		{"https://ark.cn-beijing.volces.com/api/v3/models", true},
		{"http://127.0.0.1:8080", false},
		{"https://api.deepseek.com", false},
		{"https://api.siliconflow.cn/v1", false},
		{"https://volces.com.evil.example/api/v3", false},
		{"https://evilvolces.com/api/v3", false},
	}
	for _, tc := range cases {
		client := newLLMClient(Config{LLMURL: tc.url})
		if got := client.usesVolcengineArk(); got != tc.want {
			t.Errorf("usesVolcengineArk(%q) = %v, want %v", tc.url, got, tc.want)
		}
	}
}

func TestApplyProviderDefaultsForArk(t *testing.T) {
	client := newLLMClient(Config{
		LLMURL:   "https://ark.cn-beijing.volces.com/api/v3",
		LLMModel: "doubao-seed-2-1-pro-260915",
	})
	req := map[string]any{
		"model":                client.model,
		"chat_template_kwargs": map[string]any{"enable_thinking": false},
		"response_format": map[string]any{
			"type":   "json_object",
			"schema": map[string]any{"type": "object"},
		},
	}
	client.applyProviderDefaults(req)
	if req["model"] != client.model {
		t.Fatalf("model = %v, want %q", req["model"], client.model)
	}
	if _, ok := req["chat_template_kwargs"]; ok {
		t.Fatalf("chat_template_kwargs 应移除: %v", req)
	}
	thinking, ok := req["thinking"].(map[string]any)
	if !ok || thinking["type"] != "disabled" {
		t.Fatalf("thinking = %v, want type disabled", req["thinking"])
	}
	format, ok := req["response_format"].(map[string]any)
	if !ok || format["type"] != "json_schema" {
		t.Fatalf("response_format = %v, want json_schema", req["response_format"])
	}
	if _, ok := format["json_schema"].(map[string]any); !ok {
		t.Fatalf("response_format 缺少 json_schema 包装: %v", format)
	}
}

func TestApplyProviderDefaultsKeepsOtherServices(t *testing.T) {
	client := newLLMClient(Config{LLMURL: "https://api.deepseek.com", LLMModel: "deepseek-chat"})
	req := map[string]any{
		"model":                client.model,
		"chat_template_kwargs": map[string]any{"enable_thinking": false},
		"response_format": map[string]any{
			"type":   "json_object",
			"schema": map[string]any{"type": "object"},
		},
	}
	client.applyProviderDefaults(req)
	if _, ok := req["chat_template_kwargs"].(map[string]any); !ok {
		t.Fatalf("非方舟服务应保留 chat_template_kwargs: %v", req)
	}
	if _, ok := req["thinking"]; ok {
		t.Fatalf("非方舟服务不应注入 thinking: %v", req["thinking"])
	}
	format, ok := req["response_format"].(map[string]any)
	if !ok || format["type"] != "json_object" {
		t.Fatalf("非方舟服务不应改写 response_format: %v", req["response_format"])
	}
}

func TestVolcengineArkEndpoint(t *testing.T) {
	client := newLLMClient(Config{LLMURL: "https://ark.cn-beijing.volces.com/api/v3"})
	if got, want := client.endpoint(), "https://ark.cn-beijing.volces.com/api/v3/chat/completions"; got != want {
		t.Fatalf("endpoint() = %q, want %q", got, want)
	}
}
