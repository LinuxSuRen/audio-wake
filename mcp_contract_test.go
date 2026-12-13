package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// 契约驱动的测试服务端：工具名与数据都是通用实体场景（列表/读取/写入）。
// 列表结果中的 light/camera 等字样是服务端数据，不是客户端领域知识。

const contractPanelListResult = `{"devices":[
	{"name":"light-1","alias":"客厅灯"},
	{"name":"door-front","alias":"前门机"},
	{"name":"door-back","alias":"后门机"}
]}`

func testToolContract(stateField string) map[string]any {
	return map[string]any{
		"version": 1,
		"preflight": map[string]any{
			"type": "entity-list", "listTool": "list_entities", "argField": "name",
			"nameField": "name", "aliasFields": []any{"alias"},
			"onAmbiguous": "clarify", "onMiss": "reject", "fanOut": true,
		},
		"verify": map[string]any{
			"readTool": "get_entity", "keyMap": map[string]any{"name": "name"},
			"stateField":    stateField,
			"expect":        map[string]any{"arg": "on", "trueValue": "on", "falseValue": "off"},
			"retryDelaysMS": []any{0, 0},
		},
	}
}

type contractPanelFixture struct {
	mgr         *mcpManager
	listCalls   atomic.Int32
	readCalls   atomic.Int32
	writeCalls  atomic.Int32
	readState   atomic.Value // string
	readFails   atomic.Bool
	writeNames  chan string
	app         *App
	listResults chan string
}

// newContractPanelManager 启动一个带契约的测试 MCP 服务器。
// contract 为 nil 时不给写工具挂契约（无契约回退场景）。
func newContractPanelManager(t *testing.T, contract map[string]any, tools ...string) *contractPanelFixture {
	t.Helper()
	fix := &contractPanelFixture{writeNames: make(chan string, 4), listResults: make(chan string, 4)}
	fix.readState.Store("on")
	wantList := false
	wantRead := false
	wantWrite := false
	for _, name := range tools {
		switch name {
		case "list":
			wantList = true
		case "read":
			wantRead = true
		case "write":
			wantWrite = true
		}
	}
	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, nil)
	if wantList {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "list_entities",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
			fix.listCalls.Add(1)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: contractPanelListResult}}}, nil, nil
		})
	}
	if wantRead {
		mcp.AddTool(server, &mcp.Tool{
			Name:        "get_entity",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"name": map[string]any{"type": "string"}},
				"required":   []string{"name"},
			},
		}, func(context.Context, *mcp.CallToolRequest, map[string]any) (*mcp.CallToolResult, any, error) {
			fix.readCalls.Add(1)
			if fix.readFails.Load() {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "读取失败"}}}, nil, nil
			}
			state, _ := fix.readState.Load().(string)
			var payload string
			if verifyStateFieldPath == "device.switch.state" {
				payload = fmt.Sprintf(`{"device":{"switch":{"state":%q}}}`, state)
			} else {
				payload = fmt.Sprintf(`{"device":{"state":%q}}`, state)
			}
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: payload}}}, nil, nil
		})
	}
	if wantWrite {
		tool := &mcp.Tool{
			Name: "set_entity",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string"},
					"on":   map[string]any{"type": "boolean"},
				},
				"required": []string{"name", "on"},
			},
		}
		if contract != nil {
			tool.Meta = mcp.Meta{toolContractKey: contract}
		}
		mcp.AddTool(server, tool, func(_ context.Context, _ *mcp.CallToolRequest, args map[string]any) (*mcp.CallToolResult, any, error) {
			fix.writeCalls.Add(1)
			name, _ := args["name"].(string)
			fix.writeNames <- name
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "已执行"}}}, nil, nil
		})
	}
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	t.Cleanup(httpServer.Close)
	cfg := defaultConfig()
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: httpServer.URL}}
	fix.mgr = newMCPManager()
	t.Cleanup(func() { fix.mgr.Close() })
	if report := fix.mgr.Connect(context.Background(), cfg); report.Servers != 1 {
		t.Fatalf("connect: %+v", report)
	}
	fix.app = newApp(defaultConfig(), "")
	return fix
}

