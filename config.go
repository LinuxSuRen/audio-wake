package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/mozillazg/go-pinyin"
)

const (
	defaultModelMirror      = "https://files.m.daocloud.io/"
	legacyKwsDir            = "models/sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20"
	legacyAsrDir            = "models/paraformer-zh-small"
	legacyTTSDir            = "models/vits-melo-tts-zh_en"
	defaultKeywordsFile     = "keywords.txt"
	defaultPromptFile       = "assets/received.s16"
	defaultWakeWord         = "小派"
	defaultWaitMS           = 8000
	defaultSilenceMS        = 1000
	defaultMaxSpeechMS      = 10000
	defaultVoiceThreshold   = 0.008
	defaultKeywordThreshold = 0.25

	defaultLLMURL       = "http://127.0.0.1:8080"
	defaultLLMModel     = "qwen2.5-0.5b"
	defaultLLMTimeoutMS = 30000
	defaultLLMMaxTools  = 12
	legacySpeakerModel  = "models/3dspeaker_speech_campplus_sv_zh-cn_16k-common.onnx"

	defaultTTSCacheMinHits        = 2
	defaultTTSCacheWindowMin      = 30
	defaultTTSCacheTTLHours       = 72
	defaultTTSCacheHitExtendHours = 12
	defaultTTSCacheMaxTTLHours    = 720

	defaultCommandTimeoutMS = 10000
	maxCommandTimeoutMS     = 120000

	intentModeOff    = "off"
	intentModeRules  = "rules"
	intentModeLLM    = "llm"
	intentModeHybrid = "hybrid"

	defaultIntentMode = intentModeOff
	ttsEngineAuto     = "auto"
	ttsEngineOnline   = "online"
	ttsEngineSherpa   = "sherpa"
	ttsEngineEspeak   = "espeak-ng"
)

