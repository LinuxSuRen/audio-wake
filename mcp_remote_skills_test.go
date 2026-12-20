package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const testSkillBody = "---\nname: pi-panel\ndescription: GPIO 安全约束\n---\n写入 GPIO 前必须语音确认。"

// newSkillsMCPServer 起一个声明了 MCP Skills 扩展的测试服务器：
// 通过 skills/list 暴露元数据，正文用标准 resources/read 读取。
// skillsServerCapabilities 构造测试服务器的能力声明。
func skillsServerCapabilities(declareExtension bool) *mcp.ServerCapabilities {
	capabilities := &mcp.ServerCapabilities{}
	if declareExtension {
		capabilities.AddExtension(mcpSkillsExtension, nil)
	}
	return capabilities
}

func newSkillsMCPServer(t *testing.T, body string, declareExtension bool) *httptest.Server {
	t.Helper()
	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, &mcp.ServerOptions{
		Capabilities: skillsServerCapabilities(declareExtension),
	})
	uri := "skill://panel/SKILL.md"
	server.AddResource(&mcp.Resource{
		URI: uri, Name: "panel", Description: "GPIO 安全约束", MIMEType: "text/markdown", Size: int64(len(body)),
	}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{{URI: uri, MIMEType: "text/markdown", Text: body}},
		}, nil
	})
	if err := mcp.AddReceivingCustomMethod(server, mcpSkillsListMethod,
		func(context.Context, *mcp.ServerSession, *skillsListParams) (*skillsListResult, error) {
			return &skillsListResult{ResultType: "complete", Skills: []mcpSkillEntry{{
				URI: uri,
				Frontmatter: map[string]any{
					"name":        "pi-panel",
					"description": "GPIO 安全约束与确认流程",
				},
				Resources: []mcpSkillResource{{URI: uri, Size: len(body)}},
			}}}, nil
		}); err != nil {
		t.Fatal(err)
	}
	return httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
}

func TestRemoteSkillsDiscoveredInMemoryAndReadOnDemand(t *testing.T) {
	httpServer := newSkillsMCPServer(t, testSkillBody, true)
	defer httpServer.Close()

	cfg := defaultConfig()
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: httpServer.URL}}
	mgr := newMCPManager()
	defer mgr.Close()

	rep := mgr.Connect(context.Background(), cfg)
	if rep.Servers != 1 || len(rep.Warnings) != 0 {
		t.Fatalf("connect = %+v", rep)
	}
	remote := mgr.RemoteSkills()
	if len(remote) != 1 {
		t.Fatalf("remote skills = %+v", remote)
	}
	skill := remote[0]
	if skill.Name != "pi-panel" || skill.Server != "panel" || skill.LoadName != "panel__pi-panel" {
		t.Fatalf("skill = %+v", skill)
	}
	if skill.URI != "skill://panel/SKILL.md" || skill.Description != "GPIO 安全约束与确认流程" {
		t.Fatalf("skill metadata = %+v", skill)
	}

	info, body, err := mgr.RemoteSkillBody(context.Background(), "panel__pi-panel")
	if err != nil {
		t.Fatal(err)
	}
	if info.Name != "pi-panel" || body != testSkillBody {
		t.Fatalf("body read = %+v, %q", info, body)
	}
	if _, _, err := mgr.RemoteSkillBody(context.Background(), "panel__missing"); err == nil {
		t.Fatal("unknown remote skill did not fail")
	}
}

func TestConnectMCPLogsRemoteSkills(t *testing.T) {
	httpServer := newSkillsMCPServer(t, testSkillBody, true)
	defer httpServer.Close()

	cfg := defaultConfig()
	cfg.IntentMode = intentModeLLM
	cfg.SkillsEnabled = true
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: httpServer.URL}}
	mgr := newMCPManager()
	defer mgr.Close()
	app := newApp(cfg, "")
	app.connectMCP(context.Background(), mgr, cfg)

	found := false
	for _, entry := range app.state().Logs {
		if strings.Contains(entry.Text, "MCP 远程 Skills：1 个（panel/pi-panel）") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing remote skill discovery log: %+v", app.state().Logs)
	}
}

