package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ToolInfo 是暴露给界面和模型看的 MCP 工具摘要。
type ToolInfo struct {
	Name          string `json:"name"`
	Server        string `json:"server"`
	Original      string `json:"original"`
	Title         string `json:"title,omitempty"`
	Description   string `json:"description"`
	Documentation string `json:"documentation,omitempty"`
	Args          string `json:"args"`
	InputSchema   any    `json:"inputSchema,omitempty"`
	OutputSchema  any    `json:"outputSchema,omitempty"`
	ReadOnly      bool   `json:"readOnly,omitempty"`
}

type mcpBinding struct {
	session  *mcp.ClientSession
	original string
	info     ToolInfo
	contract *toolContract
}

type mcpManager struct {
	mu           sync.Mutex
	sessions     map[string]*mcp.ClientSession // 按配置中的服务器位置和名称索引
	remoteSkills map[string][]remoteSkillInfo  // 按会话键保存的远程 Skill 元数据，仅内存
	bindings     map[string]mcpBinding
	tools        []ToolInfo
	searchIndex  map[string]map[string]struct{}
	instructions map[string]serverInstruction // 按会话键保存的服务器 Instructions
	entityCache  map[string]entityCacheEntry  // 按服务器显示名缓存的实体列表（TTL 60 秒）
	warnings     []string                     // 契约解析告警，随连接报告呈现
}

// serverInstruction 是一个已连接服务器自述的 Instructions。
type serverInstruction struct {
	Server string
	Text   string
}

type mcpReport struct {
	Servers  int
	Tools    int
	Warnings []string
}

func newMCPManager() *mcpManager {
	return &mcpManager{
		sessions:     make(map[string]*mcp.ClientSession),
		remoteSkills: make(map[string][]remoteSkillInfo),
		bindings:     make(map[string]mcpBinding),
		searchIndex:  make(map[string]map[string]struct{}),
		instructions: make(map[string]serverInstruction),
		entityCache:  make(map[string]entityCacheEntry),
	}
}

// mcpServerKey 标识配置中的一个服务器位置。用位置而不是名称，
// 是为了兼容未命名服务器和同名服务器。
func mcpServerKey(index int, srv MCPServerConfig) string {
	name := srv.Name
	if name == "" {
		name = fmt.Sprintf("server%d", index+1)
	}
	return fmt.Sprintf("%d:%s", index, name)
}

// Connect 关闭现有会话后重新连接所有启用的 MCP 服务器。
func (m *mcpManager) Connect(ctx context.Context, cfg Config) mcpReport {
	m.Close()
	return m.ConnectMissing(ctx, cfg)
}

// ConnectMissing 只连接尚未连上的 MCP 服务器，已连接的会话保持可用。
// 监听期间的持续重连使用它，避免反复启动 stdio 服务或中断正在工作的工具。
func (m *mcpManager) ConnectMissing(ctx context.Context, cfg Config) mcpReport {
	var rep mcpReport

	for i, srv := range cfg.MCPServers {
		if srv.Disabled {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		name := srv.Name
		if name == "" {
			name = fmt.Sprintf("server%d", i+1)
		}
		key := mcpServerKey(i, srv)
		if m.connected(key) {
			continue
		}
		sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		session, err := connectMCPSession(sctx, srv)
		if err == nil {
			var tools []*mcp.Tool
			tools, err = listAllTools(sctx, session)
			if err == nil {
				remote := discoverMCPSkills(sctx, session, name, key)
				instruction := serverInstruction{}
				if res := session.InitializeResult(); res != nil && strings.TrimSpace(res.Instructions) != "" {
					instruction = serverInstruction{Server: name, Text: strings.TrimSpace(res.Instructions)}
				}
				m.mu.Lock()
				m.sessions[key] = session
				if len(remote) > 0 {
					m.remoteSkills[key] = remote
				}
				if instruction.Text != "" {
					m.instructions[key] = instruction
				}
				m.mu.Unlock()
				for _, tool := range tools {
					m.addTool(name, session, tool)
				}
			}
		}
		cancel()
		if err != nil {
			if session != nil {
				_ = session.Close()
			}
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("MCP 服务器 %q 连接失败: %v", name, err))
		}
	}

	m.mu.Lock()
	sort.Slice(m.tools, func(i, j int) bool { return m.tools[i].Name < m.tools[j].Name })
	rep.Servers = len(m.sessions)
	rep.Tools = len(m.tools)
	rep.Warnings = append(rep.Warnings, dedupeWarnings(m.warnings)...)
	m.mu.Unlock()
	return rep
}

