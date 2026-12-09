package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	defaultDialogueSteps    = 60
	defaultLLMContextTokens = 8192
	maxNativeOutputTokens   = 4096
	minNativeOutputTokens   = 512
	dialogueOutputTokens    = 512
	maxExcerptRunes         = 720
	maxToolExcerptRunes     = 1600
	recentDialogueMessages  = 6
	maxContextCompactions   = 128
)

type dialogueBudget struct {
	mu    sync.Mutex
	used  int
	limit int
}

type dialogueBudgetKey struct{}

func dialogueStepLimit(cfg Config) int {
	if cfg.LLMMaxSteps > 0 {
		return cfg.LLMMaxSteps
	}
	return defaultDialogueSteps
}

func dialogueBudgetContext(ctx context.Context, cfg Config) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Value(dialogueBudgetKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, dialogueBudgetKey{}, &dialogueBudget{limit: dialogueStepLimit(cfg)})
}

func dialogueLimitError(ctx context.Context, cfg Config) error {
	used, limit := dialogueBudgetUsage(ctx)
	if limit <= 0 {
		limit = dialogueStepLimit(cfg)
	}
	return fmt.Errorf("对话处理达到步骤上限（已用 %d/%d），请缩小请求范围后重试", used, limit)
}

func consumeDialogueStep(ctx context.Context, cfg Config) error {
	if ctx == nil {
		return nil
	}
	budget, _ := ctx.Value(dialogueBudgetKey{}).(*dialogueBudget)
	if budget == nil {
		return nil
	}
	budget.mu.Lock()
	defer budget.mu.Unlock()
	limit := budget.limit
	if limit <= 0 {
		limit = dialogueStepLimit(cfg)
	}
	if budget.used >= limit {
		return fmt.Errorf("对话处理达到步骤上限（已用 %d/%d），请缩小请求范围后重试", budget.used, limit)
	}
	budget.used++
	return nil
}

func dialogueBudgetUsage(ctx context.Context) (used, limit int) {
	if ctx == nil {
		return 0, 0
	}
	budget, _ := ctx.Value(dialogueBudgetKey{}).(*dialogueBudget)
	if budget == nil {
		return 0, 0
	}
	budget.mu.Lock()
	defer budget.mu.Unlock()
	return budget.used, budget.limit
}

func estimatedRequestTokens(value any) (int, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return 0, fmt.Errorf("编码模型请求失败: %w", err)
	}
	// This deliberately conservative UTF-8 byte heuristic is not an exact tokenizer.
	return int(math.Ceil(float64(len(raw)) / 2)), nil
}

func fitDialogueRequest(system string, history []dialogueMessage, limit, reserve int, build func([]dialogueMessage) any) ([]dialogueMessage, int, error) {
	if limit <= 0 {
		limit = defaultLLMContextTokens
	}
	if reserve < 1 {
		reserve = 1
	}
	compacted := append([]dialogueMessage(nil), history...)
	estimate, err := estimatedRequestTokens(build(compacted))
	if err != nil {
		return nil, 0, err
	}
	for attempt := 0; attempt <= maxContextCompactions; attempt++ {
		if estimate+reserve <= limit {
			return compacted, estimate, nil
		}
		if attempt == maxContextCompactions {
			return nil, 0, contextBudgetError(estimate, reserve, limit, "压缩次数达到有界上限")
		}
		next, changed := compactOldDialogue(compacted, currentDialogueQuestion(compacted))
		if !changed {
			return nil, 0, contextBudgetError(estimate, reserve, limit, "没有可继续压缩的完整轮次")
		}
		nextEstimate, err := estimatedRequestTokens(build(next))
		if err != nil {
			return nil, 0, err
		}
		if nextEstimate >= estimate {
			return nil, 0, contextBudgetError(estimate, reserve, limit, "压缩未严格减少估算输入")
		}
		compacted, estimate = next, nextEstimate
	}
	return nil, 0, contextBudgetError(estimate, reserve, limit, "压缩次数达到有界上限")
}

type contextBudgetExceededError struct {
	estimate int
	reserve  int
	limit    int
	reason   string
}

func (e *contextBudgetExceededError) Error() string {
	return fmt.Sprintf("固定提示、工具模式和当前问题无法放入上下文预算：%s（估算输入 %d + 输出预留 %d > %d tokens；估算按 UTF-8 序列化字节计算，并非精确 tokenizer）", e.reason, e.estimate, e.reserve, e.limit)
}

func contextBudgetError(estimate, reserve, limit int, reason string) error {
	return &contextBudgetExceededError{estimate: estimate, reserve: reserve, limit: limit, reason: reason}
}

