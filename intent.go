package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// IntentStatus 是语义理解与 MCP 工具调用的实时状态。
type IntentStatus struct {
	Busy       bool       `json:"busy"`
	Phase      string     `json:"phase"`
	Tools      []ToolInfo `json:"tools"`
	LastText   string     `json:"lastText"`
	Source     string     `json:"source"`
	Rule       string     `json:"rule"`
	LastTool   string     `json:"lastTool"`
	LastArgs   string     `json:"lastArgs"`
	LastResult string     `json:"lastResult"`
	LastError  string     `json:"lastError"`
	LastAt     string     `json:"lastAt"`
}

func (a *App) dispatchIntent(text string) {
	a.mu.Lock()
	ch := a.intentCh
	running := a.running
	a.mu.Unlock()
	if !running || ch == nil {
		return
	}
	select {
	case ch <- text:
	default:
		a.log("info", "上一条语义指令还在处理，已忽略这句")
	}
}

func (a *App) runIntentWorker(ctx context.Context, cfg Config, jobs <-chan string, done chan<- struct{}) {
	defer close(done)
	defer func() {
		a.mu.Lock()
		a.intent.Busy = false
		a.intent.Phase = ""
		a.mu.Unlock()
		a.broadcast()
	}()

	mgr := newMCPManager()
	defer mgr.Close()

	a.log("info", "正在连接 MCP 服务器…")
	rep := mgr.Connect(ctx, cfg)
	tools := mgr.Tools()
	a.setIntentTools(tools)
	for _, warning := range rep.Warnings {
		a.log("error", warning)
	}
	if len(tools) == 0 {
		a.log("info", "语义理解已启用，但没有可用的 MCP 工具")
	} else {
		a.log("info", fmt.Sprintf("语义理解已就绪：%d 个 MCP 工具", len(tools)))
	}

	var client *llmClient
	if cfg.IntentUsesLLM() {
		client = newLLMClient(cfg)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case text := <-jobs:
			a.runIntent(ctx, client, mgr, cfg, text)
		}
	}
}

func (a *App) runIntent(ctx context.Context, client *llmClient, mgr *mcpManager, cfg Config, text string) {
	a.mu.Lock()
	a.intent.Busy = true
	a.intent.Phase = "thinking"
	a.intent.LastText = clipText(text, 200)
	a.intent.Source = ""
	a.intent.Rule = ""
	a.intent.LastTool = ""
	a.intent.LastArgs = ""
	a.intent.LastResult = ""
	a.intent.LastError = ""
	a.mu.Unlock()
	a.broadcast()
	a.log("intent", "正在理解："+clipText(text, 80))

	tools := mgr.Tools()

	var (
		tool string
		args map[string]any
	)
	if cfg.IntentUsesRules() {
		match, ok := matchIntentRules(cfg.IntentRules, text, tools)
		if ok {
			label := match.Rule.Name
			if label == "" {
				label = match.Keyword
			}
			a.setIntentSource("rule", label)
			a.log("intent", fmt.Sprintf("规则「%s」命中关键词「%s」", label, match.Keyword))
			if match.Command != "" {
				a.callIntentCommand(ctx, cfg, match)
				return
			}
			tool, args = match.Tool, match.Args
		} else {
			a.log("intent", "规则未命中")
		}
	}

	if tool == "" {
		if !cfg.IntentUsesLLM() {
			a.log("intent", "没有匹配的规则")
			a.finishIntent("", "", "没有匹配的规则", nil)
			return
		}
		if client == nil {
			a.finishIntent("", "", "", fmt.Errorf("大模型客户端未初始化"))
			return
		}
		a.setIntentSource("llm", "")
		a.log("intent", "交给大模型选择工具")
		res, err := client.Route(ctx, text, tools)
		if err != nil {
			if ctx.Err() == nil {
				a.finishIntent("", "", "", err)
			}
			return
		}
		if res.Tool == "" || res.Tool == "none" {
			a.log("intent", "没有找到合适的工具")
			a.finishIntent("", "", "没有匹配的工具", nil)
			return
		}
		tool, args = res.Tool, res.Arguments
	}

	a.callIntentTool(ctx, mgr, cfg, tool, args)
}

func (a *App) setIntentSource(source, rule string) {
	a.mu.Lock()
	a.intent.Source = source
	a.intent.Rule = rule
	a.mu.Unlock()
	a.broadcast()
}