// verifyStateFieldPath 控制回读结果 JSON 的状态字段位置（默认扁平路径）。
var verifyStateFieldPath = "device.state"

func TestEntitiesMatchingTextReturnsAmbiguousBestMatches(t *testing.T) {
	entities := contractEntitiesFromList(contractPanelListResult, "name", []string{"alias"})
	if len(entities) != 3 {
		t.Fatalf("entities = %d, want 3", len(entities))
	}
	matches := entitiesMatchingText(entities, "打开门机")
	if got := entityNames(matches); strings.Join(got, ",") != "door-back,door-front" {
		t.Fatalf("ambiguous candidates = %v, want both door entities", got)
	}
	if len(entitiesMatchingText(entities, "打开走廊灯")) != 0 {
		t.Fatal("zero matches expected for an unrelated name")
	}
}

func TestPreflightRequiresContractListTool(t *testing.T) {
	app := newApp(defaultConfig(), "")
	mgr := newMCPManager()
	defer mgr.Close()
	// §2 约束：listTool 必须是同服务器工具，否则契约无效，按未声明处理（回退通用行为）。
	target := mcpBinding{
		info: ToolInfo{Name: "panel__set_entity", Original: "set_entity"},
		contract: &toolContract{Version: 1, Preflight: &contractPreflight{
			Type: contractPreflightType, ListTool: "missing_tool", ArgField: "name", NameField: "name",
		}},
	}
	check, err := app.preflightEntities(context.Background(), mgr, target, map[string]any{"name": "客厅灯"}, "打开客厅灯")
	if err != nil {
		t.Fatalf("preflight error = %v, want downgrade to no-contract", err)
	}
	if check.Checked {
		t.Fatalf("check = %+v, want skipped preflight", check)
	}
}

func TestInvalidContractDowngradesToNoContract(t *testing.T) {
	fix := newContractPanelManager(t, map[string]any{"version": 99}, "list", "read", "write")
	app := fix.app
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 1)
	binding, ok := fix.mgr.Lookup("panel__set_entity")
	if !ok {
		t.Fatal("set_entity binding not found")
	}
	if binding.contract != nil {
		t.Fatal("invalid contract version should be dropped at parse time")
	}
	ctx := context.Background()
	app.callIntentTool(ctx, fix.mgr, defaultConfig(), "panel__set_entity", map[string]any{"name": "light-1", "on": true})
	if fix.listCalls.Load() != 0 {
		t.Fatalf("list calls = %d, want 0 without a valid contract", fix.listCalls.Load())
	}
	if fix.writeCalls.Load() != 1 {
		t.Fatalf("write calls = %d, want 1 (fallback executed the tool)", fix.writeCalls.Load())
	}
	select {
	case spoken := <-app.voicePrompts:
		if !strings.Contains(spoken.text, "工具调用完成") {
			t.Fatalf("spoken = %q, want generic completion", spoken.text)
		}
	default:
		t.Fatal("no spoken answer")
	}
}

func TestPreflightRewritesNameFromList(t *testing.T) {
	fix := newContractPanelManager(t, testToolContract("device.state"), "list", "read", "write")
	app := fix.app
	binding, ok := fix.mgr.Lookup("panel__set_entity")
	if !ok {
		t.Fatal("set_entity binding not found")
	}
	args := map[string]any{"name": "客厅的灯", "on": true}
	check, err := app.preflightEntities(context.Background(), fix.mgr, binding, args, "好的")
	if err != nil {
		t.Fatalf("preflight error: %v", err)
	}
	if !check.Checked || !check.Matches {
		t.Fatalf("check = %+v, want fuzzy fallback to match the listed alias", check)
	}
	if got := args["name"]; got != "light-1" {
		t.Fatalf("name = %v, want rewritten to canonical name light-1", got)
	}
}

