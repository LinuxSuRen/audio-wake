package main

import (
	"context"
	"strings"
)

// recentSpeechContext 返回最近几条用户话术（旧→新），作为 ASR 纠错上下文。
func (a *App) recentSpeechContext(limit int) []string {
	if limit <= 0 {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	collected := make([]string, 0, limit)
	for i := len(a.conversation) - 1; i >= 0 && len(collected) < limit; i-- {
		entry := a.conversation[i]
		if entry.Kind == "speech" && strings.TrimSpace(entry.Text) != "" {
			collected = append(collected, entry.Text)
		}
	}
	// collected 是新→旧，翻转为旧→新。
	for i, j := 0, len(collected)-1; i < j; i, j = i+1, j-1 {
		collected[i], collected[j] = collected[j], collected[i]
	}
	return collected
}

// correctSpeechText 结合最近对话上下文纠正识别文字中的错别字与同音字错误。
// 纠错失败、结果为空或明显异常时一律返回原文，绝不阻塞主流程。
func (a *App) correctSpeechText(ctx context.Context, client *llmClient, text string) string {
	trimmed := strings.TrimSpace(text)
	if client == nil || trimmed == "" {
		return text
	}
	context := a.recentSpeechContext(5)
	// 追加实体缓存中的规范名与别名（§3.4），总长上限 200 字。
	if entities := a.entityNameCandidates(200); len(entities) > 0 {
		context = append(context, entities...)
	}
	corrected, err := client.correctTranscription(ctx, trimmed, context)
	if err != nil {
		return text
	}
	corrected = strings.TrimSpace(corrected)
	if corrected == "" || corrected == trimmed {
		return text
	}
	// 纠错只做最小修正；输出明显长于原文视为异常，忽略。
	if input, output := len([]rune(trimmed)), len([]rune(corrected)); output > input+16 {
		return text
	}
	return corrected
}