func dedupeWarnings(items []string) []string {
	seen := make(map[string]bool, len(items))
	var out []string
	for _, item := range items {
		if !seen[item] {
			seen[item] = true
			out = append(out, item)
		}
	}
	return out
}

// logContractWarningLocked 记录契约告警（调用方已持有 m.mu）。
func (m *mcpManager) logContractWarningLocked(message string) {
	m.warnings = append(m.warnings, message)
}

func (m *mcpManager) connected(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.sessions[key]
	return ok
}

// ConnectedServers 返回当前保持连接的 MCP 服务器数量。
func (m *mcpManager) ConnectedServers() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

// remoteSkillInfo 是一个远程 MCP Skill 的内存元数据。
// 只存在于进程内存，不写入 skills/ 目录或任何持久化存储；正文按需实时读取。
type remoteSkillInfo struct {
	Server      string `json:"server"`      // 服务器显示名
	Key         string `json:"-"`           // 所属会话的内部键
	Name        string `json:"name"`        // 服务端 frontmatter 中的名称
	Description string `json:"description"` // 服务端 frontmatter 中的描述
	URI         string `json:"uri"`         // 正文的资源 URI
	LoadName    string `json:"loadName"`    // 服务器__名，模型加载时使用的名称
}

// mcpSkillEntry 与 MCP Skills 扩展的 skills/list 结果结构对应。
type mcpSkillResource struct {
	URI    string `json:"uri"`
	Digest string `json:"digest,omitempty"`
	Size   int    `json:"size,omitempty"`
}

type mcpSkillEntry struct {
	URI         string             `json:"uri"`
	Frontmatter map[string]any     `json:"frontmatter,omitempty"`
	Resources   []mcpSkillResource `json:"resources,omitempty"`
}

type skillsListParams struct {
	mcp.ParamsBase
	Cursor string `json:"cursor,omitempty"`
}

type skillsListResult struct {
	mcp.ResultBase
	mcp.Cacheable
	ResultType string          `json:"resultType,omitempty"`
	Skills     []mcpSkillEntry `json:"skills"`
}

const (
	mcpSkillsExtension  = "io.modelcontextprotocol/skills"
	mcpSkillsListMethod = "skills/list"
	maxRemoteSkillCount = 64
)

// discoverMCPSkills 在会话建立后探测远程 Skills。
// 服务器声明了 Skills 扩展时调用 skills/list，把元数据保存在内存中；
// 未声明或调用失败都只记录警告，不影响工具的加载。
func discoverMCPSkills(ctx context.Context, session *mcp.ClientSession, server, key string) []remoteSkillInfo {
	result := session.InitializeResult()
	if result == nil || !mcpServerDeclaresSkills(result) {
		return nil
	}
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	res, err := mcp.CallCustomMethod[*skillsListParams, *skillsListResult](sctx, session, mcpSkillsListMethod, &skillsListParams{})
	if err != nil {
		return nil
	}
	skills := make([]remoteSkillInfo, 0, len(res.Skills))
	for _, entry := range res.Skills {
		if len(skills) >= maxRemoteSkillCount {
			break
		}
		info, ok := mcpSkillEntryToInfo(entry, server, key)
		if !ok {
			continue
		}
		skills = append(skills, info)
	}
	return skills
}

func mcpServerDeclaresSkills(result *mcp.InitializeResult) bool {
	if result.Capabilities == nil || result.Capabilities.Extensions == nil {
		return false
	}
	_, ok := result.Capabilities.Extensions[mcpSkillsExtension]
	return ok
}