func TestPreflightCheckMessageListsAvailableNames(t *testing.T) {
	fix := newContractPanelManager(t, testToolContract("device.state"), "list", "read", "write")
	binding, _ := fix.mgr.Lookup("panel__set_entity")
	check, err := fix.app.preflightEntities(context.Background(), fix.mgr, binding, map[string]any{"name": "走廊灯", "on": true}, "打开走廊灯")
	if err != nil {
		t.Fatalf("preflight error: %v", err)
	}
	if check.Checked && check.Matches {
		t.Fatalf("check = %+v, want reject on zero matches", check)
	}
	msg := preflightCheckMessage("name", "走廊灯", check)
	for _, want := range []string{"light-1", "door-front", "door-back"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("message = %q, want available name %q", msg, want)
		}
	}
}

func TestPreflightAllowsAllDevicesWithExactName(t *testing.T) {
	fix := newContractPanelManager(t, testToolContract("device.state"), "list", "read", "write")
	binding, ok := fix.mgr.Lookup("panel__set_entity")
	if !ok {
		t.Fatal("set_entity binding not found")
	}
	args := map[string]any{"name": "door-front", "on": true}
	check, err := fix.app.preflightEntities(context.Background(), fix.mgr, binding, args, "打开所有门机")
	if err != nil {
		t.Fatalf("preflight error: %v", err)
	}
	if !check.Checked || !check.Matches || check.Ambiguous {
		t.Fatalf("exact name under all-marker: check = %+v, want allowed", check)
	}
	if got, want := strings.Join(check.All, ","), "door-back,door-front"; got != want {
		t.Fatalf("All = %v, want %v", got, want)
	}
	if got := args["name"]; got != "door-front" {
		t.Fatalf("name = %v, want unchanged exact name", got)
	}
}

func TestPreflightAllDevicesMessageInstructsPerEntityCalls(t *testing.T) {
	fix := newContractPanelManager(t, testToolContract("device.state"), "list", "read", "write")
	binding, _ := fix.mgr.Lookup("panel__set_entity")
	args := map[string]any{"name": "门机", "on": true}
	check, err := fix.app.preflightEntities(context.Background(), fix.mgr, binding, args, "打开所有门机")
	if err != nil {
		t.Fatalf("preflight error: %v", err)
	}
	if check.Checked && (check.Matches || check.Ambiguous) {
		t.Fatalf("fuzzy name under all-marker: check = %+v, want blocked without ambiguity", check)
	}
	msg := preflightCheckMessage("name", "门机", check)
	if !strings.Contains(msg, "door-front") || !strings.Contains(msg, "分别调用一次") {
		t.Fatalf("message = %q, want per-entity instruction with all candidates", msg)
	}
}

func TestPreflightKeepsAmbiguityWithoutAllMarker(t *testing.T) {
	fix := newContractPanelManager(t, testToolContract("device.state"), "list", "read", "write")
	binding, _ := fix.mgr.Lookup("panel__set_entity")
	for _, tc := range []struct{ name, userText string }{
		{"door-front", "打开门机"},
		{"门机", "打开门机"},
	} {
		args := map[string]any{"name": tc.name, "on": true}
		check, err := fix.app.preflightEntities(context.Background(), fix.mgr, binding, args, tc.userText)
		if err != nil {
			t.Fatalf("preflight error: %v", err)
		}
		if check.Checked && (check.Matches || !check.Ambiguous || len(check.All) > 0) {
			t.Fatalf("name=%q user=%q: check = %+v, want ambiguous clarification", tc.name, tc.userText, check)
		}
	}
}

func TestPreflightAcceptsOrdinalReplyWithExactName(t *testing.T) {
	fix := newContractPanelManager(t, testToolContract("device.state"), "list", "read", "write")
	binding, ok := fix.mgr.Lookup("panel__set_entity")
	if !ok {
		t.Fatal("set_entity binding not found")
	}
	// 用户用序号回答澄清问题，话术本身不含实体名；
	// 模型按序号映射出的精确名称必须被放行。
	args := map[string]any{"name": "door-back", "on": true}
	check, err := fix.app.preflightEntities(context.Background(), fix.mgr, binding, args, "第二个")
	if err != nil {
		t.Fatalf("preflight error: %v", err)
	}
	if !check.Checked || !check.Matches || check.Ambiguous || len(check.All) > 0 {
		t.Fatalf("ordinal reply: check = %+v, want allowed via model-provided exact name", check)
	}
	if got := args["name"]; got != "door-back" {
		t.Fatalf("name = %v, want door-back", got)
	}
}

