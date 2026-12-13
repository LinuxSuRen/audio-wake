package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gordonklaus/portaudio"
)

type LogEntry struct {
	ID          int64  `json:"id"`
	Time        string `json:"time"`
	Kind        string `json:"kind"`
	Text        string `json:"text"`
	SpeakerID   string `json:"speakerId,omitempty"`
	SpeakerName string `json:"speakerName,omitempty"`
}

const maskedTTSAPIKey = "********"

// State 是前端通过 /api/state 和 SSE 拿到的完整界面状态。
type State struct {
	Running      bool         `json:"running"`
	Testing      bool         `json:"testing"`
	Status       string       `json:"status"`
	Config       Config       `json:"config"`
	Logs         []LogEntry   `json:"logs"`
	Conversation []LogEntry   `json:"conversation"`
	Keywords     string       `json:"keywords"`
	KeywordRaw   string       `json:"keywordRaw"`
	StatusTip    string       `json:"statusTip"`
	Intent       IntentStatus `json:"intent"`
}

type App struct {
	mu           sync.Mutex
	cfg          Config
	cfgPath      string
	status       string
	running      bool
	testing      bool
	cancel       context.CancelFunc
	done         chan struct{}
	logs         []LogEntry
	conversation []LogEntry
	nextLog      int64
	subs         map[chan []byte]struct{}
	quit         chan struct{}
	keywords     string
	keywordRaw   string

	intent       IntentStatus
	intentCh     chan intentRequest
	intentDone   chan struct{}
	intentCancel context.CancelFunc
	voicePrompts chan spokenMessage
	intentLastAt time.Time
	memory       *memoryStore
	activeMCP    *mcpManager  // 当前意图 worker 的 MCP 管理器，供 ASR 纠错读取实体缓存
	trace        *traceWriter // 结构化 JSONL 日志，供导出与问题分析

	skillsMu sync.RWMutex
	skills   skillsCatalog
}

func newApp(cfg Config, cfgPath string) *App {
	return &App{
		cfg:        cfg,
		cfgPath:    cfgPath,
		status:     "idle",
		subs:       make(map[chan []byte]struct{}),
		quit:       make(chan struct{}),
		keywords:   readKeywordLine(cfg.KeywordsFile),
		keywordRaw: readKeywordFile(cfg.KeywordsFile),
		intent:     IntentStatus{Tools: []ToolInfo{}},
		memory:     newMemoryStore(cfgPath),
		skills:     scanSkills(cfg.SkillsDir),
	}
}

func (a *App) Quit() <-chan struct{} { return a.quit }

func (a *App) Start() error {
	a.mu.Lock()
	if a.running {
		a.mu.Unlock()
		return errors.New("已经在监听中")
	}
	if a.testing {
		a.mu.Unlock()
		return errors.New("正在播放提示音，请稍后再试")
	}
	cfg := a.cfg
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	a.running = true
	a.status = "loading"
	a.cancel = cancel
	a.done = done
	a.intent.Busy = false
	a.intent.Phase = ""
	a.intent.Source = ""
	a.intent.Rule = ""
	a.intent.LastError = ""
	a.intent.Tools = []ToolInfo{}
	a.intentLastAt = time.Time{}

	var (
		intentCtx  context.Context
		intentJobs chan intentRequest
		intentDone chan struct{}
	)
	if cfg.IntentEnabled() {
		var intentCancel context.CancelFunc
		intentCtx, intentCancel = context.WithCancel(context.Background())
		intentJobs = make(chan intentRequest, 1)
		intentDone = make(chan struct{})
		a.intentCancel = intentCancel
		a.intentCh = intentJobs
		a.intentDone = intentDone
		a.voicePrompts = make(chan spokenMessage, 8)
	}
	a.addLogLocked("info", "正在启动…")
	a.mu.Unlock()
	a.broadcast()
	tracePath := a.initTraceLog()
	a.log("info", "结构化日志文件："+tracePath)
	a.reloadSkills()
	if cfg.IntentEnabled() {
		go a.runIntentWorker(intentCtx, cfg, intentJobs, intentDone)
	}

	go func() {
		err := runEngine(ctx, cfg, a)

		a.mu.Lock()
		a.running = false
		a.cancel = nil
		a.done = nil
		intentCancel := a.intentCancel
		a.intentCancel = nil
		a.intentCh = nil
		a.intentDone = nil
		a.voicePrompts = nil
		switch {
		case err != nil && ctx.Err() == nil:
			a.status = "error"
			a.addLogLocked("error", err.Error())
			log.Printf("监听失败: %v", err)
		default:
			a.status = "idle"
			a.addLogLocked("info", "已停止监听")
		}
		a.mu.Unlock()
		if intentCancel != nil {
			intentCancel()
		}
		a.closeTraceLog()
		close(done)
		a.broadcast()
	}()
	return nil
}

