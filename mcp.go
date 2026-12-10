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
}

type switchNameCheck struct {
	Checked    bool
	Matches    bool
	Ambiguous  bool
	Candidates []string
	// All 非空表示用户要求操作全部匹配设备（如“打开所有摄像头”），
	// 值为全部匹配的设备名；此时 Ambiguous 必须为 false。
	All    []string
	List   ToolInfo
	Result string
}

type switchDevice struct {
	Name  string
	Alias string
}

func (d switchDevice) argumentName() string {
	if d.Alias != "" {
		return d.Alias
	}
	return d.Name
}

type mcpManager struct {
	mu          sync.Mutex
	sessions    map[string]*mcp.ClientSession // 按配置中的服务器位置和名称索引
	bindings    map[string]mcpBinding
	tools       []ToolInfo
	searchIndex map[string]map[string]struct{}
}

type mcpReport struct {
	Servers  int
	Tools    int
	Warnings []string
}

func newMCPManager() *mcpManager {
	return &mcpManager{
		sessions:    make(map[string]*mcp.ClientSession),
		bindings:    make(map[string]mcpBinding),
		searchIndex: make(map[string]map[string]struct{}),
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
				m.mu.Lock()
				m.sessions[key] = session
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
	m.mu.Unlock()
	return rep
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
	m.bindings[name] = mcpBinding{session: session, original: tool.Name, info: info}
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

func (m *mcpManager) switchListTool(target mcpBinding) (mcpBinding, bool) {
	if !isSwitchNameTool(target.info.Original) {
		return mcpBinding{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, tool := range m.tools {
		if tool.Server == target.info.Server && tool.Original == "list_switches" {
			binding, ok := m.bindings[tool.Name]
			return binding, ok
		}
	}
	return mcpBinding{}, false
}

func isSwitchNameTool(name string) bool {
	return name == "set_switch" || name == "get_switch"
}

func (a *App) preflightSwitchName(ctx context.Context, mgr *mcpManager, target mcpBinding, args map[string]any, userText string) (switchNameCheck, error) {
	if !isSwitchNameTool(target.info.Original) {
		return switchNameCheck{}, nil
	}
	name, hasName := args["name"].(string)
	list, ok := mgr.switchListTool(target)
	if !ok {
		return switchNameCheck{}, fmt.Errorf("MCP 工具 %s 所属服务器未提供可用的 list_switches，无法验证设备名称，操作未执行", target.info.Name)
	}
	if !list.info.ReadOnly {
		return switchNameCheck{}, fmt.Errorf("MCP 工具 %s 未声明只读，无法安全查询开关列表", list.info.Name)
	}

	a.mu.Lock()
	a.intent.Phase = "calling"
	a.mu.Unlock()
	a.broadcast()
	a.logFor(ctx, "intent", fmt.Sprintf("查询 %s 验证开关名称", list.info.Name))
	result, isErr, err := mgr.Call(ctx, list.info.Name, map[string]any{})
	if err != nil {
		a.setIntentTools(mgr.Tools())
		return switchNameCheck{}, fmt.Errorf("查询开关列表失败: %w", err)
	}
	if isErr {
		return switchNameCheck{}, fmt.Errorf("查询开关列表失败: %s", clipText(result, 300))
	}
	a.logFor(ctx, "tool", fmt.Sprintf("%s 查询完成：%s", list.info.Name, clipText(result, 400)))
	check := switchNameCheck{
		Checked: true,
		Matches: (strings.TrimSpace(userText) == "" || confirmationResponse(userText) == 1) && switchNameInList(result, name),
		List:    list.info,
		Result:  result,
	}
	if !hasName || strings.TrimSpace(name) == "" {
		check.Matches = false
		return check, nil
	}
	matches := switchDevicesMatchingText(result, userText)
	if len(matches) == 0 && strings.TrimSpace(name) != "" {
		// 用户当前一句是确认语等原因导致原话匹配不到时，退回用模型提供的名称做一次模糊匹配。
		matches = switchDevicesMatchingText(result, name)
	}
	if len(matches) > 1 {
		if wantsAllDevices(userText) {
			// 用户要求操作所有匹配设备（“打开所有摄像头”）：
			// 模型给出精确名称时放行本次调用，由模型对每个设备分别调用一次；
			// 名称不精确时通过提示让模型逐台执行，不再强制二选一。
			check.Ambiguous = false
			check.All = switchDeviceNames(matches)
			check.Matches = switchNameInList(result, name)
			return check, nil
		}
		check.Matches = false
		check.Ambiguous = true
		check.Candidates = switchDeviceNames(matches)
		return check, nil
	}
	if len(matches) == 1 {
		listedName := matches[0].argumentName()
		if listedName != "" {
			args["name"] = listedName
			check.Matches = true
			a.logFor(ctx, "intent", fmt.Sprintf("根据开关列表将名称匹配为 %q", listedName))
		}
	}
	return check, nil
}

func switchNameInList(result, name string) bool {
	for _, listedName := range switchNamesInList(result) {
		if listedName == name {
			return true
		}
	}
	return false
}

func switchNameInText(result, text string) string {
	matches := switchDevicesMatchingText(result, text)
	if len(matches) == 1 {
		return matches[0].argumentName()
	}
	return ""
}

func switchNamesInList(result string) []string {
	var names []string
	seen := make(map[string]bool)
	for _, device := range switchDevicesInList(result) {
		for _, name := range []string{device.Name, device.Alias} {
			if name != "" && !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	return names
}

func switchDevicesInList(result string) []switchDevice {
	var data any
	if err := json.Unmarshal([]byte(result), &data); err != nil {
		return nil
	}
	seen := make(map[string]bool)
	var devices []switchDevice
	var visit func(any)
	visit = func(value any) {
		switch value := value.(type) {
		case []any:
			for _, item := range value {
				visit(item)
			}
		case map[string]any:
			var device switchDevice
			for key, item := range value {
				if listedName, ok := item.(string); ok {
					switch {
					case strings.EqualFold(key, "name"):
						device.Name = listedName
					case strings.EqualFold(key, "alias"):
						device.Alias = listedName
					}
				}
			}
			key := device.Name + "\x00" + device.Alias
			if (device.Name != "" || device.Alias != "") && !seen[key] {
				seen[key] = true
				devices = append(devices, device)
			}
			for _, item := range value {
				visit(item)
			}
		}
	}
	visit(data)
	return devices
}

// wantsAllDevices 判断用户话术是否要求操作全部匹配的设备，
// 例如“打开所有摄像头”“把摄像头全部关掉”。
// “都”存在“成都”之类的误报可能，但设备名包含这类词的概率很低，
// 且仍要求话术与设备名存在实际重叠才会影响结果。
func wantsAllDevices(text string) bool {
	normalized := normalizeIntentText(text)
	for _, marker := range []string{"所有", "全部", "都"} {
		if strings.Contains(normalized, marker) {
			return true
		}
	}
	return false
}

func switchDevicesMatchingText(result, text string) []switchDevice {
	query := normalizeIntentText(text)
	bestScore := 0
	var matches []switchDevice
	for _, device := range switchDevicesInList(result) {
		score := max(
			switchNameMatchScore(query, normalizeIntentText(device.Name)),
			switchNameMatchScore(query, normalizeIntentText(device.Alias)),
		)
		if score == 0 {
			continue
		}
		switch {
		case score > bestScore:
			bestScore = score
			matches = []switchDevice{device}
		case score == bestScore:
			matches = append(matches, device)
		}
	}
	return matches
}

func switchNameMatchScore(query, label string) int {
	if len([]rune(label)) == 1 {
		if label != "开" && label != "关" && strings.Contains(query, label) {
			return 1
		}
		return 0
	}
	return longestCommonRuneSubstring(query, label)
}

func switchDeviceNames(devices []switchDevice) []string {
	names := make([]string, 0, len(devices))
	for _, device := range devices {
		name := device.argumentName()
		if name != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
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

func switchNameCheckMessage(name string, check switchNameCheck) string {
	available := switchNamesInList(check.Result)
	if len(check.All) > 0 {
		return fmt.Sprintf("用户要求控制所有匹配的设备：%s。请对其中每个设备分别调用一次工具（每次的 name 使用该设备的精确名称），不要只操作其中一个，也不要再向用户询问选择哪一个。", strings.Join(check.All, "、"))
	}
	if check.Ambiguous {
		return fmt.Sprintf("系统已查询设备列表，用户描述同时匹配多个设备：%s。暂未执行操作。必须先让用户从候选中选择一个，不得自行决定或调用设备工具。", strings.Join(check.Candidates, "、"))
	}
	if len(available) > 0 {
		return fmt.Sprintf("系统已查询设备列表，但无法唯一匹配用户提到的设备（模型提供的名称：%q），因此没有执行操作。列表中的可用名称：%s。只可从中选用精确名称；找不到对应设备或仍不确定时，向用户澄清。", name, strings.Join(available, "、"))
	}
	return fmt.Sprintf("系统已查询设备列表，但无法唯一匹配用户提到的设备（模型提供的名称：%q），因此没有执行操作。只可从列表结果中选用精确名称；找不到对应设备或仍不确定时，向用户澄清。", name)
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
			break
		}
	}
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
	m.bindings = make(map[string]mcpBinding)
	m.tools = nil
	m.searchIndex = make(map[string]map[string]struct{})
	m.mu.Unlock()
	for _, s := range sessions {
		_ = s.Close()
	}
}

func connectMCPSession(ctx context.Context, srv MCPServerConfig) (*mcp.ClientSession, error) {
	client := mcp.NewClient(&mcp.Implementation{
		Name:    "xiaopai",
		Version: "0.2.0",
	}, nil)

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