func TestEntityCacheTTLReusesListResults(t *testing.T) {
	fix := newContractPanelManager(t, testToolContract("device.state"), "list", "read", "write")
	binding, _ := fix.mgr.Lookup("panel__set_entity")
	old := entityCacheTTL
	entityCacheTTL = 5 * time.Millisecond
	defer func() { entityCacheTTL = old }()
	// TTL 内重复 preflight 复用缓存，不再调用 listTool。
	if _, err := fix.app.preflightEntities(context.Background(), fix.mgr, binding, map[string]any{"name": "light-1", "on": true}, "打开客厅灯"); err != nil {
		t.Fatalf("preflight error: %v", err)
	}
	if got := fix.listCalls.Load(); got != 1 {
		t.Fatalf("list calls = %d, want 1", got)
	}
	time.Sleep(10 * time.Millisecond)
	// TTL 过期后重新查询。
	if _, err := fix.app.preflightEntities(context.Background(), fix.mgr, binding, map[string]any{"name": "light-1", "on": true}, "打开客厅灯"); err != nil {
		t.Fatalf("preflight error: %v", err)
	}
	if got := fix.listCalls.Load(); got != 2 {
		t.Fatalf("list calls = %d, want 2 after TTL expiry", got)
	}
	// 过期后重建的缓存再次复用。
	if _, err := fix.app.preflightEntities(context.Background(), fix.mgr, binding, map[string]any{"name": "light-1", "on": true}, "打开客厅灯"); err != nil {
		t.Fatalf("preflight error: %v", err)
	}
	if got := fix.listCalls.Load(); got != 2 {
		t.Fatalf("list calls = %d, want reuse of rebuilt cache", got)
	}
	if names := fix.mgr.CachedEntityNames(200); len(names) < 6 {
		t.Fatalf("cached entity names = %v, want names and aliases", names)
	}
}

func TestVerifyMismatchReportsFailureByVoice(t *testing.T) {
	fix := newContractPanelManager(t, testToolContract("device.state"), "list", "read", "write")
	app := fix.app
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 2)
	fix.readState.Store("off")
	ctx := context.Background()
	app.callIntentTool(ctx, fix.mgr, defaultConfig(), "panel__set_entity", map[string]any{"name": "light-1", "on": true})
	if fix.writeCalls.Load() != 1 || fix.readCalls.Load() < 1 {
		t.Fatalf("write = %d, read = %d", fix.writeCalls.Load(), fix.readCalls.Load())
	}
	found := false
	for i := 0; i < 2; i++ {
		select {
		case spoken := <-app.voicePrompts:
			if strings.Contains(spoken.text, "未生效") {
				found = true
			}
		default:
		}
	}
	if !found {
		t.Fatal("verify failure was not announced as 未生效")
	}
}

func TestVerifyReadErrorReportsUnknownState(t *testing.T) {
	fix := newContractPanelManager(t, testToolContract("device.state"), "list", "read", "write")
	app := fix.app
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 2)
	fix.readFails.Store(true)
	app.callIntentTool(context.Background(), fix.mgr, defaultConfig(), "panel__set_entity", map[string]any{"name": "light-1", "on": true})
	found := false
	for i := 0; i < 2; i++ {
		select {
		case spoken := <-app.voicePrompts:
			if strings.Contains(spoken.text, "状态未确认") {
				found = true
			}
		default:
		}
	}
	if !found {
		t.Fatal("verify read error was not announced as 状态未确认")
	}
}

func TestVerifyNestedStateFieldPasses(t *testing.T) {
	old := verifyStateFieldPath
	verifyStateFieldPath = "device.switch.state"
	defer func() { verifyStateFieldPath = old }()
	contract := testToolContract("device.switch.state")
	fix := newContractPanelManager(t, contract, "list", "read", "write")
	app := fix.app
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 2)
	app.callIntentTool(context.Background(), fix.mgr, defaultConfig(), "panel__set_entity", map[string]any{"name": "light-1", "on": true})
	if fix.readCalls.Load() != 1 {
		t.Fatalf("read calls = %d, want 1 (verify passed on first read)", fix.readCalls.Load())
	}
	select {
	case spoken := <-app.voicePrompts:
		if !strings.Contains(spoken.text, "工具调用完成") {
			t.Fatalf("spoken = %q, want success", spoken.text)
		}
	default:
		t.Fatal("no spoken answer")
	}
}