func (a *App) Stop() {
	a.mu.Lock()
	if !a.running || a.cancel == nil {
		a.mu.Unlock()
		return
	}
	cancel, done := a.cancel, a.done
	intentCancel, intentDone := a.intentCancel, a.intentDone
	a.intentCancel = nil
	a.intentCh = nil
	a.intentDone = nil
	a.voicePrompts = nil
	a.status = "stopping"
	a.mu.Unlock()
	a.broadcast()

	if intentCancel != nil {
		intentCancel()
	}
	cancel()
	<-done
	if intentDone != nil {
		select {
		case <-intentDone:
		case <-time.After(3 * time.Second):
		}
	}
	a.mu.Lock()
	a.intent.Busy = false
	a.intent.Phase = ""
	a.mu.Unlock()
	a.broadcast()
}

func (a *App) UpdateConfig(c Config) error {
	c.normalize()
	a.mu.Lock()
	if a.running || a.testing {
		a.mu.Unlock()
		return errors.New("请先停止监听后再修改设置")
	}
	if c.TTSOnlineAPIKey == maskedTTSAPIKey {
		c.TTSOnlineAPIKey = a.cfg.TTSOnlineAPIKey
	}
	if err := c.validate(); err != nil {
		a.mu.Unlock()
		return err
	}
	err := saveConfig(a.cfgPath, c)
	if err == nil {
		a.cfg = c
		a.keywords = readKeywordLine(c.KeywordsFile)
		a.keywordRaw = readKeywordFile(c.KeywordsFile)
	}
	a.mu.Unlock()
	if err != nil {
		return fmt.Errorf("保存设置失败: %w", err)
	}
	a.reloadSkills()
	a.broadcast()
	return nil
}

func (a *App) UpdateMCPConfig(servers []MCPServerConfig, autoRun bool) error {
	a.mu.Lock()
	c := a.cfg
	c.MCPServers = append([]MCPServerConfig(nil), servers...)
	c.MCPAutoRun = autoRun
	c.normalize()
	if err := c.validate(); err != nil {
		a.mu.Unlock()
		return err
	}
	if err := saveConfig(a.cfgPath, c); err != nil {
		a.mu.Unlock()
		return fmt.Errorf("保存 MCP 配置失败: %w", err)
	}
	a.cfg = c
	a.mu.Unlock()
	a.broadcast()
	return nil
}

func (a *App) GenerateKeyword(word string) (string, error) {
	word = strings.TrimSpace(word)
	if word == "" {
		return "", errors.New("唤醒词不能为空")
	}

	a.mu.Lock()
	if a.running || a.testing {
		a.mu.Unlock()
		return "", errors.New("请先停止监听后再修改唤醒词")
	}
	cfg := a.cfg
	line, err := makeKeywordLine(word, kwsTokensPath(cfg.kwsDirResolved()))
	if err != nil {
		a.mu.Unlock()
		return "", err
	}
	if err := writeKeywordLine(cfg.KeywordsFile, line); err != nil {
		a.mu.Unlock()
		return "", fmt.Errorf("写入关键词文件失败: %w", err)
	}
	cfg.WakeWord = word
	if err := saveConfig(a.cfgPath, cfg); err != nil {
		a.mu.Unlock()
		return "", fmt.Errorf("保存设置失败: %w", err)
	}
	a.cfg = cfg
	a.keywords = line
	a.keywordRaw = readKeywordFile(cfg.KeywordsFile)
	a.mu.Unlock()
	a.broadcast()
	return line, nil
}

