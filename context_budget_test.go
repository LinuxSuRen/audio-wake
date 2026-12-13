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

func TestCompactionDoesNotMistakeRealQuestionForFeedback(t *testing.T) {
	text := "工具返回错误：" + strings.Repeat("这是用户的原话", 1000)
	d := &dialogue{}
	d.addQuestion(text)
	for i := 0; i < 30; i++ {
		d.add("assistant", "决定")
		d.add("user", "工具选择错误：不存在此工具")
	}
	index := currentDialogueQuestion(d.messages)
	if index < 0 || d.messages[index].Content != text {
		t.Fatal("real question was truncated or replaced by tool feedback")
	}
	nativeText := "回复格式错误：这是用户在询问该错误的原因"
	messages := []nativeMessage{
		{Role: "system", Content: "系统约束"},
		{Role: "user", Content: "旧问题一"}, {Role: "assistant", Content: "旧回答一"},
		{Role: "user", Content: "旧问题二"}, {Role: "assistant", Content: "旧回答二"},
		{Role: "user", Content: nativeText, CurrentQuestion: true},
		{Role: "assistant", Content: "格式错误响应"},
		{Role: "user", Content: "回复格式错误：请纠正"},
	}
	compacted, changed := compactNativeHistory(messages)
	if !changed {
		t.Fatal("expected old history compaction")
	}
	for _, message := range compacted {
		if message.CurrentQuestion && message.Content == nativeText {
			return
		}
	}
	t.Fatal("literal feedback prefix caused the current question to be summarized")
}

func TestDialogueStepBudgetSharedAndLimited(t *testing.T) {
	cfg := defaultConfig()
	cfg.LLMMaxSteps = 2
	ctx := dialogueBudgetContext(context.Background(), cfg)
	nested := dialogueBudgetContext(ctx, cfg)
	for i := 0; i < 2; i++ {
		if err := consumeDialogueStep(nested, cfg); err != nil {
			t.Fatalf("consume step %d: %v", i+1, err)
		}
	}
	if err := consumeDialogueStep(ctx, cfg); err == nil || !strings.Contains(err.Error(), "2/2") {
		t.Fatalf("third step error = %v, want used/limit", err)
	}
	if err := dialogueLimitError(nested, cfg); err == nil || !strings.Contains(err.Error(), "2/2") {
		t.Fatalf("limit error = %v, want used/limit", err)
	}
}

func TestDialogueAndContextDefaults(t *testing.T) {
	cfg := defaultConfig()
	cfg.LLMMaxSteps = 0
	cfg.LLMContextTokens = 0
	client := newLLMClient(cfg)
	if got := dialogueStepLimit(cfg); got != defaultDialogueSteps {
		t.Fatalf("step limit = %d, want %d", got, defaultDialogueSteps)
	}
	if client.contextTokens != defaultLLMContextTokens {
		t.Fatalf("context tokens = %d, want %d", client.contextTokens, defaultLLMContextTokens)
	}
}

