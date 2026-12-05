package main

import "strings"

// ruleMatch 是一条规则解析结果。Command 非空时表示本地命令，否则是 MCP 工具。
type ruleMatch struct {
	Rule        IntentRule
	Tool        string
	Args        map[string]any
	Command     string
	CommandArgs []string
	Keyword     string
}

// intentPunct 在匹配前会被忽略，避免 ASR 标点和空格影响关键词命中。
const intentPunct = " \t\r\n，。！？、；：,.!?;:\"'“”‘’（）()【】[]<>《》…—-~·"

func normalizeIntentText(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune(intentPunct, r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func matchesMCPRule(rules []IntentRule, text string) bool {
	text = normalizeIntentText(text)
	for _, rule := range rules {
		if !rule.Disabled && rule.Tool != "" && ruleMatchesText(rule, text) {
			return true
		}
	}
	return false
}

func firstMatchingRuleIsCommand(rules []IntentRule, text string) bool {
	text = normalizeIntentText(text)
	for _, rule := range rules {
		if !rule.Disabled && (rule.Tool != "" || rule.Command != "") && ruleMatchesText(rule, text) {
			return rule.Command != ""
		}
	}
	return false
}

func ruleMatchesText(rule IntentRule, normalizedText string) bool {
	for _, keyword := range rule.Keywords {
		keyword = normalizeIntentText(keyword)
		if keyword != "" && strings.Contains(normalizedText, keyword) {
			return true
		}
	}
	return false
}

// matchIntentRules 按配置顺序匹配第一条命中的规则；工具不存在或已停用的规则会跳过。
// 命令规则不依赖 MCP 工具，只有规则模式会走到这里，大模型不会看到或执行命令。
func matchIntentRules(rules []IntentRule, text string, tools []ToolInfo) (ruleMatch, bool) {
	normText := normalizeIntentText(text)
	if normText == "" {
		return ruleMatch{}, false
	}
	for _, rule := range rules {
		if rule.Disabled || (rule.Tool == "" && rule.Command == "") {
			continue
		}
		tool := ""
		if rule.Command == "" {
			var ok bool
			tool, ok = resolveRuleTool(rule.Tool, tools)
			if !ok {
				continue
			}
		}
		for _, keyword := range rule.Keywords {
			normKeyword := normalizeIntentText(keyword)
			if normKeyword == "" || !strings.Contains(normText, normKeyword) {
				continue
			}
			if rule.Command != "" {
				return ruleMatch{
					Rule:        rule,
					Command:     rule.Command,
					CommandArgs: renderCommandArgs(rule.CommandArgs, text, keyword),
					Keyword:     keyword,
				}, true
			}
			return ruleMatch{
				Rule:    rule,
				Tool:    tool,
				Args:    renderRuleArgs(rule.Args, text, keyword),
				Keyword: keyword,
			}, true
		}
	}
	return ruleMatch{}, false
}

// resolveRuleTool 同时接受 MCP 暴露的 server__tool 和界面展示的 server.tool。
func resolveRuleTool(name string, tools []ToolInfo) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", false
	}
	for _, t := range tools {
		if t.Name == name {
			return t.Name, true
		}
	}
	if alt := strings.Replace(name, ".", "__", 1); alt != name {
		for _, t := range tools {
			if t.Name == alt {
				return t.Name, true
			}
		}
	}
	return "", false
}

func renderRuleArgs(args map[string]any, text, keyword string) map[string]any {
	out := make(map[string]any, len(args)+1)
	rest := stripRuleKeyword(text, keyword)
	for k, v := range args {
		s, ok := v.(string)
		if !ok {
			out[k] = v
			continue
		}
		out[k] = renderRulePlaceholders(s, text, rest, keyword)
	}
	return out
}

// renderCommandArgs 与 renderRuleArgs 使用同样的占位符，但保持参数为字符串数组，
// 这样命令不经过 shell，也不会发生引号或通配符展开。
func renderCommandArgs(args []string, text, keyword string) []string {
	out := make([]string, len(args))
	rest := stripRuleKeyword(text, keyword)
	for i, arg := range args {
		out[i] = renderRulePlaceholders(arg, text, rest, keyword)
	}
	return out
}

func renderRulePlaceholders(s, text, rest, keyword string) string {
	s = strings.ReplaceAll(s, "{text}", strings.TrimSpace(text))
	s = strings.ReplaceAll(s, "{keyword}", keyword)
	s = strings.ReplaceAll(s, "{rest}", rest)
	return s
}

// stripRuleKeyword 从原句中移除命中的关键词，得到 {rest}。
func stripRuleKeyword(text, keyword string) string {
	rest := text
	if keyword != "" {
		if i := strings.Index(rest, keyword); i >= 0 {
			rest = rest[:i] + rest[i+len(keyword):]
		} else {
			// 原文里有关键词之间夹着空格或标点时，用规范化文本兜底。
			normKeyword := normalizeIntentText(keyword)
			if normKeyword != "" {
				rest = strings.Replace(normalizeIntentText(rest), normKeyword, "", 1)
			}
		}
	}
	return strings.Trim(rest, intentPunct)
}