func (a *App) SaveRawKeywords(content string) (string, error) {
	content = strings.TrimSpace(strings.ReplaceAll(content, "\r\n", "\n"))
	if content == "" {
		return "", errors.New("关键词内容不能为空")
	}
	if !strings.Contains(content, "@") {
		return "", errors.New("关键词每行末尾需要 @唤醒词，例如：x iǎo p ài @小派")
	}

	a.mu.Lock()
	if a.running || a.testing {
		a.mu.Unlock()
		return "", errors.New("请先停止监听后再修改关键词")
	}
	cfg := a.cfg
	if err := writeKeywordFile(cfg.KeywordsFile, content); err != nil {
		a.mu.Unlock()
		return "", fmt.Errorf("写入关键词文件失败: %w", err)
	}
	if wake := extractWakeWord(content); wake != "" {
		cfg.WakeWord = wake
		if err := saveConfig(a.cfgPath, cfg); err != nil {
			a.mu.Unlock()
			return "", fmt.Errorf("保存设置失败: %w", err)
		}
	}
	a.cfg = cfg
	a.keywordRaw = content
	a.keywords = readKeywordLine(cfg.KeywordsFile)
	a.mu.Unlock()
	a.broadcast()
	return a.keywords, nil
}

func (a *App) TestPrompt() error {
	a.mu.Lock()
	if a.running {
		a.mu.Unlock()
		return errors.New("监听中不能试听提示音")
	}
	if a.testing {
		a.mu.Unlock()
		return errors.New("正在播放提示音")
	}
	a.testing = true
	cfg := a.cfg
	a.mu.Unlock()
	a.broadcast()

	defer func() {
		a.mu.Lock()
		a.testing = false
		a.mu.Unlock()
		a.broadcast()
	}()

	pcm, err := loadPrompt(cfg.PromptFile)
	if err != nil {
		return fmt.Errorf("读取提示音失败: %w", err)
	}
	if err := portaudio.Initialize(); err != nil {
		return fmt.Errorf("初始化 PortAudio 失败: %w", err)
	}
	defer portaudio.Terminate()
	return playPCM(pcm)
}

func (a *App) ClearLogs() {
	a.mu.Lock()
	a.logs = nil
	a.mu.Unlock()
	a.broadcast()
}

func (a *App) ClearConversation() {
	a.mu.Lock()
	a.conversation = nil
	a.mu.Unlock()
	a.broadcast()
}

func (a *App) setStatus(status string) {
	a.mu.Lock()
	if a.status == status {
		a.mu.Unlock()
		return
	}
	a.status = status
	a.mu.Unlock()
	a.broadcast()
}

func (a *App) log(kind, text string) {
	a.mu.Lock()
	a.addLogLocked(kind, text)
	a.mu.Unlock()
	a.traceWrite(traceEntry{Time: time.Now().Format(time.RFC3339Nano), Kind: kind, Text: text})
	a.broadcast()
}

func (a *App) addLogLocked(kind, text string) *LogEntry {
	a.nextLog++
	entry := LogEntry{
		ID:   a.nextLog,
		Time: time.Now().Format("15:04:05"),
		Kind: kind,
		Text: text,
	}
	target := &a.logs
	if kind == "speech" || kind == "assistant" {
		target = &a.conversation
	}
	*target = append(*target, entry)
	if len(*target) > 200 {
		*target = append([]LogEntry(nil), (*target)[len(*target)-200:]...)
	}
	return &(*target)[len(*target)-1]
}

func (a *App) stateLocked() State {
	logs := make([]LogEntry, len(a.logs))
	copy(logs, a.logs)
	conversation := make([]LogEntry, len(a.conversation))
	copy(conversation, a.conversation)
	tip := statusTips[a.status]
	intent := a.intent
	intent.Tools = append([]ToolInfo{}, a.intent.Tools...)
	cfg := a.cfg
	if cfg.TTSOnlineAPIKey != "" {
		cfg.TTSOnlineAPIKey = maskedTTSAPIKey
	}
	return State{
		Running:      a.running,
		Testing:      a.testing,
		Status:       a.status,
		Config:       cfg,
		Logs:         logs,
		Conversation: conversation,
		Keywords:     a.keywords,
		KeywordRaw:   a.keywordRaw,
		StatusTip:    tip,
		Intent:       intent,
	}
}