// callIntentCommand 执行由关键词规则显式配置的本地命令。
// 这条路径与 MCP 工具完全独立，大模型无法触发。
func (a *App) callIntentCommand(ctx context.Context, cfg Config, match ruleMatch) {
	display := "命令 " + formatRuleCommand(match.Command, match.CommandArgs)

	a.mu.Lock()
	a.intent.Phase = "calling"
	a.mu.Unlock()
	a.broadcast()
	a.log("intent", "执行本地命令："+display)

	if !cfg.MCPAutoRun {
		a.log("info", "已关闭自动执行，只记录命令")
		a.finishIntent(display, "", "未执行（自动执行已关闭）", nil)
		return
	}

	out, err := runRuleCommand(ctx, match)
	if err != nil {
		if ctx.Err() == nil {
			a.log("error", fmt.Sprintf("%s 执行失败：%s", display, clipText(out, 300)))
			a.finishIntent(display, "", clipText(out, 500), err)
		}
		return
	}
	a.log("tool", fmt.Sprintf("%s 执行完成：%s", display, clipText(out, 400)))
	a.finishIntent(display, "", clipText(out, 500), nil)
}

func (a *App) callIntentTool(ctx context.Context, mgr *mcpManager, cfg Config, tool string, args map[string]any) {
	b, ok := mgr.Lookup(tool)
	if !ok {
		a.finishIntent(tool, "", "", fmt.Errorf("选择了不存在的工具 %q", tool))
		return
	}
	if args == nil {
		args = map[string]any{}
	}
	display := b.info.Server + "." + b.info.Original
	argsJSON, _ := json.Marshal(args)
	argText := clipText(string(argsJSON), 300)

	a.mu.Lock()
	a.intent.Phase = "calling"
	a.mu.Unlock()
	a.broadcast()
	a.log("intent", fmt.Sprintf("调用 %s，参数 %s", display, argText))

	if !cfg.MCPAutoRun {
		a.log("info", "已关闭自动执行，只记录计划")
		a.finishIntent(display, argText, "未执行（自动执行已关闭）", nil)
		return
	}

	out, isErr, err := mgr.Call(ctx, tool, args)
	if err != nil {
		if ctx.Err() == nil {
			a.finishIntent(display, argText, "", err)
		}
		return
	}
	if isErr {
		a.log("error", fmt.Sprintf("工具 %s 返回错误：%s", display, clipText(out, 300)))
		a.finishIntent(display, argText, clipText(out, 500), fmt.Errorf("工具 %s 返回错误", display))
		return
	}
	a.log("tool", fmt.Sprintf("%s 执行完成：%s", display, clipText(out, 400)))
	a.finishIntent(display, argText, clipText(out, 500), nil)
}

func (a *App) finishIntent(tool, args, result string, err error) {
	errText := ""
	if err != nil {
		errText = err.Error()
	}
	a.mu.Lock()
	a.intent.Busy = false
	a.intent.Phase = ""
	a.intent.LastTool = tool
	a.intent.LastArgs = args
	a.intent.LastResult = result
	a.intent.LastError = errText
	a.intent.LastAt = time.Now().Format("15:04:05")
	a.mu.Unlock()
	if err != nil {
		a.log("error", err.Error())
	}
	a.broadcast()
}

func (a *App) setIntentTools(tools []ToolInfo) {
	a.mu.Lock()
	a.intent.Tools = tools
	a.mu.Unlock()
	a.broadcast()
}

// TestLLM 只检查模型服务是否连通。
func (a *App) TestLLM(ctx context.Context) (string, error) {
	a.mu.Lock()
	cfg := a.cfg
	a.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.LLMTimeoutMS)*time.Millisecond)
	defer cancel()
	client := newLLMClient(cfg)
	latency, err := client.Ping(ctx)
	if err != nil {
		a.log("error", "模型测试失败: "+err.Error())
		return "", err
	}
	msg := fmt.Sprintf("模型可用，延迟 %d ms", latency.Milliseconds())
	a.log("info", msg)
	return msg, nil
}

// TestMCP 连接一遍 MCP 服务器，把工具列表显示到界面。
func (a *App) TestMCP(ctx context.Context) (string, error) {
	a.mu.Lock()
	if a.running || a.testing {
		a.mu.Unlock()
		return "", fmt.Errorf("请先停止监听后再刷新工具")
	}
	cfg := a.cfg
	a.mu.Unlock()
	if len(cfg.MCPServers) == 0 {
		return "", fmt.Errorf("还没有配置 MCP 服务器")
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	mgr := newMCPManager()
	rep := mgr.Connect(ctx, cfg)
	tools := mgr.Tools()
	mgr.Close()

	a.setIntentTools(tools)
	for _, warning := range rep.Warnings {
		a.log("error", warning)
	}
	if rep.Servers == 0 {
		return "", fmt.Errorf("没有 MCP 服务器连接成功")
	}
	msg := fmt.Sprintf("已连接 %d 个服务器，发现 %d 个工具", rep.Servers, len(tools))
	a.log("info", msg)
	return msg, nil
}