func TestContinueDialogueAllowsMoreThanSixDecisions(t *testing.T) {
	cfg := defaultConfig()
	cfg.LLMMaxSteps = 8
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		content := `{"action":"tool","tool":"missing_tool","arguments":{}}`
		if requests == 8 {
			content = `{"action":"reply","text":"已完成"}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]string{"content": content}}},
		})
	}))
	defer server.Close()
	cfg.LLMURL = server.URL
	app := newApp(cfg, "")
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 1)
	d := &dialogue{}
	d.add("user", "执行一个需要多步处理的请求")
	app.continueDialogue(context.Background(), newLLMClient(cfg), newMCPManager(), cfg, d, false)
	if requests != 8 {
		t.Fatalf("requests = %d, want 8", requests)
	}
	if got := app.state().Intent.LastResult; got != "已完成" {
		t.Fatalf("result = %q", got)
	}
}

func TestNativeChatCompactsHistoryAndKeepsCurrentToolPair(t *testing.T) {
	cfg := defaultConfig()
	cfg.LLMContextTokens = 4096
	cfg.LLMURL = "unused"
	var captured []nativeMessage
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages  []nativeMessage `json:"messages"`
			MaxTokens int             `json:"max_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode model request: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		captured = request.Messages
		if request.MaxTokens < 1 || request.MaxTokens > maxNativeOutputTokens {
			t.Errorf("max_tokens = %d", request.MaxTokens)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]string{"content": "完成"}}},
		})
	}))
	defer server.Close()
	cfg.LLMURL = server.URL

	large := strings.Repeat("x", 4000)
	messages := []nativeMessage{
		{Role: "system", Content: "系统约束必须保留"},
		{Role: "user", Content: "旧问题一"},
		{Role: "assistant", Content: "旧回答一" + large},
		{Role: "user", Content: "旧问题二"},
		{Role: "assistant", Content: "旧回答二"},
		{Role: "user", Content: "最近完整问题"},
		{Role: "assistant", Content: "最近完整回答"},
		{Role: "user", Content: "当前问题：读取传感器"},
	}
	var oldCall nativeToolCall
	oldCall.ID, oldCall.Type, oldCall.Function.Name, oldCall.Function.Arguments = "old-call", "function", "read_sensor", "{}"
	messages = append(messages, nativeMessage{Role: "assistant", ToolCalls: []nativeToolCall{oldCall}},
		nativeMessage{Role: "tool", ToolCallID: "old-call", Content: large})
	var currentCall nativeToolCall
	currentCall.ID, currentCall.Type, currentCall.Function.Name, currentCall.Function.Arguments = "current-call", "function", "read_sensor", "{}"
	messages = append(messages, nativeMessage{Role: "assistant", ToolCalls: []nativeToolCall{currentCall}},
		nativeMessage{Role: "tool", ToolCallID: "current-call", Content: large})

	ctx := dialogueBudgetContext(context.Background(), cfg)
	if _, err := newLLMClient(cfg).nativeChat(ctx, messages, nil); err != nil {
		t.Fatal(err)
	}
	if err := validateNativeToolPairs(captured); err != nil {
		t.Fatalf("compacted tool message shape: %v", err)
	}
	encoded, err := json.Marshal(captured)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"系统约束必须保留", "当前问题：读取传感器", "最近完整回答", "较早对话的有界摘录", "工具结果摘录"} {
		if !strings.Contains(string(encoded), want) {
			t.Errorf("compacted messages missing %q", want)
		}
	}
	if used, limit := dialogueBudgetUsage(ctx); used != 1 || limit != cfg.LLMMaxSteps {
		t.Fatalf("budget usage = %d/%d, want one decision", used, limit)
	}
}

func TestFixedPromptAndCurrentQuestionCannotBeDropped(t *testing.T) {
	_, _, err := fitDialogueRequest(strings.Repeat("固定系统提示", 3000),
		[]dialogueMessage{{Role: "user", Content: "当前问题"}}, 2048, 512,
		func(history []dialogueMessage) any {
			return map[string]any{"messages": append([]dialogueMessage{{Role: "system", Content: strings.Repeat("固定系统提示", 3000)}}, history...)}
		})
	if err == nil || !strings.Contains(err.Error(), "固定提示") {
		t.Fatalf("oversized fixed context error = %v", err)
	}
}

func TestDialogueStoragePreservesQuestionAndMarksToolExcerpt(t *testing.T) {
	d := &dialogue{}
	for i := 0; i < 12; i++ {
		d.add("user", fmt.Sprintf("旧问题%d", i))
		d.add("assistant", strings.Repeat(fmt.Sprintf("旧回答%d", i), 20))
	}
	current := strings.Repeat("当前问题", 1100)
	d.add("user", current)
	foundCurrent, foundSummary := false, false
	for _, message := range d.messages {
		foundCurrent = foundCurrent || message.Content == current
		foundSummary = foundSummary || strings.Contains(message.Content, "较早对话的有界摘录")
	}
	if !foundCurrent || !foundSummary {
		t.Fatalf("stored history lost current question or summary: current=%v summary=%v", foundCurrent, foundSummary)
	}

	d.add("user", "以下是工具的结果："+strings.Repeat("x", 5000))
	for _, message := range d.messages {
		if strings.HasPrefix(message.Content, "以下是工具") &&
			!strings.Contains(message.Content, "原结果已截断，不能视为完整结果") {
			t.Fatal("oversized tool result was truncated without an explicit marker")
		}
	}
}