// MCPServerConfig 描述一个 MCP 服务器：stdio 用 command/args，HTTP 用 url 和可选 headers。
type MCPServerConfig struct {
	Name     string            `json:"name"`
	Type     string            `json:"type,omitempty"`
	Command  string            `json:"command,omitempty"`
	Args     []string          `json:"args,omitempty"`
	Env      []string          `json:"env,omitempty"` // KEY=VALUE
	Dir      string            `json:"dir,omitempty"`
	URL      string            `json:"url,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
	Disabled bool              `json:"disabled,omitempty"`
}

// IntentRule 是规则解析器的一条意图规则。
// 任一 keyword 命中即视为匹配；tool 和 command 只能填一个。
// args 供 MCP 工具使用，commandArgs 供本地命令使用，字符串值都支持占位符。
type IntentRule struct {
	Name        string         `json:"name,omitempty"`
	Keywords    []string       `json:"keywords"`
	Tool        string         `json:"tool,omitempty"`
	Args        map[string]any `json:"args,omitempty"`
	Command     string         `json:"command,omitempty"`
	CommandArgs []string       `json:"commandArgs,omitempty"`
	Dir         string         `json:"dir,omitempty"`
	TimeoutMS   int            `json:"timeoutMs,omitempty"`
	Disabled    bool           `json:"disabled,omitempty"`
}

// Config 是界面可编辑、并持久化到 settings.json 的全部设置。
type Config struct {
	ModelsDir              string  `json:"modelsDir"`
	ModelMirror            string  `json:"modelMirror"`
	KwsDir                 string  `json:"kwsDir"`
	KeywordsFile           string  `json:"keywordsFile"`
	AsrDir                 string  `json:"asrDir"`
	TTSDir                 string  `json:"ttsDir"`
	TTSEngine              string  `json:"ttsEngine"`
	TTSOnlineURL           string  `json:"ttsOnlineUrl"`
	TTSOnlineModel         string  `json:"ttsOnlineModel"`
	TTSOnlineVoice         string  `json:"ttsOnlineVoice"`
	TTSOnlineAPIKey        string  `json:"ttsOnlineApiKey"`
	TTSCacheEnabled        bool    `json:"ttsCacheEnabled"`
	TTSCacheMinHits        int     `json:"ttsCacheMinHits"`
	TTSCacheWindowMin      int     `json:"ttsCacheWindowMin"`
	TTSCacheTTLHours       int     `json:"ttsCacheTTLHours"`
	TTSCacheHitExtendHours int     `json:"ttsCacheHitExtendHours"`
	TTSCacheMaxTTLHours    int     `json:"ttsCacheMaxTTLHours"`
	PromptFile             string  `json:"promptFile"`
	ReadyPrompt            bool    `json:"readyPrompt"`
	WakeWord               string  `json:"wakeWord"`
	WaitMS                 int     `json:"waitMs"`
	SilenceMS              int     `json:"silenceMs"`
	MaxSpeechMS            int     `json:"maxSpeechMs"`
	VoiceThreshold         float64 `json:"voiceThreshold"`
	KeywordsThreshold      float64 `json:"keywordsThreshold"`

	IntentMode  string       `json:"intentMode"`
	IntentRules []IntentRule `json:"intentRules"`

	LLMURL           string `json:"llmUrl"`
	LLMModel         string `json:"llmModel"`
	LLMAPIKey        string `json:"llmApiKey"`
	LLMTimeoutMS     int    `json:"llmTimeoutMs"`
	LLMMaxTools      int    `json:"llmMaxTools"`
	LLMMaxSteps      int    `json:"llmMaxSteps"`
	LLMContextTokens int    `json:"llmContextTokens"`
	MemoryEnabled    bool   `json:"memoryEnabled"`
	SpeakerEnabled   bool   `json:"speakerEnabled"`
	// ConfirmSamePerson requires a spoken confirmation before running a
	// non-read-only tool, and that confirmation must come from the speaker that
	// issued the request. Disabled by default; when off such tools run directly
	// without asking for confirmation.
	ConfirmSamePerson     bool    `json:"confirmSamePerson"`
	SpeakerModel          string  `json:"speakerModel"`
	SpeakerMatchThreshold float64 `json:"speakerMatchThreshold"`
	SpeakerNewThreshold   float64 `json:"speakerNewThreshold"`
	SpeakerMargin         float64 `json:"speakerMargin"`
	SpeakerMinSpeechMS    int     `json:"speakerMinSpeechMs"`

	MCPAutoRun bool              `json:"mcpAutoRun"`
	MCPServers []MCPServerConfig `json:"mcpServers"`

	SkillsEnabled   bool   `json:"skillsEnabled"`
	SkillsDir       string `json:"skillsDir"`
	SkillsMaxActive int    `json:"skillsMaxActive"`

	// LLMEnabled 只用于兼容旧版 settings.json，加载后会迁移到 IntentMode。
	LLMEnabled *bool `json:"llmEnabled,omitempty"`
}

// UnmarshalJSON accepts both the legacy mcpServers array and keyed server maps.
func (c *Config) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}

	serversJSON, hasServers := fields["mcpServers"]
	delete(fields, "mcpServers")

	type configWithoutMCP Config
	decoded := configWithoutMCP(*c)
	otherFields, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(otherFields, &decoded); err != nil {
		return err
	}
	*c = Config(decoded)

	if !hasServers {
		return nil
	}
	if string(serversJSON) == "null" {
		c.MCPServers = nil
		return nil
	}

	switch serversJSON[0] {
	case '[':
		return json.Unmarshal(serversJSON, &c.MCPServers)
	case '{':
		var servers map[string]json.RawMessage
		if err := json.Unmarshal(serversJSON, &servers); err != nil {
			return err
		}
		names := make([]string, 0, len(servers))
		for name := range servers {
			names = append(names, name)
		}
		sort.Strings(names)
		c.MCPServers = make([]MCPServerConfig, 0, len(names))
		for _, name := range names {
			var server MCPServerConfig
			if err := json.Unmarshal(servers[name], &server); err != nil {
				return fmt.Errorf("解析 MCP 服务器 %q 失败: %w", name, err)
			}
			if server.Name == "" {
				server.Name = name
			}
			c.MCPServers = append(c.MCPServers, server)
		}
		return nil
	default:
		return fmt.Errorf("mcpServers 需要是数组或对象")
	}
}

func defaultConfig() Config {
	return Config{
		ModelMirror:            defaultModelMirror,
		KwsDir:                 "",
		KeywordsFile:           defaultKeywordsFile,
		AsrDir:                 "",
		TTSDir:                 "",
		TTSEngine:              ttsEngineSherpa,
		TTSCacheEnabled:        true,
		TTSCacheMinHits:        defaultTTSCacheMinHits,
		TTSCacheWindowMin:      defaultTTSCacheWindowMin,
		TTSCacheTTLHours:       defaultTTSCacheTTLHours,
		TTSCacheHitExtendHours: defaultTTSCacheHitExtendHours,
		TTSCacheMaxTTLHours:    defaultTTSCacheMaxTTLHours,
		PromptFile:             defaultPromptFile,
		ReadyPrompt:            true,
		WakeWord:               defaultWakeWord,
		WaitMS:                 defaultWaitMS,
		SilenceMS:              defaultSilenceMS,
		MaxSpeechMS:            defaultMaxSpeechMS,
		VoiceThreshold:         defaultVoiceThreshold,
		KeywordsThreshold:      defaultKeywordThreshold,
		IntentMode:             defaultIntentMode,
		IntentRules:            []IntentRule{},
		LLMURL:                 defaultLLMURL,
		LLMModel:               defaultLLMModel,
		LLMTimeoutMS:           defaultLLMTimeoutMS,
		LLMMaxTools:            defaultLLMMaxTools,
		LLMMaxSteps:            60,
		LLMContextTokens:       8192,
		SpeakerEnabled:         true,
		ConfirmSamePerson:      false,
		SpeakerModel:           "",
		SpeakerMatchThreshold:  0.70,
		SpeakerNewThreshold:    0.40,
		SpeakerMargin:          0.10,
		SpeakerMinSpeechMS:     2000,
		MCPAutoRun:             true,
		MCPServers:             []MCPServerConfig{},
		SkillsDir:              defaultSkillsDir,
		SkillsMaxActive:        defaultSkillsMaxActive,
	}
}

func loadConfig(path string) (Config, error) {
	c := defaultConfig()
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return c, nil
		}
		return c, err
	}
	if err := json.Unmarshal(raw, &c); err != nil {
		return c, fmt.Errorf("解析 %s 失败: %w", path, err)
	}
	c.migrateLegacyModelPaths()
	c.normalize()
	return c, nil
}

func saveConfig(path string, c Config) error {
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (c *Config) normalize() {
	c.ModelsDir = strings.TrimSpace(c.ModelsDir)
	c.ModelMirror = strings.TrimSpace(c.ModelMirror)
	c.KwsDir = strings.TrimSpace(c.KwsDir)
	c.KeywordsFile = strings.TrimSpace(c.KeywordsFile)
	c.AsrDir = strings.TrimSpace(c.AsrDir)
	c.TTSDir = strings.TrimSpace(c.TTSDir)
	c.PromptFile = strings.TrimSpace(c.PromptFile)
	c.TTSEngine = strings.TrimSpace(c.TTSEngine)
	c.TTSOnlineURL = strings.TrimSpace(c.TTSOnlineURL)
	c.TTSOnlineModel = strings.TrimSpace(c.TTSOnlineModel)
	c.TTSOnlineVoice = strings.TrimSpace(c.TTSOnlineVoice)
	c.TTSOnlineAPIKey = strings.TrimSpace(c.TTSOnlineAPIKey)
	if c.TTSEngine == "" {
		c.TTSEngine = ttsEngineSherpa
	}
	c.WakeWord = strings.TrimSpace(c.WakeWord)
	c.IntentMode = strings.TrimSpace(c.IntentMode)
	c.LLMURL = strings.TrimSpace(c.LLMURL)
	c.LLMModel = strings.TrimSpace(c.LLMModel)
	c.LLMAPIKey = strings.TrimSpace(c.LLMAPIKey)
	c.SpeakerModel = strings.TrimSpace(c.SpeakerModel)
	c.SkillsDir = strings.TrimSpace(c.SkillsDir)

	// 旧版只有 llmEnabled 字段：开启时迁移到「规则优先，大模型兜底」，
	// 关闭或没有这个字段时保持关闭，避免新装用户无意中请求模型服务。
	if c.IntentMode == "" {
		c.IntentMode = defaultIntentMode
		if c.LLMEnabled != nil && *c.LLMEnabled {
			c.IntentMode = intentModeHybrid
		}
	}
	c.LLMEnabled = nil

	for i := range c.IntentRules {
		r := &c.IntentRules[i]
		r.Name = strings.TrimSpace(r.Name)
		r.Tool = strings.TrimSpace(r.Tool)
		r.Command = strings.TrimSpace(r.Command)
		r.Dir = strings.TrimSpace(r.Dir)
		for j := range r.Keywords {
			r.Keywords[j] = strings.TrimSpace(r.Keywords[j])
		}
		for j := range r.CommandArgs {
			r.CommandArgs[j] = strings.TrimSpace(r.CommandArgs[j])
		}
		if r.Command != "" && r.TimeoutMS <= 0 {
			r.TimeoutMS = defaultCommandTimeoutMS
		}
	}

	if c.KeywordsFile == "" {
		c.KeywordsFile = defaultKeywordsFile
	}
	if c.TTSCacheMinHits <= 0 {
		c.TTSCacheMinHits = defaultTTSCacheMinHits
	}
	if c.TTSCacheWindowMin <= 0 {
		c.TTSCacheWindowMin = defaultTTSCacheWindowMin
	}
	if c.TTSCacheTTLHours <= 0 {
		c.TTSCacheTTLHours = defaultTTSCacheTTLHours
	}
	if c.TTSCacheHitExtendHours < 0 {
		c.TTSCacheHitExtendHours = defaultTTSCacheHitExtendHours
	}
	if c.TTSCacheMaxTTLHours <= 0 {
		c.TTSCacheMaxTTLHours = defaultTTSCacheMaxTTLHours
	}
	if c.TTSCacheMaxTTLHours < c.TTSCacheTTLHours {
		c.TTSCacheMaxTTLHours = c.TTSCacheTTLHours
	}
	if c.PromptFile == "" {
		c.PromptFile = defaultPromptFile
	}
	if c.WakeWord == "" {
		c.WakeWord = defaultWakeWord
	}
	if c.WaitMS <= 0 {
		c.WaitMS = defaultWaitMS
	}
	if c.SilenceMS <= 0 {
		c.SilenceMS = defaultSilenceMS
	}
	if c.MaxSpeechMS <= 0 {
		c.MaxSpeechMS = defaultMaxSpeechMS
	}
	if c.VoiceThreshold <= 0 {
		c.VoiceThreshold = defaultVoiceThreshold
	}
	if c.KeywordsThreshold <= 0 {
		c.KeywordsThreshold = defaultKeywordThreshold
	}
	if c.LLMURL == "" {
		c.LLMURL = defaultLLMURL
	}
	if c.LLMModel == "" {
		c.LLMModel = defaultLLMModel
	}
	if c.LLMTimeoutMS <= 0 {
		c.LLMTimeoutMS = defaultLLMTimeoutMS
	}
	if c.LLMMaxTools <= 0 {
		c.LLMMaxTools = defaultLLMMaxTools
	}
	if c.LLMMaxSteps == 0 {
		c.LLMMaxSteps = 60
	}
	if c.LLMContextTokens == 0 {
		c.LLMContextTokens = 8192
	}
	if c.SpeakerMatchThreshold == 0 {
		c.SpeakerMatchThreshold = 0.70
	}
	if c.SpeakerNewThreshold == 0 {
		c.SpeakerNewThreshold = 0.40
	}
	if c.SpeakerMargin == 0 {
		c.SpeakerMargin = 0.10
	}
	if c.SpeakerMinSpeechMS == 0 {
		c.SpeakerMinSpeechMS = 2000
	}
	if c.SkillsDir == "" {
		c.SkillsDir = defaultSkillsDir
	}
	if c.SkillsMaxActive == 0 {
		c.SkillsMaxActive = defaultSkillsMaxActive
	}
	for i := range c.MCPServers {
		s := &c.MCPServers[i]
		s.Name = strings.TrimSpace(s.Name)
		s.Type = strings.TrimSpace(s.Type)
		s.Command = strings.TrimSpace(s.Command)
		s.URL = strings.TrimSpace(s.URL)
		s.Dir = strings.TrimSpace(s.Dir)
		for j := range s.Args {
			s.Args[j] = strings.TrimSpace(s.Args[j])
		}
		for j := range s.Env {
			s.Env[j] = strings.TrimSpace(s.Env[j])
		}
	}
}

func (c Config) validate() error {
	if c.LLMMaxSteps < 1 || c.LLMMaxSteps > 600 {
		return fmt.Errorf("对话步骤上限需在 1～600 之间")
	}
	if c.LLMContextTokens < 2048 || c.LLMContextTokens > 1048576 {
		return fmt.Errorf("模型上下文窗口需在 2048～1048576 tokens 之间")
	}
	if c.SpeakerMatchThreshold <= 0 || c.SpeakerMatchThreshold >= 1 ||
		c.SpeakerNewThreshold <= 0 || c.SpeakerNewThreshold >= c.SpeakerMatchThreshold ||
		c.SpeakerMargin <= 0 || c.SpeakerMargin >= 1 ||
		c.SpeakerMinSpeechMS < 1000 || c.SpeakerMinSpeechMS > 10000 {
		return fmt.Errorf("声纹阈值须满足 0 < 新人阈值 < 匹配阈值 < 1，分差须在 0～1 之间，有效语音需在 1～10 秒之间")
	}
	switch c.TTSEngine {
	case ttsEngineAuto, ttsEngineOnline, ttsEngineSherpa, ttsEngineEspeak:
	default:
		return fmt.Errorf("语音合成方式无效: %q", c.TTSEngine)
	}
	if c.TTSEngine == ttsEngineOnline || (c.TTSEngine == ttsEngineAuto &&
		(c.TTSOnlineURL != "" || c.TTSOnlineModel != "" || c.TTSOnlineVoice != "" || c.TTSOnlineAPIKey != "")) {
		if err := validateHTTPURL(c.TTSOnlineURL); err != nil {
			return fmt.Errorf("在线语音地址无效: %w", err)
		}
		u, _ := url.Parse(c.TTSOnlineURL)
		if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("在线语音地址不能包含用户信息、查询参数或片段；密钥请填写在 API Key 字段")
		}
		if c.TTSOnlineModel == "" || c.TTSOnlineVoice == "" {
			return fmt.Errorf("在线语音模型和音色不能为空")
		}
	}
	if c.TTSCacheMinHits < 1 || c.TTSCacheMinHits > 20 {
		return fmt.Errorf("语音缓存触发次数需在 1～20 次之间")
	}
	if c.TTSCacheWindowMin < 1 || c.TTSCacheWindowMin > 1440 {
		return fmt.Errorf("语音缓存统计窗口需在 1～1440 分钟之间")
	}
	if c.TTSCacheTTLHours < 1 || c.TTSCacheTTLHours > 8760 {
		return fmt.Errorf("语音缓存基础有效期需在 1～8760 小时之间")
	}
	if c.TTSCacheHitExtendHours < 0 || c.TTSCacheHitExtendHours > 8760 {
		return fmt.Errorf("语音缓存命中延长需在 0～8760 小时之间")
	}
	if c.TTSCacheMaxTTLHours < c.TTSCacheTTLHours || c.TTSCacheMaxTTLHours > 8760 {
		return fmt.Errorf("语音缓存最长有效期需不小于基础有效期，且不超过 8760 小时")
	}
	if c.WaitMS < 1000 || c.WaitMS > 60000 {
		return fmt.Errorf("等待开口时间需在 1～60 秒之间")
	}
	if c.SilenceMS < 200 || c.SilenceMS > 10000 {
		return fmt.Errorf("静音结束时间需在 0.2～10 秒之间")
	}
	if c.MaxSpeechMS < 1000 || c.MaxSpeechMS > 120000 {
		return fmt.Errorf("最长说话时间需在 1～120 秒之间")
	}
	if c.VoiceThreshold <= 0 || c.VoiceThreshold > 1 {
		return fmt.Errorf("人声阈值需在 0～1 之间")
	}
	if c.KeywordsThreshold <= 0 || c.KeywordsThreshold > 1 {
		return fmt.Errorf("唤醒阈值需在 0～1 之间")
	}
	if c.LLMTimeoutMS < 1000 || c.LLMTimeoutMS > 120000 {
		return fmt.Errorf("语义理解超时需在 1～120 秒之间")
	}
	if c.LLMMaxTools < 1 || c.LLMMaxTools > 64 {
		return fmt.Errorf("最多工具数需在 1～64 之间")
	}
	if c.ModelMirror != "" {
		if err := validateHTTPURL(c.ModelMirror); err != nil {
			return fmt.Errorf("模型下载代理无效: %w", err)
		}
		u, _ := url.Parse(c.ModelMirror)
		if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("模型下载代理不能包含用户信息、查询参数或片段")
		}
	}
	switch c.IntentMode {
	case intentModeOff, intentModeRules, intentModeLLM, intentModeHybrid:
	default:
		return fmt.Errorf("意图解析方式无效: %q", c.IntentMode)
	}
	if c.SkillsMaxActive < 1 || c.SkillsMaxActive > 3 {
		return fmt.Errorf("单轮最多加载的 Skill 数需在 1～3 之间")
	}
	if c.SkillsEnabled && !c.IntentUsesLLM() {
		return fmt.Errorf("启用 Skills 需要选择使用大模型的意图解析方式")
	}
	for i, r := range c.IntentRules {
		if r.Disabled {
			continue
		}
		if r.Tool == "" && r.Command == "" {
			return fmt.Errorf("第 %d 条意图规则需要 tool 或 command", i+1)
		}
		if r.Tool != "" && r.Command != "" {
			return fmt.Errorf("第 %d 条意图规则的 tool 和 command 只能填一个", i+1)
		}
		if r.Tool != "" && len(r.CommandArgs) > 0 {
			return fmt.Errorf("第 %d 条工具规则的参数请用 args 而不是 commandArgs", i+1)
		}
		hasKeyword := false
		for _, k := range r.Keywords {
			if strings.TrimSpace(k) != "" {
				hasKeyword = true
				break
			}
		}
		if !hasKeyword {
			return fmt.Errorf("第 %d 条意图规则缺少 keywords", i+1)
		}
		if r.Command != "" {
			if len(r.Args) > 0 {
				return fmt.Errorf("第 %d 条命令规则的参数请用 commandArgs", i+1)
			}
			if r.TimeoutMS < 0 || r.TimeoutMS > maxCommandTimeoutMS {
				return fmt.Errorf("第 %d 条命令超时需在 0～%d 毫秒之间", i+1, maxCommandTimeoutMS)
			}
		}
	}
	if c.IntentUsesLLM() {
		if err := validateHTTPURL(c.LLMURL); err != nil {
			return fmt.Errorf("LLM 地址无效: %w", err)
		}
	}

	seen := make(map[string]bool)
	for i, s := range c.MCPServers {
		if s.Disabled {
			continue
		}
		if s.Name == "" {
			return fmt.Errorf("第 %d 个 MCP 服务器缺少 name", i+1)
		}
		if s.Type != "" && s.Type != "http" && s.Type != "stdio" {
			return fmt.Errorf("MCP 服务器 %q 的 type 只支持 http 或 stdio", s.Name)
		}
		if seen[s.Name] {
			return fmt.Errorf("MCP 服务器名称重复: %s", s.Name)
		}
		seen[s.Name] = true
		if s.URL == "" && s.Command == "" {
			return fmt.Errorf("MCP 服务器 %q 需要填 command 或 url", s.Name)
		}
		if s.URL != "" && s.Command != "" {
			return fmt.Errorf("MCP 服务器 %q 的 command 和 url 只能填一个", s.Name)
		}
		if s.Type == "http" && s.URL == "" {
			return fmt.Errorf("MCP 服务器 %q 的 type 为 http 时需要填 url", s.Name)
		}
		if s.Type == "stdio" && s.Command == "" {
			return fmt.Errorf("MCP 服务器 %q 的 type 为 stdio 时需要填 command", s.Name)
		}
		if s.URL != "" {
			if err := validateHTTPURL(s.URL); err != nil {
				return fmt.Errorf("MCP 服务器 %q 的 url 无效: %w", s.Name, err)
			}
		}
		if len(s.Headers) > 0 && s.URL == "" {
			return fmt.Errorf("MCP 服务器 %q 的 headers 只能用于 HTTP 服务器", s.Name)
		}
		for key, value := range s.Headers {
			if !validHTTPHeaderName(key) || strings.ContainsAny(value, "\r\n") {
				return fmt.Errorf("MCP 服务器 %q 的 HTTP 请求头 %q 无效", s.Name, key)
			}
		}
		for _, kv := range s.Env {
			key, _, ok := strings.Cut(kv, "=")
			if !ok || strings.TrimSpace(key) == "" {
				return fmt.Errorf("MCP 服务器 %q 的环境变量 %q 需要写成 KEY=VALUE", s.Name, kv)
			}
		}
	}
	return nil
}

func validHTTPHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		default:
			return false
		}
	}
	return true
}

func validateHTTPURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("需要 http(s) 地址，例如 http://127.0.0.1:8080")
	}
	return nil
}

// IntentEnabled 表示是否启用意图解析（规则或大模型）。
func (c Config) IntentEnabled() bool { return c.IntentMode != intentModeOff }

// IntentUsesRules 表示当前模式是否先走关键词规则。
func (c Config) IntentUsesRules() bool {
	return c.IntentMode == intentModeRules || c.IntentMode == intentModeHybrid
}

// IntentUsesLLM 表示当前模式是否需要大模型参与。
func (c Config) IntentUsesLLM() bool {
	return c.IntentMode == intentModeLLM || c.IntentMode == intentModeHybrid
}

var pinyinInitials = []string{
	"zh", "ch", "sh",
	"b", "p", "m", "f", "d", "t", "n", "l",
	"g", "k", "h", "j", "q", "x", "r", "z", "c", "s", "y", "w",
}

func splitPinyin(py string) (initial, final string) {
	for _, ini := range pinyinInitials {
		if strings.HasPrefix(py, ini) {
			return ini, strings.TrimPrefix(py, ini)
		}
	}
	return "", py
}

// makeKeywordLine 把中文唤醒词转成 sherpa-onnx ppinyin 关键词行。
// 例如「小派」→ "x iǎo p ài @小派"。
func makeKeywordLine(word, tokensPath string) (string, error) {
	word = strings.TrimSpace(word)
	if word == "" {
		return "", fmt.Errorf("唤醒词不能为空")
	}
	for _, r := range word {
		if unicode.Is(unicode.Han, r) || unicode.IsSpace(r) {
			continue
		}
		return "", fmt.Errorf("目前只支持中文唤醒词，不支持字符 %q", string(r))
	}

	args := pinyin.NewArgs()
	args.Style = pinyin.Tone
	py := pinyin.Pinyin(word, args)
	if len(py) == 0 {
		return "", fmt.Errorf("无法把「%s」转换成拼音", word)
	}

	var tokens []string
	for _, item := range py {
		if len(item) == 0 || item[0] == "" {
			continue
		}
		initial, final := splitPinyin(item[0])
		if initial != "" {
			tokens = append(tokens, initial)
		}
		if final != "" {
			tokens = append(tokens, final)
		}
	}
	if len(tokens) == 0 {
		return "", fmt.Errorf("无法把「%s」转换成拼音", word)
	}

	if err := validatePinyinTokens(tokens, tokensPath); err != nil {
		return "", err
	}
	return strings.Join(tokens, " ") + " @" + word, nil
}

func validatePinyinTokens(tokens []string, tokensPath string) error {
	raw, err := os.ReadFile(tokensPath)
	if err != nil {
		return fmt.Errorf("读取 tokens.txt 失败: %w", err)
	}
	known := make(map[string]struct{})
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 {
			known[fields[0]] = struct{}{}
		}
	}
	for _, tok := range tokens {
		if _, ok := known[tok]; !ok {
			return fmt.Errorf("模型词表中没有拼音 token %q，换一个唤醒词试试", tok)
		}
	}
	return nil
}

func writeKeywordLine(path, line string) error {
	return writeKeywordFile(path, line+"\n")
}

func writeKeywordFile(path, content string) error {
	content = strings.TrimRight(content, "\r\n") + "\n"
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readKeywordFile(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.ReplaceAll(string(raw), "\r\n", "\n"))
}

func readKeywordLine(path string) string {
	lines := strings.Split(readKeywordFile(path), "\n")
	if len(lines) == 0 {
		return ""
	}
	return strings.TrimSpace(lines[len(lines)-1])
}

func extractWakeWord(content string) string {
	var found string
	for _, line := range strings.Split(content, "\n") {
		if i := strings.LastIndex(line, "@"); i >= 0 {
			if word := strings.TrimSpace(line[i+1:]); word != "" {
				found = word
			}
		}
	}
	return found
}
