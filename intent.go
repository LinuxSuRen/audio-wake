package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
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

// MCP 后台重连节奏：5 秒、10 秒、20 秒，之后固定 30 秒一次。
// 变量形式便于测试缩短等待时间。
var (
	mcpRetryInitialDelay = 5 * time.Second
	mcpRetryMaxDelay     = 30 * time.Second
)

const mcpRetryConnectTimeout = 10 * time.Second

func (a *App) dispatchIntent(request intentRequest) {
	a.mu.Lock()
	ch := a.intentCh
	running := a.running
	a.mu.Unlock()
	if !running || ch == nil {
		return
	}
	select {
	case ch <- request:
	default:
		a.log("info", "上一条语义指令还在处理，已忽略这句")
	}
}

func (a *App) runIntentWorker(ctx context.Context, cfg Config, jobs <-chan intentRequest, done chan<- struct{}) {
	defer close(done)
	defer func() {
		a.mu.Lock()
		a.intent.Busy = false
		a.intent.Phase = ""
		a.mu.Unlock()
		a.broadcast()
	}()

	mgr := newMCPManager()
	// 语音刷新会替换 mgr，退出时必须关闭当前管理器而不是最初那个。
	defer func() { mgr.Close() }()
	defer a.setActiveMCP(nil)
	a.setActiveMCP(mgr)

	// 后台重连状态：按逐渐延长的间隔补齐尚未连上的 MCP 服务器。
	retryDelay := mcpRetryInitialDelay
	retryAttempts := 0
	var retryTimer *time.Timer
	stopRetry := func() {
		if retryTimer != nil {
			retryTimer.Stop()
			retryTimer = nil
		}
	}
	defer stopRetry()
	scheduleRetry := func() {
		if retryTimer == nil {
			retryTimer = time.NewTimer(retryDelay)
		}
	}
	retryC := func() <-chan time.Time {
		if retryTimer == nil {
			return nil
		}
		return retryTimer.C
	}
	resetRetry := func() {
		stopRetry()
		retryDelay = mcpRetryInitialDelay
		retryAttempts = 0
	}
	needsMCPRetry := func() bool {
		return hasEnabledMCPServer(cfg) && mgr.ConnectedServers() < enabledMCPServerCount(cfg)
	}

	a.connectMCP(ctx, mgr, cfg)
	if ctx.Err() != nil {
		return
	}
	if hasEnabledMCPServer(cfg) && len(mgr.Tools()) == 0 {
		if needsMCPRetry() {
			a.requestSpokenAnswer(ctx, "设备控制工具暂时不可用，我会在后台持续尝试连接。")
		} else {
			a.requestSpokenAnswer(ctx, "设备控制工具没有可用工具，请检查 MCP 服务器。")
		}
	}

	var client *llmClient
	if cfg.IntentUsesLLM() {
		client = newLLMClient(cfg)
	}
	type session struct {
		dialogue dialogue
		native   nativeDialogue
	}
	sessions := make(map[string]*session)
	hasActivePending := func(cached *session, now time.Time) bool {
		return cached.dialogue.pending != nil && now.Before(cached.dialogue.pending.expiresAt) ||
			cached.native.pending != nil && now.Before(cached.native.pending.expiresAt) ||
			cached.native.pendingForget && !cached.native.lastAt.IsZero() && now.Sub(cached.native.lastAt) <= dialogueIdleTimeout
	}
	hasPendingTool := func(cached *session, now time.Time) bool {
		return cached.dialogue.pending != nil && now.Before(cached.dialogue.pending.expiresAt) ||
			cached.native.pending != nil && now.Before(cached.native.pending.expiresAt)
	}
	for {
		// 没有连接上全部启用的服务器时保持后台重试；全部就绪后清空退避。
		if needsMCPRetry() {
			scheduleRetry()
		} else {
			resetRetry()
		}
		select {
		case <-ctx.Done():
			return
		case <-retryC():
			// 定时器已触发：先清空计时器，再延长下一次重试间隔。
			retryTimer = nil
			retryAttempts++
			retryDelay *= 2
			if retryDelay > mcpRetryMaxDelay {
				retryDelay = mcpRetryMaxDelay
			}
			if needsMCPRetry() {
				a.retryMCPConnection(ctx, mgr, cfg, retryAttempts)
			}
		case request, ok := <-jobs:
			if !ok {
				return
			}
			text := request.Text
			turnCfg := cfg
			identity := request.Speaker
			key := identity.ID
			var memory *memoryStore
			if !cfg.SpeakerEnabled {
				key = "legacy"
				identity = speakerIdentity{}
				memory = a.memory
			} else if identity.Reliable && identity.ID != "" {
				memory = speakerMemoryStore(a.cfgPath, identity.ID)
			} else {
				key = ""
				identity = speakerIdentity{Name: "身份不确定"}
				turnCfg.MemoryEnabled = false
			}
			current := sessions[key]
			if current == nil || key == "" {
				current = &session{}
				if key != "" {
					sessions[key] = current
				}
			}
			// 清理过期的短期状态；待确认操作仍交给原有过期提示处理。
			for id, cached := range sessions {
				pendingExpired := (cached.dialogue.pending == nil || time.Now().After(cached.dialogue.pending.expiresAt)) &&
					(cached.native.pending == nil || time.Now().After(cached.native.pending.expiresAt))
				if id != key && pendingExpired &&
					time.Since(cached.dialogue.lastAt) > dialogueIdleTimeout &&
					time.Since(cached.native.lastAt) > dialogueIdleTimeout {
					delete(sessions, id)
				}
			}
			turnCtx := context.WithValue(ctx, speakerTurnKey{}, speakerTurn{
				Speaker: identity, RequestID: request.RequestID, Memory: memory,
			})
			if isMCPReloadRequest(text) {
				a.mu.Lock()
				a.intent.Busy = true
				a.intent.Phase = "connecting"
				a.intent.LastText = clipText(text, 200)
				a.intent.Source = "voice-command"
				a.mu.Unlock()
				a.broadcast()
				pending := false
				for _, cached := range sessions {
					if hasPendingTool(cached, time.Now()) {
						pending = true
						break
					}
				}
				if pending {
					msg := "还有工具操作正在等待确认，请先确认或取消，再刷新 MCP 工具。"
					a.logFor(turnCtx, "intent", msg)
					a.finishIntentFor(turnCtx, "", "", msg, nil)
					a.requestSpokenAnswer(turnCtx, msg)
					continue
				}
				a.logFor(turnCtx, "intent", "正在按最新配置重新加载 MCP 工具…")
				a.mu.Lock()
				latest := a.cfg
				a.mu.Unlock()
				// 先在新配置上完成连接，成功后才替换运行中的 cfg 和管理器；
				// 否则后台重连会把新配置的服务器补进保留的旧管理器。
				nextCfg := cfg
				nextCfg.MCPServers = latest.MCPServers
				nextCfg.LLMMaxTools = latest.LLMMaxTools
				nextCfg.MCPAutoRun = latest.MCPAutoRun
				next := newMCPManager()
				report := next.Connect(turnCtx, nextCfg)
				if ctx.Err() != nil {
					next.Close()
					return
				}
				for _, warning := range report.Warnings {
					a.logFor(turnCtx, "error", warning)
				}
				if report.Servers < enabledMCPServerCount(nextCfg) {
					next.Close()
					a.setIntentTools(mgr.Tools())
					msg := "最新配置未能全部连接，已保留原有工具；请查看设置页中的错误记录。"
					a.finishIntentFor(turnCtx, "", "", msg, nil)
					a.requestSpokenAnswer(turnCtx, msg)
					continue
				}
				cfg = nextCfg
				old := mgr
				mgr = next
				a.setIntentTools(mgr.Tools())
				a.setActiveMCP(mgr)
				old.Close()
				if len(report.Warnings) > 0 {
					a.logFor(turnCtx, "info", "MCP 工具列表有警告，详情请查看记录")
				}
				msg := fmt.Sprintf("MCP 工具已刷新，连接 %d 个服务器，发现 %d 个工具。", report.Servers, report.Tools)
				if len(report.Warnings) > 0 {
					msg += "部分工具未加载，请查看界面记录。"
				}
				a.finishIntentFor(turnCtx, "", "", msg, nil)
				a.requestSpokenAnswer(turnCtx, msg)
				continue
			}
			if confirmationAttempt(text) {
				now := time.Now()
				blocked := false
				for id, cached := range sessions {
					if id != key && hasActivePending(cached, now) {
						msg := "这项操作仍在等待发起者确认。请由刚才提出操作的人说“我确认执行刚才的操作”或“取消”。"
						a.logFor(turnCtx, "intent", msg)
						a.finishIntentFor(turnCtx, "", "", msg, nil)
						a.requestSpokenReply(turnCtx, msg)
						blocked = true
						break
					}
				}
				if blocked {
					continue
				}
			}
			a.discardQueuedQuestion(turnCtx)
			d, native := &current.dialogue, &current.native
			localCommand := cfg.IntentUsesRules() && firstMatchingRuleIsCommand(cfg.IntentRules, text)
			if len(mgr.Tools()) == 0 && hasEnabledMCPServer(cfg) && !localCommand && d.pending == nil && native.pending == nil && !native.pendingForget {
				a.requestSpokenAnswer(turnCtx, "设备控制工具不可用，正在尝试重新连接。")
				a.connectMCP(turnCtx, mgr, cfg)
				if ctx.Err() != nil {
					return
				}
				if len(mgr.Tools()) > 0 {
					a.requestSpokenAnswer(turnCtx, "设备控制工具已连接，正在处理您的请求。")
				}
			}
			if cfg.IntentUsesLLM() {
				a.runNativeIntentDialogue(turnCtx, client, mgr, turnCfg, text, native)
			} else {
				a.runIntentDialogue(turnCtx, client, mgr, turnCfg, text, d)
			}
		}
	}
}