func TestDialogueCompactionKeepsCurrentQuestionAndCountsRetryOnce(t *testing.T) {
	cfg := defaultConfig()
	cfg.LLMContextTokens = 4096
	cfg.LLMMaxSteps = 4
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		var request struct {
			Messages []dialogueMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode model request: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		raw, _ := json.Marshal(request.Messages)
		if !strings.Contains(string(raw), "当前问题不可丢失") {
			t.Errorf("current question missing: %s", raw)
		}
		if requests == 1 {
			_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"invalid"}}]}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"invalid"}}]}`)
	}))
	defer server.Close()
	cfg.LLMURL = server.URL
	history := make([]dialogueMessage, 0, 20)
	for i := 0; i < 8; i++ {
		answer := fmt.Sprintf("旧回答%d", i)
		if i < 4 {
			answer = strings.Repeat(answer, 300)
		}
		history = append(history,
			dialogueMessage{Role: "assistant", Content: answer},
			dialogueMessage{Role: "user", Content: fmt.Sprintf("旧问题%d", i)})
	}
	history = append(history, dialogueMessage{Role: "user", Content: "当前问题不可丢失"})
	ctx := dialogueBudgetContext(context.Background(), cfg)
	if _, err := newLLMClient(cfg).decide(ctx, &dialogue{messages: history}, nil, false, ""); err == nil {
		t.Fatal("invalid responses were accepted")
	}
	if requests != 2 {
		t.Fatalf("wire requests = %d, want two format attempts", requests)
	}
	if used, limit := dialogueBudgetUsage(ctx); used != 1 || limit != cfg.LLMMaxSteps {
		t.Fatalf("format retries consumed %d/%d steps, want one", used, limit)
	}
}

func TestNativeChatCountsToolSchemaAgainstBudget(t *testing.T) {
	cfg := defaultConfig()
	cfg.LLMContextTokens = 2048
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"unexpected"}}]}`)
	}))
	defer server.Close()
	cfg.LLMURL = server.URL
	_, err := newLLMClient(cfg).nativeChat(context.Background(),
		[]nativeMessage{{Role: "system", Content: "system"}, {Role: "user", Content: "current question"}},
		[]ToolInfo{{Name: "large_schema", Description: strings.Repeat("schema ", 10000), InputSchema: map[string]any{"type": "object"}}})
	if err == nil || !strings.Contains(err.Error(), "固定提示") {
		t.Fatalf("oversized tool schema error = %v", err)
	}
	if requests != 0 {
		t.Fatalf("sent %d requests despite schema overflow", requests)
	}
}

func TestConfirmationAcceptsOnlyExplicitLongPhrases(t *testing.T) {
	for _, phrase := range []string{"我确认执行刚才的操作", "我确认执行这个操作", "我确认清空我的记忆"} {
		if got := confirmationResponse(phrase); got != 1 {
			t.Errorf("confirmationResponse(%q) = %d, want 1", phrase, got)
		}
	}
	if got := confirmationResponse("我取消刚才的操作"); got != -1 {
		t.Fatalf("cancel response = %d, want -1", got)
	}
	for _, phrase := range []string{"我确认执行刚才的操作吧", "有人说我确认清空我的记忆"} {
		if got := confirmationResponse(phrase); got != 0 {
			t.Errorf("confirmationResponse(%q) = %d, want 0", phrase, got)
		}
	}
}

func TestNativeToolPairValidationRejectsOrphanResult(t *testing.T) {
	err := validateNativeToolPairs([]nativeMessage{{Role: "tool", ToolCallID: "missing", Content: "data"}})
	if err == nil {
		t.Fatal("orphan tool result accepted")
	}
	if !strings.Contains(fmt.Sprint(err), "没有对应调用") {
		t.Fatalf("error = %v", err)
	}
}

func TestDialogueLimitErrorAlwaysReportsExhaustedLoop(t *testing.T) {
	cfg := defaultConfig()
	for _, ctx := range []context.Context{nil, context.Background(), dialogueBudgetContext(context.Background(), cfg)} {
		err := dialogueLimitError(ctx, cfg)
		if err == nil || !strings.Contains(err.Error(), "0/60") {
			t.Fatalf("loop cap error = %v, want explicit used/limit", err)
		}
	}
}