func (a *App) state() State {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stateLocked()
}

func (a *App) stateEventLocked() []byte {
	raw, _ := json.Marshal(map[string]any{
		"type":  "state",
		"state": a.stateLocked(),
	})
	return raw
}

func (a *App) broadcast() {
	a.mu.Lock()
	data := a.stateEventLocked()
	subs := make([]chan []byte, 0, len(a.subs))
	for ch := range a.subs {
		subs = append(subs, ch)
	}
	a.mu.Unlock()

	for _, ch := range subs {
		select {
		case ch <- data:
		default:
		}
	}
}

func (a *App) removeSub(ch chan []byte) {
	a.mu.Lock()
	delete(a.subs, ch)
	a.mu.Unlock()
}

var statusTips = map[string]string{
	"idle":        "点击「开始监听」，说「小派」唤醒。",
	"loading":     "正在加载唤醒和识别模型…",
	"listening":   "正在等待唤醒词。",
	"prompt":      "已唤醒，正在播放提示音。",
	"speaking":    "正在播放语音，请稍候。",
	"waiting":     "请说话，我在听。",
	"hearing":     "正在录音，停顿后自动识别。",
	"recognizing": "正在把刚才的话转成文字…",
	"stopping":    "正在停止监听…",
	"error":       "出错了，请查看记录或检查设置。",
}

func (a *App) routes(ui http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/state", a.handleState)
	mux.HandleFunc("/api/events", a.handleEvents)
	mux.HandleFunc("/api/start", a.handleStart)
	mux.HandleFunc("/api/stop", a.handleStop)
	mux.HandleFunc("/api/settings", a.handleSettings)
	mux.HandleFunc("/api/mcp/config", a.handleMCPConfig)
	mux.HandleFunc("/api/skills", a.handleSkills)
	mux.HandleFunc("/api/skills/refresh", a.handleSkillsRefresh)
	mux.HandleFunc("/api/keywords", a.handleKeywords)
	mux.HandleFunc("/api/keywords/raw", a.handleRawKeywords)
	mux.HandleFunc("/api/prompt", a.handlePrompt)
	mux.HandleFunc("/api/llm/test", a.handleLLMTest)
	mux.HandleFunc("/api/llm/models", a.handleLLMModels)
	mux.HandleFunc("/api/memory", a.handleMemory)
	mux.HandleFunc("/api/memory/clear", a.handleMemoryClear)
	mux.HandleFunc("/api/memory/history", a.handleMemoryHistory)
	mux.HandleFunc("/api/memory/edit", a.handleMemoryEdit)
	mux.HandleFunc("/api/speakers", a.handleSpeakers)
	mux.HandleFunc("/api/speakers/edit", a.handleSpeakerEdit)
	mux.HandleFunc("/api/mcp/refresh", a.handleMCPRefresh)
	mux.HandleFunc("/api/mcp/recommendations", a.handleMCPRecommendations)
	mux.HandleFunc("/api/logs/clear", a.handleClearLogs)
	mux.HandleFunc("/api/trace", a.handleTrace)
	mux.HandleFunc("/api/conversation/clear", a.handleClearConversation)
	mux.HandleFunc("/api/quit", a.handleQuit)
	mux.Handle("/", ui)
	return noCache(mux)
}

func noCache(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		next.ServeHTTP(w, r)
	})
}

func (a *App) handleState(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.state())
}