func hasEnabledMCPServer(cfg Config) bool {
	return enabledMCPServerCount(cfg) > 0
}

func enabledMCPServerCount(cfg Config) int {
	count := 0
	for _, server := range cfg.MCPServers {
		if !server.Disabled {
			count++
		}
	}
	return count
}

func (a *App) connectMCP(ctx context.Context, mgr *mcpManager, cfg Config) mcpReport {
	a.log("info", "正在连接 MCP 服务器…")
	rep := mgr.ConnectMissing(ctx, cfg)
	if ctx.Err() != nil {
		return rep
	}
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
	a.logRemoteSkills(mgr, cfg)
	return rep
}

// logRemoteSkills 记录 MCP 服务器按需提供的远程 Skill，
// 便于在运行日志里确认 Skill 是否真的可用；没有远程 Skill 时不刷日志。
func (a *App) logRemoteSkills(mgr *mcpManager, cfg Config) {
	if !cfg.SkillsEnabled {
		return
	}
	remote := mgr.RemoteSkills()
	if len(remote) == 0 {
		return
	}
	names := make([]string, 0, len(remote))
	for _, skill := range remote {
		names = append(names, skill.Server+"/"+skill.Name)
	}
	a.log("info", fmt.Sprintf("MCP 远程 Skills：%d 个（%s）", len(remote), strings.Join(names, "、")))
}

