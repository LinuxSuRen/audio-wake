package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

type nativeToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Original string `json:"-"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

func nativeToolName(name string, index int) string {
	valid := len(name) > 0 && len(name) <= 64
	for _, r := range name {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '-') {
			valid = false
			break
		}
	}
	if valid {
		return name
	}
	return fmt.Sprintf("audio_wake_tool_%d", index)
}

func (c nativeToolCall) toolName() string {
	if c.Original != "" {
		return c.Original
	}
	return c.Function.Name
}

// unknownNativeToolError 表示模型返回了一个尚未通过 search_tools/inspect_tool
// 检查的工具调用。调用方捕获后给模型一次纠正机会，而不是整轮失败。
type unknownNativeToolError struct {
	name string
}

func (e *unknownNativeToolError) Error() string {
	return fmt.Sprintf("模型选择了不存在的工具 %s", e.name)
}

type nativeMessage struct {
	Role            string           `json:"role"`
	Content         string           `json:"content"`
	ToolCalls       []nativeToolCall `json:"tool_calls,omitempty"`
	ToolCallID      string           `json:"tool_call_id,omitempty"`
	CurrentQuestion bool             `json:"-"`
}

func (c *llmClient) nativeChat(ctx context.Context, messages []nativeMessage, tools []ToolInfo) (nativeMessage, error) {
	if err := validateNativeToolPairs(messages); err != nil {
		return nativeMessage{}, err
	}
	definitions := make([]any, 0, len(tools)+3)
	definitions = append(definitions, map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        "audio_wake_clarify",
			"description": "本次回复需要用户回答后继续对话时调用，然后以 speak 输出简短问题。",
			"parameters":  map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		},
	})
	for _, tool := range discoveryToolInfos() {
		definitions = append(definitions, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name": tool.Name, "description": tool.Description, "parameters": tool.InputSchema,
			},
		})
	}
	names := make(map[string]string, len(tools))
	for i, tool := range tools {
		name := nativeToolName(tool.Name, i)
		names[name] = tool.Name
		definitions = append(definitions, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name": name, "description": tool.Description, "parameters": tool.InputSchema,
			},
		})
	}
	limit := c.contextTokens
	if limit <= 0 {
		limit = defaultLLMContextTokens
	}
	reserve := min(maxNativeOutputTokens, max(256, limit/2))
	buildRequest := func(messages []nativeMessage, maxTokens int) map[string]any {
		return map[string]any{
			"model": c.model, "messages": messages, "tools": definitions,
			"parallel_tool_calls": false, "temperature": 0, "max_tokens": maxTokens,
			"stream": false, "chat_template_kwargs": map[string]any{"enable_thinking": false},
		}
	}
	compacted, estimate, err := fitNativeMessages(messages, limit, reserve, func(messages []nativeMessage) any {
		return buildRequest(messages, maxNativeOutputTokens)
	})
	var budgetErr *contextBudgetExceededError
	if errors.As(err, &budgetErr) && reserve > minNativeOutputTokens {
		// 先尝试压缩旧内容；回答可短一些，不应因未用满最大回答额度而拒绝请求。
		compacted, estimate, err = fitNativeMessages(messages, limit, minNativeOutputTokens, func(messages []nativeMessage) any {
			return buildRequest(messages, maxNativeOutputTokens)
		})
	}
	if err != nil {
		return nativeMessage{}, err
	}
	if err := validateNativeToolPairs(compacted); err != nil {
		return nativeMessage{}, err
	}
	if err := consumeDialogueStep(ctx, Config{}); err != nil {
		return nativeMessage{}, err
	}
	outputTokens := min(maxNativeOutputTokens, limit-estimate)
	if outputTokens < 1 {
		return nativeMessage{}, fmt.Errorf("上下文预算没有剩余输出空间")
	}
	request := buildRequest(compacted, outputTokens)
	c.applyProviderDefaults(request)
	out, err := c.doNativeChat(ctx, request)
	if isUnsupportedLLMRequest(err) {
		delete(request, "chat_template_kwargs")
		delete(request, "parallel_tool_calls")
		delete(request, "thinking")
		out, err = c.doNativeChat(ctx, request)
	}
	if err == nil && len(out.ToolCalls) == 1 {
		call := &out.ToolCalls[0]
		if call.Function.Name == "audio_wake_clarify" ||
			call.Function.Name == searchToolsName || call.Function.Name == inspectToolName {
			call.Original = call.Function.Name
			return out, nil
		}
		original, ok := names[call.Function.Name]
		if !ok {
			return nativeMessage{}, &unknownNativeToolError{name: call.Function.Name}
		}
		call.Original = original
	}
	return out, err
}

func (c *llmClient) doNativeChat(ctx context.Context, body map[string]any) (nativeMessage, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nativeMessage{}, fmt.Errorf("编码模型请求失败: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint(), bytes.NewReader(raw))
	if err != nil {
		return nativeMessage{}, fmt.Errorf("创建模型请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nativeMessage{}, fmt.Errorf("连接模型服务失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nativeMessage{}, &llmHTTPError{Status: resp.StatusCode, Body: "模型服务不支持请求或请求被拒绝，请检查原生工具调用支持及模型配置"}
	}
	var result struct {
		Choices []struct {
			Message nativeMessage `json:"message"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&result); err != nil {
		return nativeMessage{}, fmt.Errorf("解析模型响应失败: %w", err)
	}
	if result.Error != nil {
		return nativeMessage{}, fmt.Errorf("模型服务错误: %s", result.Error.Message)
	}
	if len(result.Choices) == 0 {
		return nativeMessage{}, fmt.Errorf("模型没有返回内容")
	}
	message := result.Choices[0].Message
	if len(message.ToolCalls) > 1 {
		return nativeMessage{}, fmt.Errorf("模型同时请求多个工具，无法安全执行")
	}
	if len(message.ToolCalls) == 1 {
		call := message.ToolCalls[0]
		if call.Type != "function" || strings.TrimSpace(call.ID) == "" || strings.TrimSpace(call.Function.Name) == "" {
			return nativeMessage{}, fmt.Errorf("模型工具调用格式无效")
		}
		if strings.TrimSpace(message.Content) != "" {
			return nativeMessage{}, fmt.Errorf("工具调用不能同时包含朗读内容")
		}
	} else if strings.TrimSpace(message.Content) == "" {
		return nativeMessage{}, fmt.Errorf("模型返回为空")
	}
	message.Role = "assistant"
	return message, nil
}