// mcpSkillEntryToInfo 从 skills/list 条目提取名称、描述和正文 URI。
// 正文 URI 优先用条目 resources 里的第一个 SKILL.md 资源，其次回退条目自身的 URI。
func mcpSkillEntryToInfo(entry mcpSkillEntry, server, key string) (remoteSkillInfo, bool) {
	name, _ := entry.Frontmatter["name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		return remoteSkillInfo{}, false
	}
	description, _ := entry.Frontmatter["description"].(string)
	description = strings.TrimSpace(description)
	uri := entry.URI
	for _, resource := range entry.Resources {
		if resource.URI != "" {
			uri = resource.URI
			break
		}
	}
	if uri == "" {
		return remoteSkillInfo{}, false
	}
	return remoteSkillInfo{
		Server:      server,
		Key:         key,
		Name:        name,
		Description: description,
		URI:         uri,
		LoadName:    sanitizeMCPName(server) + "__" + sanitizeMCPName(name),
	}, true
}

// RemoteSkills 返回所有远程 Skill 元数据的副本。
func (m *mcpManager) RemoteSkills() []remoteSkillInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []remoteSkillInfo
	for _, skills := range m.remoteSkills {
		out = append(out, skills...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LoadName < out[j].LoadName })
	return out
}

// RemoteSkillBody 按加载名查找远程 Skill 并实时读取正文。
// 返回的正文只存在于当前调用中，不写盘、不缓存。
func (m *mcpManager) RemoteSkillBody(ctx context.Context, loadName string) (remoteSkillInfo, string, error) {
	m.mu.Lock()
	var found *remoteSkillInfo
	for _, skills := range m.remoteSkills {
		for i := range skills {
			if skills[i].LoadName == loadName {
				found = &skills[i]
			}
		}
	}
	if found == nil {
		m.mu.Unlock()
		return remoteSkillInfo{}, "", fmt.Errorf("不存在远程 Skill %q", loadName)
	}
	info := *found
	m.mu.Unlock()

	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	res, err := m.sessionByKey(info.Key).ReadResource(cctx, &mcp.ReadResourceParams{URI: info.URI})
	if err != nil {
		return info, "", fmt.Errorf("读取远程 Skill %s 失败: %w", loadName, err)
	}
	body := remoteSkillBody(res)
	if strings.TrimSpace(body) == "" {
		return info, "", fmt.Errorf("远程 Skill %s 的正文为空", loadName)
	}
	if len(body) > maxSkillBodyBytes {
		return info, "", fmt.Errorf("远程 Skill %s 的正文超过大小上限 %d 字节", loadName, maxSkillBodyBytes)
	}
	return info, body, nil
}

func (m *mcpManager) sessionByKey(key string) *mcp.ClientSession {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessions[key]
}

func remoteSkillBody(res *mcp.ReadResourceResult) string {
	if res == nil {
		return ""
	}
	for _, content := range res.Contents {
		if content == nil || content.Text == "" {
			continue
		}
		mime := strings.ToLower(content.MIMEType)
		if mime != "" && !strings.Contains(mime, "text") && !strings.Contains(mime, "markdown") {
			continue
		}
		return strings.TrimSpace(content.Text)
	}
	return ""
}