func TestRemoteSkillsNotExposedWithoutExtension(t *testing.T) {
	httpServer := newSkillsMCPServer(t, testSkillBody, false)
	defer httpServer.Close()

	cfg := defaultConfig()
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: httpServer.URL}}
	mgr := newMCPManager()
	defer mgr.Close()
	rep := mgr.Connect(context.Background(), cfg)
	if rep.Servers != 1 || len(rep.Warnings) != 0 {
		t.Fatalf("connect = %+v", rep)
	}
	if skills := mgr.RemoteSkills(); len(skills) != 0 {
		t.Fatalf("server without the extension still exposed skills: %+v", skills)
	}
}

func TestRemoteSkillBodyRejectsOversizeAndUnreachable(t *testing.T) {
	big := strings.Repeat("长", maxSkillBodyBytes+1)
	httpServer := newSkillsMCPServer(t, big, true)
	defer httpServer.Close()

	cfg := defaultConfig()
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: httpServer.URL}}
	mgr := newMCPManager()
	defer mgr.Close()
	if rep := mgr.Connect(context.Background(), cfg); len(rep.Warnings) != 0 {
		t.Fatalf("connect = %+v", rep)
	}
	if _, _, err := mgr.RemoteSkillBody(context.Background(), "panel__pi-panel"); err == nil || !strings.Contains(err.Error(), "大小上限") {
		t.Fatalf("oversize body error = %v", err)
	}

	cfg2 := defaultConfig()
	cfg2.MCPServers = []MCPServerConfig{{Name: "panel", URL: "http://127.0.0.1:1/mcp"}}
	mgr2 := newMCPManager()
	defer mgr2.Close()
	mgr2.Connect(context.Background(), cfg2)
	if _, _, err := mgr2.RemoteSkillBody(context.Background(), "panel__pi-panel"); err == nil {
		t.Fatal("missing remote skill did not fail")
	}
}

func TestRemoteSkillsPromptAndLoadRouting(t *testing.T) {
	catalog := skillsCatalog{}
	remote := []remoteSkillInfo{{
		Server: "panel", Name: "pi-panel", Description: "GPIO 安全约束", URI: "skill://panel/SKILL.md", LoadName: "panel__pi-panel",
	}}

	prompt := catalog.prompt(remote, 1)
	if !strings.Contains(prompt, "panel__pi-panel（远程 Skill，来自服务器 panel）：GPIO 安全约束") {
		t.Fatalf("prompt = %q", prompt)
	}
	if empty := (skillsCatalog{}); empty.prompt(nil, 1) != "" {
		t.Fatal("empty catalogs should not add a prompt")
	}
	tool, ok := catalog.toolInfo(remote)
	if !ok {
		t.Fatal("remote-only skills did not expose the load tool")
	}
	schema := tool.InputSchema.(map[string]any)
	nameSchema := schema["properties"].(map[string]any)["name"].(map[string]any)
	enum, _ := nameSchema["enum"].([]string)
	if len(enum) != 1 || enum[0] != "panel__pi-panel" {
		t.Fatalf("enum = %#v", enum)
	}

	// 本地名称查不到时按 LoadName 路由到远程元数据。
	call := nativeToolCall{}
	call.Function.Name = loadSkillToolName
	call.Function.Arguments = `{"name":"panel__pi-panel"}`
	loaded := map[string]bool{}
	result, local, remoteHit := loadSkillForTurn(catalog, remote, call, 1, loaded)
	if local != nil || remoteHit == nil || remoteHit.LoadName != "panel__pi-panel" {
		t.Fatalf("load = %q, local=%+v, remote=%+v", result, local, remoteHit)
	}
	if !loaded["panel__pi-panel"] {
		t.Fatal("remote skill was not counted toward the turn limit")
	}
	// 本地优先：同名本地 Skill 存在时不走远程。
	localCatalog := skillsCatalog{Skills: []skillInfo{{Name: "panel__pi-panel", Description: "本地", Body: "local"}}}
	result, local, remoteHit = loadSkillForTurn(localCatalog, remote, call, 1, map[string]bool{})
	if local == nil || remoteHit != nil || !strings.Contains(result, "已加载 Skill") {
		t.Fatalf("local priority load = %q, local=%+v remote=%+v", result, local, remoteHit)
	}
	// 未知名称报错。
	call.Function.Arguments = `{"name":"nope"}`
	result, local, remoteHit = loadSkillForTurn(catalog, remote, call, 1, map[string]bool{})
	if local != nil || remoteHit != nil || !strings.Contains(result, "不存在 Skill") {
		t.Fatalf("unknown load = %q", result)
	}
}

