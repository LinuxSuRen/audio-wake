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
	Name        string `json:"name"`
	Server      string `json:"server"`
	Original    string `json:"original"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description"`
	Args        string `json:"args"`
	InputSchema any    `json:"inputSchema,omitempty"`
	ReadOnly    bool   `json:"readOnly,omitempty"`
}

type mcpBinding struct {
	session  *mcp.ClientSession
	original string
	info     ToolInfo
}

type switchNameCheck struct {
	Checked bool
	Matches bool
	List    ToolInfo
	Result  string
}

type mcpManager struct {
	mu       sync.Mutex
	sessions []*mcp.ClientSession
	bindings map[string]mcpBinding
	tools    []ToolInfo
}

type mcpReport struct {
	Servers  int
	Tools    int
	Warnings []string
}

func newMCPManager() *mcpManager {
	return &mcpManager{bindings: make(map[string]mcpBinding)}
}

// Connect 连接所有启用的 MCP 服务器，并缓存工具列表。
func (m *mcpManager) Connect(ctx context.Context, cfg Config) mcpReport {
	m.Close()
	var rep mcpReport

	for i, srv := range cfg.MCPServers {
		if ctx.Err() != nil {
			break
		}
		if srv.Disabled {
			continue
		}
		name := srv.Name
		if name == "" {
			name = fmt.Sprintf("server%d", i+1)
		}
		sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		session, err := connectMCPSession(sctx, srv)
		if err == nil {
			var tools []*mcp.Tool
			tools, err = listAllTools(sctx, session)
			if err == nil {
				m.mu.Lock()
				m.sessions = append(m.sessions, session)
				m.mu.Unlock()
				rep.Servers++
				for _, tool := range tools {
					m.addTool(name, session, tool, cfg.LLMMaxTools, &rep)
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
	rep.Tools = len(m.tools)
	m.mu.Unlock()
	return rep
}

func (m *mcpManager) addTool(server string, session *mcp.ClientSession, tool *mcp.Tool, maxTools int, rep *mcpReport) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.tools) >= maxTools {
		if !strings.Contains(strings.Join(rep.Warnings, "\n"), "已达到工具上限") {
			rep.Warnings = append(rep.Warnings,
				fmt.Sprintf("已达到工具上限 %d，其余工具不会提供给模型", maxTools))
		}
		return
	}

	base := sanitizeMCPName(server) + "__" + sanitizeMCPName(tool.Name)
	name := base
	for n := 2; ; n++ {
		if _, exists := m.bindings[name]; !exists {
			break
		}
		name = fmt.Sprintf("%s_%d", base, n)
	}
	desc := clipText(tool.Description, 100)
	if desc == "" {
		desc = "（无描述）"
	}
	info := ToolInfo{
		Name:        name,
		Server:      server,
		Original:    tool.Name,
		Title:       tool.Title,
		Description: desc,
		Args:        describeToolInput(tool.InputSchema),
		InputSchema: tool.InputSchema,
		ReadOnly:    tool.Annotations != nil && tool.Annotations.ReadOnlyHint,
	}
	m.bindings[name] = mcpBinding{session: session, original: tool.Name, info: info}
	m.tools = append(m.tools, info)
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
	if target.info.Original != "set_switch" {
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

func (a *App) preflightSwitchName(ctx context.Context, mgr *mcpManager, target mcpBinding, args map[string]any, userText string) (switchNameCheck, error) {
	name, hasName := args["name"].(string)
	if !hasName || strings.TrimSpace(name) == "" {
		return switchNameCheck{}, nil
	}
	list, ok := mgr.switchListTool(target)
	if !ok {
		return switchNameCheck{}, nil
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
		Matches: switchNameInList(result, name),
		List:    list.info,
		Result:  result,
	}
	if !check.Matches {
		if listedName := switchNameInText(result, userText); listedName != "" {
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
	text = strings.ToLower(text)
	var match string
	for _, name := range switchNamesInList(result) {
		if len([]rune(name)) < 2 || !strings.Contains(text, strings.ToLower(name)) {
			continue
		}
		if len([]rune(name)) > len([]rune(match)) {
			match = name
		} else if len([]rune(name)) == len([]rune(match)) && name != match {
			return ""
		}
	}
	return match
}

func switchNamesInList(result string) []string {
	var data any
	if err := json.Unmarshal([]byte(result), &data); err != nil {
		return nil
	}
	seen := make(map[string]bool)
	var names []string
	var visit func(any)
	visit = func(value any) {
		switch value := value.(type) {
		case []any:
			for _, item := range value {
				visit(item)
			}
		case map[string]any:
			for key, item := range value {
				if strings.EqualFold(key, "name") || strings.EqualFold(key, "alias") {
					if listedName, ok := item.(string); ok && listedName != "" && !seen[listedName] {
						seen[listedName] = true
						names = append(names, listedName)
					}
				}
				visit(item)
			}
		}
	}
	visit(data)
	return names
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
	for i, s := range m.sessions {
		if s == session {
			m.sessions = append(m.sessions[:i], m.sessions[i+1:]...)
			break
		}
	}
	m.mu.Unlock()
	_ = session.Close()
}

func (m *mcpManager) Close() {
	m.mu.Lock()
	sessions := m.sessions
	m.sessions = nil
	m.bindings = make(map[string]mcpBinding)
	m.tools = nil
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
	params := &mcp.ListToolsParams{}
	for {
		res, err := session.ListTools(ctx, params)
		if err != nil {
			return out, err
		}
		out = append(out, res.Tools...)
		if res.NextCursor == "" || len(out) > 1000 {
			return out, nil
		}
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