// retryMCPConnection 在监听期间补齐尚未连上的 MCP 服务器。
// 连接成功后工具立即接入当前助手，不需要重新开始监听。
func (a *App) retryMCPConnection(ctx context.Context, mgr *mcpManager, cfg Config, attempt int) {
	enabled := enabledMCPServerCount(cfg)
	cctx, cancel := context.WithTimeout(ctx, mcpRetryConnectTimeout)
	rep := mgr.ConnectMissing(cctx, cfg)
	cancel()
	if ctx.Err() != nil {
		return
	}
	a.setIntentTools(mgr.Tools())
	if rep.Servers >= enabled {
		a.log("info", fmt.Sprintf("MCP 已连接：%d 个服务器，%d 个工具，助手已接入", rep.Servers, rep.Tools))
		a.logRemoteSkills(mgr, cfg)
		return
	}
	// 持续重连时不重复刷屏，只在最初几次提示进度。
	if attempt <= 3 {
		a.log("info", fmt.Sprintf("MCP 尚未全部连接（%d/%d 个服务器），后台会继续重试", rep.Servers, enabled))
	}
}

func isMCPReloadRequest(text string) bool {
	text = strings.ToLower(strings.Join(strings.Fields(text), ""))
	for _, phrase := range []string{
		"重新加载mcp", "重新加载最新mcp", "重新加载最新的mcp", "重新载入mcp",
		"重载mcp", "重载一下mcp", "刷新mcp", "刷新一下mcp",
		"加载最新mcp", "加载最新的mcp", "应用最新mcp", "重新连接mcp",
		"更新mcp工具", "刷新mcp工具",
	} {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

func (a *App) runIntent(ctx context.Context, client *llmClient, mgr *mcpManager, cfg Config, text string) {
	a.runIntentDialogue(ctx, client, mgr, cfg, text, &dialogue{})
}

func (a *App) runIntentDialogue(ctx context.Context, client *llmClient, mgr *mcpManager, cfg Config, text string, d *dialogue) {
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
	a.logFor(ctx, "intent", "正在理解："+clipText(text, 80))

	tools := mgr.Tools()

	pendingExpired := d.pending != nil && time.Now().After(d.pending.expiresAt)
	dialogueExpired := !d.lastAt.IsZero() && time.Since(d.lastAt) > dialogueIdleTimeout
	if pendingExpired || dialogueExpired {
		hadPending := d.pending != nil
		*d = dialogue{}
		if hadPending {
			a.log("intent", "待确认操作已过期，不会执行")
			if confirmationResponse(text) == 1 {
				msg := "待确认操作已过期，请重新提出请求。"
				a.finishIntentFor(ctx, "", "", msg, nil)
				a.requestSpokenAnswer(ctx, msg)
				return
			}
		}
	}
	if d.pending != nil {
		pending := d.pending
		d.pending = nil
		switch confirmationResponse(text) {
		case 1:
			if cfg.ConfirmSamePerson && pending.speakerID != "" {
				if confirmID := turnFromContext(ctx).Speaker.ID; confirmID != pending.speakerID {
					msg := "这项操作需要由发起者本人确认，但确认的声音与发起者不一致，因此没有执行。请发起者本人说“确认执行”。"
					a.logFor(ctx, "intent", msg)
					a.finishIntentFor(ctx, "", "", msg, nil)
					a.requestSpokenReply(ctx, msg)
					return
				}
			}
			d.addQuestion(text)
			if pending.fromRule {
				a.setIntentSource("rule", "")
				if client != nil && cfg.IntentUsesLLM() {
					a.executeDialogueTool(ctx, client, mgr, cfg, d, pending.tool, pending.args)
				} else {
					a.callIntentTool(ctx, mgr, cfg, pending.tool, pending.args)
				}
			} else {
				a.setIntentSource("llm", "")
				a.executeDialogueTool(ctx, client, mgr, cfg, d, pending.tool, pending.args)
			}
			return
		case -1:
			d.addQuestion(text)
			d.add("assistant", "已取消待确认的工具调用。")
			a.log("intent", "已取消工具调用")
			a.finishIntentFor(ctx, "", "", "已取消工具调用", nil)
			a.requestSpokenAnswer(ctx, "已取消工具调用。")
			return
		default:
			d.add("assistant", "此前待确认的工具调用已取消，用户正在修改或重新提出请求。")
		}
	}
	if d.pending == nil && explicitConfirmationWaiver(text) {
		d.confirmationWaived = true
		d.lastAt = time.Now()
	}
	// A clarification or correction continues the dialogue before trying keyword rules.
	if len(d.messages) > 0 && cfg.IntentUsesLLM() && len(tools) > 0 {
		a.setIntentSource("llm", "")
		d.addQuestion(text)
		a.continueDialogue(ctx, client, mgr, cfg, d, false)
		return
	}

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
				d.confirmationWaived = false
				a.callIntentCommand(ctx, cfg, match)
				return
			}
			tool, args = match.Tool, match.Args
		} else {
			a.log("intent", "规则未命中")
		}
	}

	if tool == "" {
		if len(tools) == 0 && (cfg.IntentUsesLLM() || hasEnabledMCPServer(cfg) || matchesMCPRule(cfg.IntentRules, text)) {
			msg := "没有发现可用的 MCP 工具，设备控制不可用，请检查服务器连接。"
			a.log("intent", "没有可用的 MCP 工具")
			d.confirmationWaived = false
			a.finishIntentFor(ctx, "", "", msg, nil)
			a.requestSpokenAnswer(ctx, msg)
			return
		}
		if !cfg.IntentUsesLLM() {
			a.log("intent", "没有匹配的规则")
			d.confirmationWaived = false
			a.finishIntentFor(ctx, "", "", "没有匹配的规则", nil)
			return
		}
		if client == nil {
			a.finishIntentFor(ctx, "", "", "", fmt.Errorf("大模型客户端未初始化"))
			return
		}
		a.setIntentSource("llm", "")
		d.addQuestion(text)
		a.continueDialogue(ctx, client, mgr, cfg, d, false)
		return
	}

	if client != nil && cfg.IntentUsesLLM() && cfg.MCPAutoRun {
		d.addQuestion(text)
	}
	if binding, ok := mgr.Lookup(tool); ok && cfg.MCPAutoRun && cfg.ConfirmSamePerson && !binding.info.ReadOnly {
		if d.confirmationWaived {
			d.confirmationWaived = false
			a.logFor(ctx, "intent", "用户明确要求无需二次确认，继续执行本次操作")
		} else {
			a.requestToolConfirmation(ctx, cfg, d, binding.info, args, true)
			return
		}
	}
	if client != nil && cfg.IntentUsesLLM() && cfg.MCPAutoRun {
		a.executeDialogueTool(ctx, client, mgr, cfg, d, tool, args)
		return
	}
	d.confirmationWaived = false
	a.callIntentTool(ctx, mgr, cfg, tool, args)
}