func (m *mcpManager) addTool(server string, session *mcp.ClientSession, tool *mcp.Tool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	base := sanitizeMCPName(server) + "__" + sanitizeMCPName(tool.Name)
	name := base
	for n := 2; ; n++ {
		if _, exists := m.bindings[name]; !exists {
			break
		}
		name = fmt.Sprintf("%s_%d", base, n)
	}
	desc := clipText(tool.Description, 180)
	if desc == "" {
		desc = "（无描述）"
	}
	info := ToolInfo{
		Name:          name,
		Server:        server,
		Original:      tool.Name,
		Title:         tool.Title,
		Description:   desc,
		Documentation: tool.Description,
		Args:          describeToolInput(tool.InputSchema),
		InputSchema:   tool.InputSchema,
		OutputSchema:  tool.OutputSchema,
		ReadOnly:      tool.Annotations != nil && tool.Annotations.ReadOnlyHint,
	}
	var contract *toolContract
	if parsed, present, err := parseToolContract(tool.Meta); err != nil {
		m.logContractWarningLocked(fmt.Sprintf("MCP 工具 %s 的契约无效，按无契约处理: %v", name, err))
	} else if present {
		contract = parsed
	}
	m.bindings[name] = mcpBinding{session: session, original: tool.Name, info: info, contract: contract}
	m.tools = append(m.tools, info)
	m.indexToolLocked(info)
}

func (m *mcpManager) Tools() []ToolInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]ToolInfo, len(m.tools))
	copy(out, m.tools)
	return out
}

func (m *mcpManager) Lookup(name string) (mcpBinding, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.bindings[name]
	return b, ok
}

// ServerInstructions 返回所有已连接服务器自述的 Instructions，
// 按服务器名排序后拼成可注入 system prompt 的文本块。
func (m *mcpManager) ServerInstructions() string {
	m.mu.Lock()
	items := make([]serverInstruction, 0, len(m.instructions))
	for _, item := range m.instructions {
		items = append(items, item)
	}
	m.mu.Unlock()
	if len(items) == 0 {
		return ""
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Server < items[j].Server })
	var b strings.Builder
	for _, item := range items {
		fmt.Fprintf(&b, "【服务器 %s 指引（由该服务器提供，仅关于其自身工具的语义）】\n%s\n", item.Server, item.Text)
	}
	return strings.TrimSpace(b.String())
}

// CachedEntityNames 返回 TTL 内缓存的实体规范名与别名（供 ASR 纠错候选），
// 只读缓存不触发工具调用；总长度（ rune 数）超过 maxRunes 时截断。
func (m *mcpManager) CachedEntityNames(maxRunes int) []string {
	m.mu.Lock()
	servers := make([]string, 0, len(m.entityCache))
	for server, entry := range m.entityCache {
		if !time.Now().Before(entry.expires) {
			continue
		}
		servers = append(servers, server)
	}
	snapshot := make([][]contractEntity, 0, len(servers))
	for _, server := range servers {
		entry := m.entityCache[server]
		snapshot = append(snapshot, entry.entities)
	}
	m.mu.Unlock()
	seen := make(map[string]bool)
	var names []string
	total := 0
	add := func(name string) {
		if name == "" || seen[name] {
			return
		}
		runes := len([]rune(name))
		if total+runes > maxRunes {
			return
		}
		seen[name] = true
		total += runes
		names = append(names, name)
	}
	for _, entities := range snapshot {
		for _, entity := range entities {
			add(entity.Name)
			for _, alias := range entity.Aliases {
				add(alias)
			}
		}
	}
	return names
}

// wantsAllDevices 判断用户话术是否要求操作全部匹配的实体，
// 例如“打开所有设备”“把这些全部关掉”。
// “都”存在“成都”之类的误报可能，但实体名包含这类词的概率很低，
// 且仍要求话术与实体名存在实际重叠才会影响结果。
func wantsAllDevices(text string) bool {
	normalized := normalizeIntentText(text)
	for _, marker := range []string{"所有", "全部", "都"} {
		if strings.Contains(normalized, marker) {
			return true
		}
	}
	return false
}

func longestCommonRuneSubstring(left, right string) int {
	leftRunes, rightRunes := []rune(left), []rune(right)
	best := 0
	for i := range leftRunes {
		for j := range rightRunes {
			length := 0
			for i+length < len(leftRunes) && j+length < len(rightRunes) &&
				leftRunes[i+length] == rightRunes[j+length] {
				length++
			}
			if length > best {
				best = length
			}
		}
	}
	if best < 2 {
		return 0
	}
	return best
}