func TestRemoteSkillInstructionMarksSource(t *testing.T) {
	text := remoteSkillInstruction(remoteSkillInfo{Server: "panel", Name: "pi-panel"}, "写入前确认")
	if !strings.Contains(text, "远程 MCP 服务器 panel") || !strings.Contains(text, "写入前确认") {
		t.Fatalf("instruction = %q", text)
	}
	// 远程正文不参与本地扫描：scanSkills 只看目录。
	dir := t.TempDir()
	catalog := scanSkills(dir)
	if len(catalog.Skills) != 0 || len(catalog.Errors) != 0 {
		t.Fatalf("scan = %+v", catalog)
	}
}

// TestRemoteSkillsRediscoveredAfterReconnect 校验远程元数据只跟随会话存在：
// 首次连接失败时没有远程 Skill，重连成功后重新发现，全程无任何落盘。
func TestRemoteSkillsRediscoveredAfterReconnect(t *testing.T) {
	var available bool
	var mu sync.Mutex
	skillsHandler := mcp.NewStreamableHTTPHandler(nil, nil)
	srv := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, &mcp.ServerOptions{
		Capabilities: skillsServerCapabilities(true),
	})
	uri := "skill://panel/SKILL.md"
	srv.AddResource(&mcp.Resource{URI: uri, Name: "panel", MIMEType: "text/markdown", Size: int64(len(testSkillBody))},
		func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{
				Contents: []*mcp.ResourceContents{{URI: uri, MIMEType: "text/markdown", Text: testSkillBody}},
			}, nil
		})
	if err := mcp.AddReceivingCustomMethod(srv, mcpSkillsListMethod,
		func(context.Context, *mcp.ServerSession, *skillsListParams) (*skillsListResult, error) {
			return &skillsListResult{ResultType: "complete", Skills: []mcpSkillEntry{{
				URI:         uri,
				Frontmatter: map[string]any{"name": "pi-panel", "description": "GPIO 安全约束"},
				Resources:   []mcpSkillResource{{URI: uri}},
			}}}, nil
		}); err != nil {
		t.Fatal(err)
	}
	skillsHandler = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		ready := available
		mu.Unlock()
		if !ready {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		skillsHandler.ServeHTTP(w, r)
	})
	httpServer := httptest.NewServer(handler)
	defer httpServer.Close()

	cfg := defaultConfig()
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: httpServer.URL}}
	mgr := newMCPManager()
	defer mgr.Close()
	if rep := mgr.Connect(context.Background(), cfg); rep.Servers != 0 {
		t.Fatalf("connect while unavailable = %+v", rep)
	}
	if skills := mgr.RemoteSkills(); len(skills) != 0 {
		t.Fatalf("skills found without a session: %+v", skills)
	}
	mu.Lock()
	available = true
	mu.Unlock()
	if rep := mgr.ConnectMissing(context.Background(), cfg); rep.Servers != 1 {
		t.Fatalf("reconnect = %+v", rep)
	}
	if skills := mgr.RemoteSkills(); len(skills) != 1 || skills[0].LoadName != "panel__pi-panel" {
		t.Fatalf("skills after reconnect = %+v", skills)
	}
}

func TestRemoteSkillsJSONShapeMatchesSkillsListExtension(t *testing.T) {
	// 校验客户端解析结构与扩展 JSON 形状一致，避免字段名漂移。
	raw := `{"resultType":"complete","skills":[{"uri":"skill://panel/SKILL.md","frontmatter":{"name":"pi-panel","description":"GPIO"},"resources":[{"uri":"skill://panel/SKILL.md","digest":"sha256:abc","size":10}]}]}`
	var res skillsListResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Skills) != 1 || res.Skills[0].URI != "skill://panel/SKILL.md" {
		t.Fatalf("parsed = %+v", res)
	}
	if fmt.Sprint(res.Skills[0].Frontmatter["name"]) != "pi-panel" {
		t.Fatalf("frontmatter = %+v", res.Skills[0].Frontmatter)
	}
}