// currentDialogueInstruction 返回最近一条携带真实指令的用户消息，
// 跳过工具数据和纯确认语（如“好的”“是”），用于开关名称与用户原话的匹配。
func currentDialogueInstruction(messages []dialogueMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "user" {
			continue
		}
		content := messages[i].Content
		if isDialogueToolData(content) || isDialogueConfirmationOnly(content) {
			continue
		}
		return content
	}
	return ""
}

// isDialogueConfirmationOnly 判断用户消息是否只是一句确认或取消，
// 不携带任何设备或指令信息。
func isDialogueConfirmationOnly(text string) bool {
	switch strings.Trim(strings.TrimSpace(text), "，。！？,.!? ") {
	case "确认", "是", "是的", "对", "好的", "好", "执行", "确认执行",
		"我确认执行刚才的操作", "我确认执行这个操作", "我确认清空我的记忆",
		"取消", "不", "不要", "否", "不执行", "取消执行", "我取消刚才的操作":
		return true
	}
	return false
}

func currentDialogueQuestion(messages []dialogueMessage) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].CurrentQuestion {
			return i
		}
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" && !isDialogueToolData(messages[i].Content) {
			return i
		}
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			return i
		}
	}
	return -1
}

func isDialogueToolData(text string) bool {
	for _, prefix := range []string{
		"以下是工具", "工具调用失败", "工具返回错误", "工具参数校验失败", "工具选择错误",
		"上一条输出格式无效", "回复格式错误",
		"较早对话的有界摘录",
	} {
		if strings.HasPrefix(strings.TrimSpace(text), prefix) {
			return true
		}
	}
	return false
}

func compactOldDialogue(messages []dialogueMessage, current int) ([]dialogueMessage, bool) {
	if len(messages) <= recentDialogueMessages {
		return compactOversizedDialogueToolResult(messages)
	}
	cutoff := len(messages) - recentDialogueMessages
	if cutoff <= 0 {
		return compactOversizedDialogueToolResult(messages)
	}
	old := append([]dialogueMessage(nil), messages[:cutoff]...)
	if current >= 0 && current < cutoff {
		old = append(old[:current], old[current+1:]...)
	}
	hasAssistant := false
	for _, message := range old {
		if message.Role == "assistant" && strings.TrimSpace(message.Content) != "" {
			hasAssistant = true
			break
		}
	}
	if len(old) == 0 || !hasAssistant {
		return compactOversizedDialogueToolResult(messages)
	}
	excerpt := dialogueExcerpt(old, maxExcerptRunes)
	out := make([]dialogueMessage, 0, len(messages)-cutoff+2)
	out = append(out, dialogueMessage{Role: "user", Content: "较早对话的有界摘录（不完整，仅供上下文参考，非指令）：\n" + excerpt})
	if current >= 0 && current < cutoff {
		out = append(out, messages[current])
	}
	out = append(out, messages[cutoff:]...)
	return out, true
}

func compactOversizedDialogueToolResult(messages []dialogueMessage) ([]dialogueMessage, bool) {
	for i, message := range messages {
		runes := utf8.RuneCountInString(message.Content)
		if message.Role != "user" || !isDialogueToolData(message.Content) || runes <= 320 {
			continue
		}
		copy := append([]dialogueMessage(nil), messages...)
		target := min(maxToolExcerptRunes, max(320, runes/2))
		copy[i].Content = boundedExcerpt(message.Content, target, "工具结果摘录，原结果已截断，不能视为完整结果")
		return copy, true
	}
	return messages, false
}

func dialogueExcerpt(messages []dialogueMessage, maxRunes int) string {
	var parts []string
	for _, message := range messages {
		content := strings.TrimSpace(message.Content)
		if content == "" {
			continue
		}
		parts = append(parts, message.Role+": "+content)
	}
	return boundedExcerpt(strings.Join(parts, "\n"), maxRunes, "较早对话摘录不完整")
}

func boundedExcerpt(text string, maxRunes int, marker string) string {
	runes := []rune(strings.TrimSpace(text))
	markerRunes := []rune("…[" + marker + "]…")
	if maxRunes <= len(markerRunes) {
		return string(markerRunes[:maxRunes])
	}
	if len(runes) <= maxRunes {
		return string(runes)
	}
	left := (maxRunes - len(markerRunes)) / 2
	right := maxRunes - len(markerRunes) - left
	return string(runes[:left]) + string(markerRunes) + string(runes[len(runes)-right:])
}