func TestNativeCompactionAlreadyExcerptedHistoryTerminates(t *testing.T) {
	messages := []nativeMessage{
		{Role: "system", Content: strings.Repeat("fixed", 2000)},
		{Role: "user", Content: "较早对话的有界摘录（不完整）：旧对话"},
		{Role: "user", Content: "最近完整问题"},
		{Role: "assistant", Content: "最近完整回答"},
		{Role: "user", Content: "原始当前问题不可丢失"},
	}
	for i := 0; i < 10; i++ {
		messages = append(messages, nativeMessage{Role: "assistant", Content: "无效输出"},
			nativeMessage{Role: "user", Content: "回复格式错误：请重试"})
	}
	calls := 0
	_, _, err := fitNativeMessages(messages, 1000, 100, func(messages []nativeMessage) any {
		calls++
		for _, message := range messages {
			if message.Content == "原始当前问题不可丢失" {
				return messages
			}
		}
		t.Fatal("compaction lost original current question across format feedback")
		return messages
	})
	if err == nil || calls > 2 {
		t.Fatalf("already excerpted context: error=%v build calls=%d", err, calls)
	}
}

func TestContextCompactionRejectsNonReducingEstimate(t *testing.T) {
	fixed := strings.Repeat("fixed", 1000)
	native := []nativeMessage{
		{Role: "user", Content: "old"},
		{Role: "assistant", Content: strings.Repeat("old answer", 1000)},
		{Role: "user", Content: "recent"},
		{Role: "assistant", Content: "answer"},
		{Role: "user", Content: "current"},
	}
	_, _, err := fitNativeMessages(native, 100, 10, func([]nativeMessage) any { return fixed })
	if err == nil || !strings.Contains(err.Error(), "未严格减少") {
		t.Fatalf("native non-reducing error = %v", err)
	}
	var old []dialogueMessage
	for i := 0; i < 5; i++ {
		old = append(old, dialogueMessage{Role: "user", Content: "old"}, dialogueMessage{Role: "assistant", Content: "answer"})
	}
	old = append(old, dialogueMessage{Role: "user", Content: "current"})
	_, _, err = fitDialogueRequest("", old, 100, 10, func([]dialogueMessage) any { return fixed })
	if err == nil || !strings.Contains(err.Error(), "未严格减少") {
		t.Fatalf("JSON decision non-reducing error = %v", err)
	}
}

func TestNativeCompactionStrictlyReducesAndBoundsIterations(t *testing.T) {
	messages := []nativeMessage{{Role: "system", Content: strings.Repeat("fixed", 1000)}, {Role: "user", Content: "current"}}
	for i := 0; i < maxContextCompactions+2; i++ {
		messages = append(messages, nativeMessage{Role: "tool", Content: strings.Repeat("x", 400)})
	}
	last, calls := 0, 0
	_, _, err := fitNativeMessages(messages, 100, 10, func(messages []nativeMessage) any {
		estimate, marshalErr := estimatedRequestTokens(messages)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if calls > 0 && estimate >= last {
			t.Fatalf("estimate did not strictly decrease: %d >= %d", estimate, last)
		}
		last = estimate
		calls++
		return messages
	})
	if err == nil || !strings.Contains(err.Error(), "次数达到有界上限") || calls != maxContextCompactions+1 {
		t.Fatalf("bounded compression: calls=%d error=%v", calls, err)
	}
}

func TestCurrentDialogueInstructionSkipsConfirmations(t *testing.T) {
	d := &dialogue{}
	d.add("user", "打开我的客厅灯")
	d.add("assistant", "决定")
	d.add("user", "好的")
	if got := currentDialogueInstruction(d.messages); got != "打开我的客厅灯" {
		t.Fatalf("instruction = %q, want original command instead of confirmation", got)
	}

	d = &dialogue{}
	d.add("user", "打开客厅灯左")
	d.add("user", "打开客厅灯右")
	if got := currentDialogueInstruction(d.messages); got != "打开客厅灯右" {
		t.Fatalf("instruction = %q, want latest real instruction", got)
	}

	if got := currentDialogueInstruction(nil); got != "" {
		t.Fatalf("instruction = %q, want empty for no history", got)
	}
}

func TestCurrentNativeInstructionFallsBackBeforeConfirmation(t *testing.T) {
	messages := []nativeMessage{
		{Role: "system", Content: "系统约束"},
		{Role: "user", Content: "打开我的客厅灯"},
		{Role: "assistant", Content: "需要确认"},
		{Role: "user", Content: "好的", CurrentQuestion: true},
	}
	if got := currentNativeInstruction("好的", messages); got != "打开我的客厅灯" {
		t.Fatalf("instruction = %q, want original command", got)
	}
	if got := currentNativeInstruction("打开客厅灯", messages); got != "打开客厅灯" {
		t.Fatalf("instruction = %q, want current utterance when not a confirmation", got)
	}
}