func (a *App) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch := make(chan []byte, 64)
	a.mu.Lock()
	a.subs[ch] = struct{}{}
	initial := a.stateEventLocked()
	a.mu.Unlock()
	defer a.removeSub(ch)

	fmt.Fprintf(w, "data: %s\n\n", initial)
	flusher.Flush()

	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case data := <-ch:
			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return
			}
			flusher.Flush()
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (a *App) handleStart(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	if err := a.Start(); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleStop(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	a.Stop()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleSettings(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	cfg := Config{
		ReadyPrompt:            true,
		TTSCacheEnabled:        true,
		TTSCacheHitExtendHours: defaultTTSCacheHitExtendHours,
	}
	if !decodeJSON(w, r, &cfg) {
		return
	}
	if err := a.UpdateConfig(cfg); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": a.state().Config})
}

func (a *App) handleMCPConfig(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	var body struct {
		MCPServers *[]MCPServerConfig `json:"mcpServers"`
		MCPAutoRun *bool              `json:"mcpAutoRun"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.MCPServers == nil || body.MCPAutoRun == nil {
		writeError(w, http.StatusBadRequest, errors.New("缺少 MCP 服务器或自动执行配置"))
		return
	}
	if err := a.UpdateMCPConfig(*body.MCPServers, *body.MCPAutoRun); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	cfg := a.state().Config
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "mcpServers": cfg.MCPServers, "mcpAutoRun": cfg.MCPAutoRun,
	})
}

func (a *App) handleSkills(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, errors.New("只支持 GET"))
		return
	}
	a.mu.Lock()
	cfg := a.cfg
	a.mu.Unlock()
	catalog := a.skillsSnapshot()
	writeJSON(w, http.StatusOK, skillsState{
		Enabled: cfg.SkillsEnabled, Dir: catalog.Dir, MaxActive: cfg.SkillsMaxActive,
		Skills: catalog.Skills, Errors: catalog.Errors,
	})
}

func (a *App) handleSkillsRefresh(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	a.mu.Lock()
	cfg := a.cfg
	a.mu.Unlock()
	catalog := a.reloadSkills()
	msg := fmt.Sprintf("Skills 已重新扫描：%d 个可用", len(catalog.Skills))
	if len(catalog.Errors) > 0 {
		msg += fmt.Sprintf("，%d 个无效，详情见列表", len(catalog.Errors))
	}
	if !cfg.SkillsEnabled {
		msg = "Skills 未启用；已重新扫描目录。"
	}
	writeJSON(w, http.StatusOK, skillsState{
		Enabled: cfg.SkillsEnabled, Dir: catalog.Dir, MaxActive: cfg.SkillsMaxActive,
		Skills: catalog.Skills, Errors: catalog.Errors, Message: msg,
	})
}

func (a *App) handleKeywords(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	var body struct {
		Word string `json:"word"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	line, err := a.GenerateKeyword(body.Word)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "line": line})
}

func (a *App) handleRawKeywords(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	var body struct {
		Content string `json:"content"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	line, err := a.SaveRawKeywords(body.Content)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "line": line})
}

func (a *App) handlePrompt(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	if err := a.TestPrompt(); err != nil {
		writeError(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleLLMTest(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	var body struct {
		LLMURL       *string `json:"llmUrl"`
		LLMModel     *string `json:"llmModel"`
		LLMAPIKey    *string `json:"llmApiKey"`
		LLMTimeoutMS *int    `json:"llmTimeoutMs"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	a.mu.Lock()
	cfg := a.cfg
	a.mu.Unlock()
	if body.LLMURL != nil {
		cfg.LLMURL = *body.LLMURL
	}
	if body.LLMModel != nil {
		cfg.LLMModel = *body.LLMModel
	}
	if body.LLMAPIKey != nil {
		cfg.LLMAPIKey = *body.LLMAPIKey
	}
	if body.LLMTimeoutMS != nil {
		cfg.LLMTimeoutMS = *body.LLMTimeoutMS
	}
	msg, err := a.TestLLMConfig(r.Context(), cfg)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg})
}