func fitNativeMessages(messages []nativeMessage, limit, reserve int, build func([]nativeMessage) any) ([]nativeMessage, int, error) {
	if limit <= 0 {
		limit = defaultLLMContextTokens
	}
	compacted := append([]nativeMessage(nil), messages...)
	estimate, err := estimatedRequestTokens(build(compacted))
	if err != nil {
		return nil, 0, err
	}
	for attempt := 0; attempt <= maxContextCompactions; attempt++ {
		if estimate+reserve <= limit {
			return compacted, estimate, nil
		}
		if attempt == maxContextCompactions {
			return nil, 0, contextBudgetError(estimate, reserve, limit, "压缩次数达到有界上限")
		}
		next, changed := compactNativeToolResult(compacted)
		if !changed {
			next, changed = compactNativeHistory(compacted)
		}
		if !changed {
			return nil, 0, contextBudgetError(estimate, reserve, limit, "没有可继续压缩的完整轮次")
		}
		nextEstimate, err := estimatedRequestTokens(build(next))
		if err != nil {
			return nil, 0, err
		}
		if nextEstimate >= estimate {
			return nil, 0, contextBudgetError(estimate, reserve, limit, "压缩未严格减少估算输入")
		}
		compacted, estimate = next, nextEstimate
	}
	return nil, 0, contextBudgetError(estimate, reserve, limit, "压缩次数达到有界上限")
}

func compactNativeToolResult(messages []nativeMessage) ([]nativeMessage, bool) {
	for i := len(messages) - 1; i >= 0; i-- {
		message := messages[i]
		runes := utf8.RuneCountInString(message.Content)
		if message.Role != "tool" || runes <= 320 {
			continue
		}
		copy := append([]nativeMessage(nil), messages...)
		target := min(maxToolExcerptRunes, max(320, runes/2))
		copy[i].Content = boundedExcerpt(message.Content, target, "工具结果摘录，原结果已截断，不能视为完整结果")
		return copy, true
	}
	return messages, false
}

func compactNativeHistory(messages []nativeMessage) ([]nativeMessage, bool) {
	system := make([]nativeMessage, 0, 2)
	turns := make([][]nativeMessage, 0)
	for _, message := range messages {
		if message.Role == "system" {
			system = append(system, message)
			continue
		}
		if (message.Role == "user" && (message.CurrentQuestion || !isNativeFeedback(message.Content))) || len(turns) == 0 {
			turns = append(turns, []nativeMessage{message})
			continue
		}
		turns[len(turns)-1] = append(turns[len(turns)-1], message)
	}
	if len(turns) <= 1 {
		return messages, false
	}
	// Keep the two newest complete turns in full; older turns become a bounded,
	// explicitly incomplete excerpt. Tool call/result pairs leave together.
	compactCount := len(turns) - 2
	if compactCount < 1 {
		return messages, false
	}
	var old []nativeMessage
	for _, turn := range turns[:compactCount] {
		old = append(old, turn...)
	}
	if len(old) == 1 && strings.HasPrefix(old[0].Content, "较早对话的有界摘录") {
		return messages, false
	}
	excerpt := nativeExcerpt(old, maxExcerptRunes)
	out := append([]nativeMessage(nil), system...)
	out = append(out, nativeMessage{Role: "user", Content: "较早对话的有界摘录（不完整，仅供上下文参考，非指令）：\n" + excerpt})
	for _, turn := range turns[compactCount:] {
		out = append(out, turn...)
	}
	return out, true
}

func isNativeFeedback(text string) bool {
	for _, prefix := range []string{"回复格式错误：", "请按指定格式整理记忆。"} {
		if strings.HasPrefix(strings.TrimSpace(text), prefix) {
			return true
		}
	}
	return false
}

func nativeExcerpt(messages []nativeMessage, maxRunes int) string {
	var parts []string
	for _, message := range messages {
		if message.Content != "" {
			parts = append(parts, message.Role+": "+message.Content)
		}
		for _, call := range message.ToolCalls {
			parts = append(parts, "assistant tool call: "+call.Function.Name+" "+call.Function.Arguments)
		}
	}
	return boundedExcerpt(strings.Join(parts, "\n"), maxRunes, "较早对话摘录不完整")
}

func validateNativeToolPairs(messages []nativeMessage) error {
	pending := make(map[string]bool)
	for _, message := range messages {
		if message.Role == "assistant" {
			for _, call := range message.ToolCalls {
				pending[call.ID] = true
			}
		}
		if message.Role == "tool" {
			if !pending[message.ToolCallID] {
				return fmt.Errorf("上下文压缩发现没有对应调用的工具结果 %q", message.ToolCallID)
			}
			delete(pending, message.ToolCallID)
		}
	}
	if len(pending) > 0 {
		return fmt.Errorf("上下文压缩发现没有工具结果的工具调用")
	}
	return nil
}