func TestServerInstructionsAreExposedForPrompts(t *testing.T) {
	instructions := "本服务器的工具语义说明。"
	server := mcp.NewServer(&mcp.Implementation{Name: "panel", Version: "1"}, &mcp.ServerOptions{Instructions: instructions})
	mcp.AddTool(server, &mcp.Tool{Name: "ping"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{}, nil, nil
	})
	httpServer := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil))
	defer httpServer.Close()
	cfg := defaultConfig()
	cfg.MCPServers = []MCPServerConfig{{Name: "panel", URL: httpServer.URL}}
	mgr := newMCPManager()
	defer mgr.Close()
	if report := mgr.Connect(context.Background(), cfg); report.Servers != 1 {
		t.Fatalf("connect: %+v", report)
	}
	got := mgr.ServerInstructions()
	if !strings.Contains(got, instructions) || !strings.Contains(got, "panel") {
		t.Fatalf("ServerInstructions = %q, want server-sourced instructions", got)
	}
}

func TestCachedEntityNamesCapTotalRunes(t *testing.T) {
	fix := newContractPanelManager(t, testToolContract("device.state"), "list", "read", "write")
	binding, _ := fix.mgr.Lookup("panel__set_entity")
	if _, err := fix.app.preflightEntities(context.Background(), fix.mgr, binding, map[string]any{"name": "light-1", "on": true}, "打开客厅灯"); err != nil {
		t.Fatalf("preflight error: %v", err)
	}
	names := fix.mgr.CachedEntityNames(10)
	total := 0
	for _, name := range names {
		total += len([]rune(name))
	}
	if total > 10 || len(names) == 0 {
		t.Fatalf("names = %v (total %d runes), want capped non-empty candidates", names, total)
	}
}

func TestSanitizeEntityResultStripsTechnicalFields(t *testing.T) {
	raw := `{"switches":[{"name":"light-1","alias":"客厅灯","pin":2,"gpio":"GPIO2"},{"name":"light-2","alias":"卧室灯","pin":3}]}`
	got := sanitizeEntityResult(raw, "name", []string{"alias"})
	var items []map[string]any
	if err := json.Unmarshal([]byte(got), &items); err != nil {
		t.Fatalf("sanitizeEntityResult = %q, want valid JSON: %v", got, err)
	}
	if len(items) != 2 {
		t.Fatalf("items = %d, want 2", len(items))
	}
	for _, item := range items {
		if _, ok := item["name"]; !ok {
			t.Fatalf("item missing name field: %v", item)
		}
		for key := range item {
			if key == "pin" || key == "gpio" {
				t.Fatalf("technical field %q leaked into sanitized result: %v", key, item)
			}
		}
	}
}

func TestPreflightEntityJSONHidesTechnicalFields(t *testing.T) {
	fix := newContractPanelManager(t, testToolContract("device.state"), "list", "read", "write")
	binding, _ := fix.mgr.Lookup("panel__set_entity")
	check, err := fix.app.preflightEntities(context.Background(), fix.mgr, binding, map[string]any{"name": "light-1", "on": true}, "打开客厅灯")
	if err != nil {
		t.Fatalf("preflight error: %v", err)
	}
	if !check.Checked || !check.Matches {
		t.Fatalf("check = %+v, want matched", check)
	}
	if strings.Contains(check.EntityJSON, "pin") {
		t.Fatalf("EntityJSON = %q, want technical fields removed", check.EntityJSON)
	}
}

func TestPromptsForbidReconfirmAfterWaiverAndTechnicalTerms(t *testing.T) {
	prompt := nativePrompt(memoryContext{}, false, false)
	for _, want := range []string{"直接执行写操作", "绝不朗读引脚、编号、ID、GPIO"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("native prompt missing rule %q", want)
		}
	}
}