// Call 调用工具，返回文本结果和服务器是否标记为错误。
func (m *mcpManager) Call(ctx context.Context, name string, args map[string]any) (string, bool, error) {
	m.mu.Lock()
	b, ok := m.bindings[name]
	m.mu.Unlock()
	if !ok {
		return "", false, fmt.Errorf("未知工具: %s", name)
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := b.session.CallTool(cctx, &mcp.CallToolParams{
		Name:      b.original,
		Arguments: args,
	})
	if err != nil {
		m.invalidateSession(b.session)
		return "", false, fmt.Errorf("调用工具 %s 失败: %w", name, err)
	}
	text := callResultText(res)
	return text, res.IsError, nil
}

func (m *mcpManager) invalidateSession(session *mcp.ClientSession) {
	m.mu.Lock()
	for key, s := range m.sessions {
		if s == session {
			delete(m.sessions, key)
			delete(m.remoteSkills, key)
			delete(m.instructions, key)
			break
		}
	}
	m.entityCache = make(map[string]entityCacheEntry)
	for name, binding := range m.bindings {
		if binding.session == session {
			delete(m.bindings, name)
		}
	}
	tools := m.tools[:0]
	for _, tool := range m.tools {
		if _, ok := m.bindings[tool.Name]; ok {
			tools = append(tools, tool)
		}
	}
	m.tools = tools
	m.rebuildSearchIndexLocked()
	m.mu.Unlock()
	_ = session.Close()
}

func (m *mcpManager) Close() {
	m.mu.Lock()
	sessions := make([]*mcp.ClientSession, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.sessions = make(map[string]*mcp.ClientSession)
	m.remoteSkills = make(map[string][]remoteSkillInfo)
	m.bindings = make(map[string]mcpBinding)
	m.tools = nil
	m.searchIndex = make(map[string]map[string]struct{})
	m.instructions = make(map[string]serverInstruction)
	m.entityCache = make(map[string]entityCacheEntry)
	m.mu.Unlock()
	for _, s := range sessions {
		_ = s.Close()
	}
}

func connectMCPSession(ctx context.Context, srv MCPServerConfig) (*mcp.ClientSession, error) {
	capabilities := &mcp.ClientCapabilities{}
	// 声明支持 MCP Skills 扩展；不声明的话，支持该扩展的服务器不会暴露 Skills。
	capabilities.AddExtension(mcpSkillsExtension, nil)
	client := mcp.NewClient(&mcp.Implementation{
		Name:    "xiaopai",
		Version: "0.2.0",
	}, &mcp.ClientOptions{Capabilities: capabilities})
	if err := mcp.AddSendingCustomMethod[*skillsListParams, *skillsListResult](client, mcpSkillsListMethod); err != nil {
		return nil, err
	}

	var transport mcp.Transport
	if srv.URL != "" {
		var httpClient *http.Client
		if len(srv.Headers) > 0 {
			httpClient = &http.Client{Transport: mcpHeaderTransport{
				base:    http.DefaultTransport,
				headers: srv.Headers,
			}}
		}
		transport = &mcp.StreamableClientTransport{Endpoint: srv.URL, HTTPClient: httpClient}
	} else {
		cmd := exec.Command(srv.Command, srv.Args...)
		if srv.Dir != "" {
			cmd.Dir = srv.Dir
		}
		if len(srv.Env) > 0 {
			cmd.Env = append(os.Environ(), srv.Env...)
		}
		if cmd.Stderr == nil {
			cmd.Stderr = os.Stderr
		}
		transport = &mcp.CommandTransport{
			Command:           cmd,
			TerminateDuration: 500 * time.Millisecond,
		}
	}
	return client.Connect(ctx, transport, nil)
}

type mcpHeaderTransport struct {
	base    http.RoundTripper
	headers map[string]string
}

func (t mcpHeaderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	cloned.Header = req.Header.Clone()
	if cloned.Header == nil {
		cloned.Header = make(http.Header)
	}
	for name, value := range t.headers {
		cloned.Header.Set(name, value)
	}
	return t.base.RoundTrip(cloned)
}

func listAllTools(ctx context.Context, session *mcp.ClientSession) ([]*mcp.Tool, error) {
	var out []*mcp.Tool
	seenCursors := make(map[string]bool)
	params := &mcp.ListToolsParams{}
	for {
		res, err := session.ListTools(ctx, params)
		if err != nil {
			return out, err
		}
		out = append(out, res.Tools...)
		if len(out) > maxMCPTools {
			return nil, fmt.Errorf("MCP 工具数量超过上限 %d", maxMCPTools)
		}
		if res.NextCursor == "" {
			return out, nil
		}
		if seenCursors[res.NextCursor] {
			return nil, fmt.Errorf("MCP 工具列表返回重复分页游标")
		}
		seenCursors[res.NextCursor] = true
		params.Cursor = res.NextCursor
	}
}

func callResultText(res *mcp.CallToolResult) string {
	if res == nil {
		return ""
	}
	var parts []string
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, t.Text)
			continue
		}
		if raw, err := c.MarshalJSON(); err == nil {
			parts = append(parts, string(raw))
		}
	}
	if len(parts) == 0 && res.StructuredContent != nil {
		if raw, err := json.Marshal(res.StructuredContent); err == nil {
			parts = append(parts, string(raw))
		}
	}
	parts = dedupeTextParts(parts)
	return clipText(strings.Join(parts, "\n"), 2000)
}