func describeAvailableMCPTools(tools []ToolInfo) string {
	items := make([]string, 0, len(tools))
	for _, tool := range tools {
		item := tool.Name
		if tool.Description != "" {
			item += "（" + tool.Description + "）"
		}
		items = append(items, item)
	}
	return "我当前可以使用以下 MCP 工具：" + strings.Join(items, "；")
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
func (a *App) callIntentCommand(ctx context.Context, cfg Config, match ruleMatch) (string, error) {
	display := "命令 " + formatRuleCommand(match.Command, match.CommandArgs)

	a.mu.Lock()
	a.intent.Phase = "calling"
	a.mu.Unlock()
	a.broadcast()
	a.logFor(ctx, "intent", "执行本地命令："+display)

	if !cfg.MCPAutoRun {
		a.log("info", "已关闭自动执行，只记录命令")
		a.finishIntentFor(ctx, display, "", "未执行（自动执行已关闭）", nil)
		return "未执行（自动执行已关闭）", nil
	}

	out, err := runRuleCommand(ctx, match)
	if err != nil {
		if ctx.Err() == nil {
			a.log("error", fmt.Sprintf("%s 执行失败：%s", display, clipText(out, 300)))
			a.finishIntentFor(ctx, display, "", clipText(out, 500), err)
		}
		return "", err
	}
	a.logFor(ctx, "tool", fmt.Sprintf("%s 执行完成：%s", display, clipText(out, 400)))
	a.finishIntentFor(ctx, display, "", clipText(out, 500), nil)
	return clipText(out, 500), nil
}

func (a *App) callIntentTool(ctx context.Context, mgr *mcpManager, cfg Config, tool string, args map[string]any) {
	b, ok := mgr.Lookup(tool)
	if !ok {
		a.finishIntentFor(ctx, tool, "", "", fmt.Errorf("选择了不存在的工具 %q", tool))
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
	a.logFor(ctx, "intent", fmt.Sprintf("调用 %s，参数 %s", display, argText))

	if !cfg.MCPAutoRun {
		a.log("info", "已关闭自动执行，只记录计划")
		a.finishIntentFor(ctx, display, argText, "未执行（自动执行已关闭）", nil)
		a.requestSpokenAnswer(ctx, "自动执行已关闭，操作没有执行。")
		return
	}
	preflight, err := a.preflightEntities(ctx, mgr, b, args, "")
	if err != nil {
		a.finishIntentFor(ctx, display, argText, "", err)
		return
	}
	if preflight.Checked && !preflight.Matches {
		name, _ := args[b.contract.Preflight.ArgField].(string)
		a.finishIntentFor(ctx, display, argText, "", fmt.Errorf("实体名称 %q 不在 %s 返回的列表中，操作未执行", name, preflight.List.Name))
		return
	}

	out, isErr, err := mgr.Call(ctx, tool, args)
	if err != nil {
		if ctx.Err() == nil {
			a.setIntentTools(mgr.Tools())
			a.finishIntentFor(ctx, display, argText, "", fmt.Errorf("工具调用失败，执行状态可能未知，请检查后再操作: %w", err))
		}
		return
	}
	if isErr {
		a.log("error", fmt.Sprintf("工具 %s 返回错误：%s", display, clipText(out, 300)))
		a.finishIntentFor(ctx, display, argText, clipText(out, 500), fmt.Errorf("工具 %s 返回错误", display))
		return
	}
	a.logFor(ctx, "tool", fmt.Sprintf("%s 执行完成：%s", display, clipText(out, 400)))
	a.finishIntentFor(ctx, display, argText, clipText(out, 500), nil)
	if verdict := a.verifyToolEffect(ctx, mgr, b, b.contract, args); verdict.Message != "" {
		a.logFor(ctx, "tool", verdict.Message)
		switch verdict.Status {
		case verifyFailed:
			a.requestSpokenAnswer(ctx, "操作未生效：系统回读验证失败，请人工检查。")
			return
		case verifyUnknown:
			a.requestSpokenAnswer(ctx, "执行状态未确认：系统回读验证未成功，请人工检查。")
			return
		}
	}
	a.requestSpokenAnswer(ctx, "工具调用完成。")
}

func (a *App) finishIntent(tool, args, result string, err error) {
	a.finishIntentFor(context.Background(), tool, args, result, err)
}

func (a *App) finishIntentFor(ctx context.Context, tool, args, result string, err error) {
	errText := ""
	if err != nil {
		errText = err.Error()
	}
	a.mu.Lock()
	if err != nil && strings.Contains(errText, "达到步骤上限") && a.intent.Phase != "" {
		err = fmt.Errorf("%w（最后阶段：%s）", err, a.intent.Phase)
		errText = err.Error()
	}
	a.intent.Busy = false
	a.intent.Phase = ""
	a.intent.LastTool = tool
	a.intent.LastArgs = args
	a.intent.LastResult = result
	a.intent.LastError = errText
	a.intent.LastAt = time.Now().Format("15:04:05")
	a.intentLastAt = time.Now()
	a.mu.Unlock()
	if err != nil {
		a.logFor(ctx, "error", err.Error())
		a.requestSpokenAnswer(ctx, spokenProcessingError(err))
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
	return a.TestLLMConfig(ctx, cfg)
}

func (a *App) TestLLMConfig(ctx context.Context, cfg Config) (string, error) {
	cfg.LLMURL = strings.TrimSpace(cfg.LLMURL)
	cfg.LLMModel = strings.TrimSpace(cfg.LLMModel)
	cfg.LLMAPIKey = strings.TrimSpace(cfg.LLMAPIKey)
	if err := validateHTTPURL(cfg.LLMURL); err != nil {
		return "", fmt.Errorf("LLM 地址无效: %w", err)
	}
	if cfg.LLMModel == "" {
		return "", fmt.Errorf("模型名称不能为空")
	}
	if cfg.LLMTimeoutMS < 1000 || cfg.LLMTimeoutMS > 120000 {
		return "", fmt.Errorf("模型连接超时需在 1～120 秒之间")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(cfg.LLMTimeoutMS)*time.Millisecond)
	defer cancel()
	client := newLLMClient(cfg)
	start := time.Now()
	reply, err := client.nativeChat(ctx, []nativeMessage{
		{Role: "system", Content: "只输出 <speak>连接成功</speak>，不要调用工具。"},
		{Role: "user", Content: "测试连接"},
	}, nil)
	if err == nil {
		if len(reply.ToolCalls) != 0 {
			err = fmt.Errorf("模型测试时意外调用了工具")
		} else {
			_, err = parseSpokenResponse(reply.Content, false, false)
		}
	}
	if err != nil {
		a.log("error", "模型连接测试失败: "+err.Error())
		return "", err
	}
	msg := fmt.Sprintf("模型连接成功：聊天补全接口接受工具定义并返回有效 XML，模型 %s，耗时 %d ms", cfg.LLMModel, time.Since(start).Milliseconds())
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
	a.logRemoteSkills(mgr, cfg)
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