func (a *App) handleLLMModels(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	var body struct {
		LLMURL       string `json:"llmUrl"`
		LLMAPIKey    string `json:"llmApiKey"`
		LLMTimeoutMS int    `json:"llmTimeoutMs"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	body.LLMURL = strings.TrimSpace(body.LLMURL)
	if err := validateHTTPURL(body.LLMURL); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("LLM 地址无效: %w", err))
		return
	}
	if body.LLMTimeoutMS < 1000 || body.LLMTimeoutMS > 120000 {
		writeError(w, http.StatusBadRequest, errors.New("模型连接超时需在 1～120 秒之间"))
		return
	}
	cfg := Config{LLMURL: body.LLMURL, LLMAPIKey: body.LLMAPIKey, LLMTimeoutMS: body.LLMTimeoutMS}
	models, err := newLLMClient(cfg).models(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": models})
}

func (a *App) handleMemory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, errors.New("只支持 GET"))
		return
	}
	a.mu.Lock()
	store, err := a.selectedMemory(r.URL.Query().Get("speakerId"))
	a.mu.Unlock()
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	memory, err := store.load("")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	facts, err := store.allFacts()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"memory": memory.Memory, "turn": memory.Turn, "recent": memory.Recent, "version": memory.Version,
		"facts": facts,
	})
}

func (a *App) handleMemoryHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, errors.New("只支持 GET"))
		return
	}
	var before int64
	if raw := r.URL.Query().Get("before"); raw != "" {
		var err error
		before, err = strconv.ParseInt(raw, 10, 64)
		if err != nil || before <= 0 {
			writeError(w, http.StatusBadRequest, errors.New("历史游标无效"))
			return
		}
	}
	a.mu.Lock()
	store, err := a.selectedMemory(r.URL.Query().Get("speakerId"))
	a.mu.Unlock()
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	items, more, err := store.historyPage(before, 20)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "more": more})
}

func (a *App) handleMemoryEdit(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	var body struct {
		SpeakerID string  `json:"speakerId"`
		Version   string  `json:"version"`
		Memory    *string `json:"memory"`
		DeleteID  int64   `json:"deleteId"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.DeleteID < 0 || (body.Memory == nil && body.DeleteID == 0) {
		writeError(w, http.StatusBadRequest, errors.New("请选择要修改的记忆或历史"))
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running || a.testing {
		writeError(w, http.StatusConflict, errors.New("请先停止监听后再修改记忆"))
		return
	}
	store, err := a.selectedMemory(body.SpeakerID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	current, err := store.load("")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if body.Version != current.Version {
		writeError(w, http.StatusConflict, errors.New("记忆已变化，请刷新后重试"))
		return
	}
	if body.Memory != nil {
		current.Memory = strings.TrimSpace(*body.Memory)
		if err := validateMemory(current.Memory); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
	}
	if err := store.commit(current.Memory, memoryTurn{ID: current.Turn}, false, body.DeleteID, current.Version); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleMemoryClear(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	var body struct {
		SpeakerID string `json:"speakerId"`
		Memory    bool   `json:"memory"`
		History   bool   `json:"history"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if !body.Memory && !body.History {
		writeError(w, http.StatusBadRequest, errors.New("请选择要清除的内容"))
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running || a.testing {
		writeError(w, http.StatusConflict, errors.New("请先停止监听后再清除记忆"))
		return
	}
	store, err := a.selectedMemory(body.SpeakerID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	current, err := store.load("")
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	if body.Memory {
		current.Memory = emptyMemory
	}
	// 清空记忆时连同原子事实一起清除，历史按选项单独清理。
	if err := store.commitMemory(memoryUpdate{
		Memory: current.Memory, Turn: memoryTurn{ID: current.Turn},
		ClearHistory: body.History, ClearFacts: body.Memory,
	}, current.Version); err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleMCPRefresh(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	msg, err := a.TestMCP(r.Context())
	if err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": msg})
}

func (a *App) handleClearLogs(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	a.ClearLogs()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleTrace 导出结构化追踪日志（JSONL 事件流），供问题分析使用。
// GET /api/trace?limit=5000：返回 JSON 数组（旧→新，最多 limit 条）。
func (a *App) handleTrace(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, errors.New("只支持 GET"))
		return
	}
	limit := 5000
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	a.mu.Lock()
	trace := a.trace
	a.mu.Unlock()
	if trace == nil {
		writeJSON(w, http.StatusOK, []traceEntry{})
		return
	}
	writeJSON(w, http.StatusOK, traceRecent(trace.dir, limit))
}

func (a *App) handleClearConversation(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	a.ClearConversation()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (a *App) handleQuit(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	go func() {
		time.Sleep(150 * time.Millisecond)
		select {
		case a.quit <- struct{}{}:
		default:
		}
	}()
}

func requirePost(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, errors.New("只支持 POST"))
		return false
	}
	return true
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Errorf("请求格式错误: %w", err))
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]any{"error": err.Error()})
}