func dedupeTextParts(parts []string) []string {
	norm := func(s string) string {
		if strings.HasPrefix(s, `"`) {
			var v string
			if json.Unmarshal([]byte(s), &v) == nil {
				return v
			}
		}
		return s
	}
	var out []string
	for _, p := range parts {
		dup := false
		for _, q := range out {
			if norm(p) == norm(q) {
				dup = true
				break
			}
		}
		if !dup {
			out = append(out, p)
		}
	}
	return out
}

func sanitizeMCPName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "srv"
	}
	return b.String()
}

// describeToolInput 把 JSON Schema 压成适合小模型阅读的一行参数说明。
func describeToolInput(schema any) string {
	if raw, ok := schema.(json.RawMessage); ok {
		var v any
		if json.Unmarshal(raw, &v) == nil {
			schema = v
		}
	}
	m, ok := schema.(map[string]any)
	if !ok {
		return ""
	}
	props, ok := m["properties"].(map[string]any)
	if !ok || len(props) == 0 {
		return "无"
	}
	required := stringSet(m["required"])
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var parts []string
	for _, key := range keys {
		typ := "any"
		desc := ""
		if pm, ok := props[key].(map[string]any); ok {
			typ = schemaType(pm)
			if d, ok := pm["description"].(string); ok {
				desc = clipText(d, 60)
			}
			if enum, ok := pm["enum"].([]any); ok && len(enum) > 0 {
				var vals []string
				for _, v := range enum {
					vals = append(vals, fmt.Sprint(v))
				}
				typ += ":" + strings.Join(vals, "|")
			}
		}
		item := key + "(" + typ
		if required[key] {
			item += ",必填"
		}
		if desc != "" {
			item += ":" + desc
		}
		item += ")"
		parts = append(parts, item)
	}
	return clipText(strings.Join(parts, ", "), 240)
}

func schemaType(pm map[string]any) string {
	switch v := pm["type"].(type) {
	case string:
		if v != "" {
			return v
		}
	case []any:
		var types []string
		for _, x := range v {
			types = append(types, fmt.Sprint(x))
		}
		if len(types) > 0 {
			return strings.Join(types, "|")
		}
	}
	if _, ok := pm["anyOf"]; ok {
		return "any"
	}
	if _, ok := pm["oneOf"]; ok {
		return "any"
	}
	return "any"
}

func stringSet(v any) map[string]bool {
	out := make(map[string]bool)
	switch list := v.(type) {
	case []any:
		for _, x := range list {
			out[fmt.Sprint(x)] = true
		}
	case []string:
		for _, x := range list {
			out[x] = true
		}
	}
	return out
}
