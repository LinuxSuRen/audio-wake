package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// 本文件实现 docs/mcp-tool-contract.md 定义的通用工具契约引擎：
// 客户端对服务端领域概念零硬编码，实体消歧与回读验证全部由契约声明、
// 由本文件中的通用 preflight / verify 引擎执行。

// toolContractKey 是 MCP 工具元数据中携带契约 JSON 的键。
// 契约文档以 tool.Extensions["audio-wake/contract"] 描述载体；
// 当前依赖 github.com/modelcontextprotocol/go-sdk v1.9.0 的 Tool 结构体
// 没有 Extensions 字段，只保留标准 _meta 扩展字段，因此契约实际从
// _meta["audio-wake/contract"] 读取（见报告中的偏差说明）。
const toolContractKey = "audio-wake/contract"

const (
	contractPreflightType    = "entity-list"
	contractOnAmbiguous      = "clarify"
	contractOnMiss           = "reject"
	defaultVerifyRetryDelays = 500
)

// entityCacheTTL 是 listTool 结果的缓存 TTL（§3.1 第 5 步），变量形式便于测试缩短。
var entityCacheTTL = 60 * time.Second

// toolContract 与 docs/mcp-tool-contract.md §2 Schema 一一对应。
type toolContract struct {
	Version   int                `json:"version"`
	Preflight *contractPreflight `json:"preflight,omitempty"`
	Verify    *contractVerify    `json:"verify,omitempty"`
}

type contractPreflight struct {
	Type        string   `json:"type"`
	ListTool    string   `json:"listTool"`
	ArgField    string   `json:"argField"`
	NameField   string   `json:"nameField"`
	AliasFields []string `json:"aliasFields,omitempty"`
	OnAmbiguous string   `json:"onAmbiguous,omitempty"`
	OnMiss      string   `json:"onMiss,omitempty"`
	FanOut      bool     `json:"fanOut,omitempty"`
}

type contractVerify struct {
	ReadTool      string            `json:"readTool"`
	KeyMap        map[string]string `json:"keyMap"`
	StateField    string            `json:"stateField"`
	Expect        contractExpect    `json:"expect"`
	RetryDelaysMS []int             `json:"retryDelaysMS"`
}

type contractExpect struct {
	Arg        string `json:"arg"`
	TrueValue  string `json:"trueValue"`
	FalseValue string `json:"falseValue"`
}

// contractEntity 是从列表工具结果中递归收集出的实体。
type contractEntity struct {
	Name    string
	Aliases []string
}

// entityNameMatchScore 是原 switchNameMatchScore 的泛化版本。
func entityNameMatchScore(query, label string) int {
	if len([]rune(label)) == 1 {
		if label != "开" && label != "关" && strings.Contains(query, label) {
			return 1
		}
		return 0
	}
	return longestCommonRuneSubstring(query, label)
}

// entitiesMatchingText 对话术与实体规范名/别名打分，返回最高分集合。
func entitiesMatchingText(entities []contractEntity, text string) []contractEntity {
	query := normalizeIntentText(text)
	bestScore := 0
	var matches []contractEntity
	for _, entity := range entities {
		score := entityNameMatchScore(query, normalizeIntentText(entity.Name))
		for _, alias := range entity.Aliases {
			score = max(score, entityNameMatchScore(query, normalizeIntentText(alias)))
		}
		if score == 0 {
			continue
		}
		switch {
		case score > bestScore:
			bestScore = score
			matches = []contractEntity{entity}
		case score == bestScore:
			matches = append(matches, entity)
		}
	}
	return matches
}

// contractEntitiesFromList 从列表工具结果 JSON 中递归收集实体：
// 任何对象若含 nameField 非空字符串即为实体；aliasFields 中同对象的
// 字符串字段为别名。数组按 nameField 去重。
func contractEntitiesFromList(result, nameField string, aliasFields []string) []contractEntity {
	if strings.TrimSpace(nameField) == "" {
		return nil
	}
	var data any
	if err := json.Unmarshal([]byte(result), &data); err != nil {
		return nil
	}
	aliasSet := make(map[string]bool, len(aliasFields))
	for _, field := range aliasFields {
		if strings.TrimSpace(field) != "" {
			aliasSet[field] = true
		}
	}
	seen := make(map[string]bool)
	var entities []contractEntity
	var visit func(value any)
	visit = func(value any) {
		switch value := value.(type) {
		case []any:
			for _, item := range value {
				visit(item)
			}
		case map[string]any:
			if name, ok := value[nameField].(string); ok && strings.TrimSpace(name) != "" {
				if !seen[name] {
					seen[name] = true
					entity := contractEntity{Name: name}
					for key, item := range value {
						if aliasSet[key] {
							if alias, ok := item.(string); ok && strings.TrimSpace(alias) != "" {
								entity.Aliases = append(entity.Aliases, alias)
							}
						}
					}
					sort.Strings(entity.Aliases)
					entities = append(entities, entity)
				}
			}
			for _, item := range value {
				visit(item)
			}
		}
	}
	visit(data)
	return entities
}

func entityNames(entities []contractEntity) []string {
	names := make([]string, 0, len(entities))
	for _, entity := range entities {
		if entity.Name != "" {
			names = append(names, entity.Name)
		}
	}
	sort.Strings(names)
	return names
}

// parseToolContract 从工具元数据中解析契约 JSON，返回 (契约, 是否存在, 错误)。
// 解析失败视为无契约（调用方据此回退通用行为并告警）。
func parseToolContract(meta map[string]any) (*toolContract, bool, error) {
	raw, ok := meta[toolContractKey]
	if !ok || raw == nil {
		return nil, false, nil
	}
	var data []byte
	switch value := raw.(type) {
	case json.RawMessage:
		data = value
	case map[string]any:
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, true, fmt.Errorf("编码契约失败: %w", err)
		}
		data = encoded
	case string:
		data = []byte(value)
	default:
		encoded, err := json.Marshal(value)
		if err != nil {
			return nil, true, fmt.Errorf("契约载体类型不支持: %T", raw)
		}
		data = encoded
	}
	var contract toolContract
	if err := json.Unmarshal(data, &contract); err != nil {
		return nil, true, fmt.Errorf("解析契约失败: %w", err)
	}
	if err := validateToolContractShape(&contract); err != nil {
		return nil, true, err
	}
	return &contract, true, nil
}

// validateToolContractShape 校验契约自身字段（§2 约束中不依赖其他工具的部分）。
func validateToolContractShape(c *toolContract) error {
	if c.Version != 1 {
		return fmt.Errorf("契约版本 %d 不受支持，仅支持 version 1", c.Version)
	}
	if c.Preflight != nil {
		p := c.Preflight
		if p.Type != contractPreflightType {
			return fmt.Errorf("preflight.type %q 不受支持，仅支持 %q", p.Type, contractPreflightType)
		}
		if strings.TrimSpace(p.ListTool) == "" || strings.TrimSpace(p.ArgField) == "" || strings.TrimSpace(p.NameField) == "" {
			return fmt.Errorf("preflight 缺少 listTool/argField/nameField")
		}
		if p.OnAmbiguous != "" && p.OnAmbiguous != contractOnAmbiguous {
			return fmt.Errorf("preflight.onAmbiguous %q 不受支持，仅支持 %q", p.OnAmbiguous, contractOnAmbiguous)
		}
		if p.OnMiss != "" && p.OnMiss != contractOnMiss {
			return fmt.Errorf("preflight.onMiss %q 不受支持，仅支持 %q", p.OnMiss, contractOnMiss)
		}
	}
	if c.Verify != nil {
		v := c.Verify
		if strings.TrimSpace(v.ReadTool) == "" || strings.TrimSpace(v.StateField) == "" {
			return fmt.Errorf("verify 缺少 readTool/stateField")
		}
		if len(v.KeyMap) == 0 {
			return fmt.Errorf("verify.keyMap 不能为空")
		}
		if strings.TrimSpace(v.Expect.Arg) == "" || strings.TrimSpace(v.Expect.TrueValue) == "" || strings.TrimSpace(v.Expect.FalseValue) == "" {
			return fmt.Errorf("verify.expect 缺少 arg/trueValue/falseValue")
		}
		if len(v.RetryDelaysMS) == 0 {
			v.RetryDelaysMS = []int{defaultVerifyRetryDelays}
		}
	}
	return nil
}

// contractFor 返回工具的契约；引用完整性（listTool/readTool 同服务器且只读、
// expect.arg 在输入参数中）在这里校验，失败返回错误，调用方按“无契约”降级并告警。
func (m *mcpManager) contractFor(binding mcpBinding) (*toolContract, error) {
	c := binding.contract
	if c == nil {
		return nil, fmt.Errorf("工具未声明契约")
	}
	if c.Preflight != nil {
		list, ok := m.lookupOriginal(binding.info.Server, c.Preflight.ListTool)
		if !ok {
			return nil, fmt.Errorf("契约 listTool %q 不在同服务器工具列表中", c.Preflight.ListTool)
		}
		if !list.info.ReadOnly {
			return nil, fmt.Errorf("契约 listTool %q 未声明只读", c.Preflight.ListTool)
		}
	}
	if c.Verify != nil {
		read, ok := m.lookupOriginal(binding.info.Server, c.Verify.ReadTool)
		if !ok {
			return nil, fmt.Errorf("契约 readTool %q 不在同服务器工具列表中", c.Verify.ReadTool)
		}
		if !read.info.ReadOnly {
			return nil, fmt.Errorf("契约 readTool %q 未声明只读", c.Verify.ReadTool)
		}
		if binding.info.InputSchema != nil {
			if !schemaHasProperty(binding.info.InputSchema, c.Verify.Expect.Arg) {
				return nil, fmt.Errorf("verify.expect.arg %q 不在工具输入参数中", c.Verify.Expect.Arg)
			}
		}
	}
	return c, nil
}

func schemaHasProperty(schema any, property string) bool {
	if raw, ok := schema.(json.RawMessage); ok {
		var v any
		if json.Unmarshal(raw, &v) == nil {
			schema = v
		}
	}
	m, ok := schema.(map[string]any)
	if !ok {
		return false
	}
	props, ok := m["properties"].(map[string]any)
	if !ok {
		return false
	}
	_, ok = props[property]
	return ok
}

func (m *mcpManager) lookupOriginal(server, original string) (mcpBinding, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, tool := range m.tools {
		if tool.Server == server && tool.Original == original {
			binding, ok := m.bindings[tool.Name]
			return binding, ok
		}
	}
	return mcpBinding{}, false
}

type entityCacheEntry struct {
	entities []contractEntity
	result   string
	expires  time.Time
}

func (m *mcpManager) cachedEntities(server string) ([]contractEntity, string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, ok := m.entityCache[server]
	if !ok || !time.Now().Before(entry.expires) {
		return nil, "", false
	}
	return entry.entities, entry.result, true
}

func (m *mcpManager) cacheEntities(server string, entities []contractEntity, result string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entityCache[server] = entityCacheEntry{entities: entities, result: result, expires: time.Now().Add(entityCacheTTL)}
}

func (m *mcpManager) clearEntityCache(server string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entityCache, server)
}

// preflightCheck 是通用 preflight 引擎的结论。
type preflightCheck struct {
	Checked    bool
	Matches    bool
	Ambiguous  bool
	Candidates []string
	// All 非空表示用户要求操作全部匹配实体且契约允许 fanOut，
	// 值为全部匹配实体的规范名；此时 Ambiguous 必须为 false。
	All       []string
	Available []string
	List      ToolInfo
	Result    string
	// EntityJSON 是按契约字段白名单脱敏后的实体清单（规范名+别名），
	// 供 LLM 消费；原始列表结果中的引脚、ID 等技术字段不进入对话。
	EntityJSON string
}

// sanitizeEntityResult 把列表原始结果收敛为契约字段白名单内的
// 规范名与别名，避免技术字段（如 GPIO 编号）进入对话后被朗读。
// 实体收集失败时回退原始结果，保证消息仍可用。
func sanitizeEntityResult(result, nameField string, aliasFields []string) string {
	entities := contractEntitiesFromList(result, nameField, aliasFields)
	if len(entities) == 0 {
		return result
	}
	items := make([]map[string]any, 0, len(entities))
	for _, entity := range entities {
		item := map[string]any{nameField: entity.Name}
		if len(entity.Aliases) > 0 {
			item["alias"] = entity.Aliases
		}
		items = append(items, item)
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return result
	}
	return string(raw)
}

// preflightEntities 是 §3.1 的通用 preflight 引擎：
// 契约未声明 preflight 时返回零值（Checked=false，跳过）。
func (a *App) preflightEntities(ctx context.Context, mgr *mcpManager, target mcpBinding, args map[string]any, userText string) (preflightCheck, error) {
	contract, err := mgr.contractFor(target)
	if err != nil {
		if target.contract != nil {
			a.logFor(ctx, "error", fmt.Sprintf("MCP 工具 %s 的契约无效，按无契约处理: %v", target.info.Name, err))
		}
		return preflightCheck{}, nil
	}
	p := contract.Preflight
	if p == nil {
		return preflightCheck{}, nil
	}
	list, ok := mgr.lookupOriginal(target.info.Server, p.ListTool)
	if !ok {
		return preflightCheck{}, fmt.Errorf("MCP 工具 %s 所属服务器未提供契约要求的列表工具 %s，操作未执行", target.info.Name, p.ListTool)
	}
	if !list.info.ReadOnly {
		return preflightCheck{}, fmt.Errorf("列表工具 %s 未声明只读，无法安全查询实体列表", list.info.Name)
	}

	var entities []contractEntity
	var result string
	if cached, cachedResult, fresh := mgr.cachedEntities(target.info.Server); fresh {
		entities, result = cached, cachedResult
	} else {
		a.mu.Lock()
		a.intent.Phase = "calling"
		a.mu.Unlock()
		a.broadcast()
		a.logFor(ctx, "intent", fmt.Sprintf("查询 %s 获取实体列表", list.info.Name))
		listResult, isErr, err := mgr.Call(ctx, list.info.Name, map[string]any{})
		if err != nil {
			a.setIntentTools(mgr.Tools())
			return preflightCheck{}, fmt.Errorf("查询实体列表失败: %w", err)
		}
		if isErr {
			return preflightCheck{}, fmt.Errorf("查询实体列表失败: %s", clipText(listResult, 300))
		}
		a.logFor(ctx, "tool", fmt.Sprintf("%s 查询完成：%s", list.info.Name, clipText(listResult, 400)))
		entities = contractEntitiesFromList(listResult, p.NameField, p.AliasFields)
		result = listResult
		mgr.cacheEntities(target.info.Server, entities, result)
	}

	check := preflightCheck{Checked: true, List: list.info, Result: result, Available: entityNames(entities)}
	check.EntityJSON = sanitizeEntityResult(result, p.NameField, p.AliasFields)
	name, _ := args[p.ArgField].(string)
	if len(entities) == 0 {
		check.Matches = false
		return check, nil
	}
	if (strings.TrimSpace(userText) == "" || confirmationResponse(userText) == 1) && entityNameInList(entities, name) {
		check.Matches = true
		return check, nil
	}
	matches := entitiesMatchingText(entities, userText)
	if len(matches) == 0 && strings.TrimSpace(name) != "" {
		// 用户当前一句是确认语等原因导致原话匹配不到时，退回用模型提供的名称做一次模糊匹配。
		matches = entitiesMatchingText(entities, name)
	}
	if len(matches) > 1 {
		if wantsAllDevices(userText) && p.FanOut {
			// 用户要求操作所有匹配实体：模型给出精确名称时放行本次调用，
			// 由模型对每个实体分别调用一次；名称不精确时通过提示让模型逐台执行。
			check.Ambiguous = false
			check.All = entityNames(matches)
			check.Matches = entityNameInList(entities, name)
			return check, nil
		}
		check.Matches = false
		check.Ambiguous = true
		check.Candidates = entityNames(matches)
		return check, nil
	}
	if len(matches) == 1 {
		if matches[0].Name != "" {
			args[p.ArgField] = matches[0].Name
			check.Matches = true
			a.logFor(ctx, "intent", fmt.Sprintf("根据实体列表将 %s 匹配为 %q", p.ArgField, matches[0].Name))
		}
	}
	return check, nil
}

func entityNameInList(entities []contractEntity, name string) bool {
	for _, entity := range entities {
		if entity.Name == name {
			return true
		}
	}
	return false
}

// preflightCheckMessage 是 preflight 未通过时交给 LLM 的通用提示措辞。
// name 是模型在 argField 中提供的原始名称。
func preflightCheckMessage(argField, name string, check preflightCheck) string {
	if len(check.All) > 0 {
		return fmt.Sprintf("用户要求控制所有匹配的实体：%s。请对其中每个实体分别调用一次工具（每次的 %s 使用该实体的精确名称），不要只操作其中一个，也不要再向用户询问选择哪一个。", strings.Join(check.All, "、"), argField)
	}
	if check.Ambiguous {
		return fmt.Sprintf("系统已查询实体列表，用户描述同时匹配多个实体：%s。暂未执行操作。必须先让用户从候选中选择一个，不得自行决定或调用实体工具。", strings.Join(check.Candidates, "、"))
	}
	available := check.Available
	if len(available) > 0 {
		return fmt.Sprintf("系统已查询实体列表，但无法唯一匹配用户提到的实体（模型提供的 %s：%q），因此没有执行操作。列表中的可用名称：%s。只可从中选用精确名称；找不到对应实体或仍不确定时，向用户澄清。", argField, name, strings.Join(available, "、"))
	}
	return fmt.Sprintf("系统已查询实体列表，但无法唯一匹配用户提到的实体（模型提供的 %s：%q），因此没有执行操作。只可从列表结果中选用精确名称；找不到对应实体或仍不确定时，向用户澄清。", argField, name)
}

const (
	verifyPassed  = "passed"
	verifyFailed  = "failed"
	verifyUnknown = "unknown"
)

// verifyOutcome 是 §3.2 的验证结论；结论作为附加消息进入对话，LLM 只措辞不判定。
type verifyOutcome struct {
	Status  string
	Message string
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// stateFieldValue 按点分嵌套路径从回读结果 JSON 中取状态值。
func stateFieldValue(result, path string) (string, bool) {
	var data any
	if err := json.Unmarshal([]byte(result), &data); err != nil {
		return "", false
	}
	current := data
	for _, part := range strings.Split(path, ".") {
		obj, ok := current.(map[string]any)
		if !ok {
			return "", false
		}
		current, ok = obj[part]
		if !ok {
			return "", false
		}
	}
	switch value := current.(type) {
	case string:
		return value, true
	case bool:
		if value {
			return "true", true
		}
		return "false", true
	case float64:
		return strings.TrimSuffix(fmt.Sprintf("%v", value), ".0"), true
	default:
		return "", false
	}
}

// expectedStateValue 从本工具参数推导期望状态值（布尔按 trueValue/falseValue 映射）。
func expectedStateValue(expect contractExpect, args map[string]any) (string, bool) {
	raw, ok := args[expect.Arg]
	if !ok {
		return "", false
	}
	switch value := raw.(type) {
	case bool:
		if value {
			return expect.TrueValue, true
		}
		return expect.FalseValue, true
	case string:
		if strings.EqualFold(value, "true") {
			return expect.TrueValue, true
		}
		if strings.EqualFold(value, "false") {
			return expect.FalseValue, true
		}
		return value, true
	default:
		return "", false
	}
}

// verifyToolEffect 是 §3.2 的通用 verify 引擎：
// 工具成功返回后按 retryDelaysMS 延迟回读，返回通过/失败/状态未知三种结论。
// target 是刚被调用的工具绑定；回读工具与它同服务器（contractFor 已校验）。
func (a *App) verifyToolEffect(ctx context.Context, mgr *mcpManager, target mcpBinding, contract *toolContract, args map[string]any) verifyOutcome {
	if contract == nil || contract.Verify == nil {
		return verifyOutcome{Status: verifyPassed, Message: ""}
	}
	v := contract.Verify
	read, ok := mgr.lookupOriginal(target.info.Server, v.ReadTool)
	if !ok {
		return verifyOutcome{Status: verifyUnknown, Message: verifyUnknownMessage}
	}
	expected, ok := expectedStateValue(v.Expect, args)
	if !ok {
		return verifyOutcome{Status: verifyUnknown, Message: verifyUnknownMessage}
	}
	readArgs := make(map[string]any, len(v.KeyMap))
	for argKey, readKey := range v.KeyMap {
		if value, present := args[argKey]; present {
			readArgs[readKey] = value
		}
	}
	a.mu.Lock()
	a.intent.Phase = "calling"
	a.mu.Unlock()
	a.broadcast()
	for _, delayMS := range v.RetryDelaysMS {
		if !sleepContext(ctx, time.Duration(delayMS)*time.Millisecond) {
			return verifyOutcome{Status: verifyUnknown, Message: verifyUnknownMessage}
		}
		out, isErr, err := mgr.Call(ctx, read.info.Name, readArgs)
		if err != nil || isErr {
			a.logFor(ctx, "error", fmt.Sprintf("回读工具 %s 调用失败，执行状态未确认: %v", read.info.Name, err))
			return verifyOutcome{Status: verifyUnknown, Message: verifyUnknownMessage}
		}
		state, found := stateFieldValue(out, v.StateField)
		if found && strings.EqualFold(strings.TrimSpace(state), strings.TrimSpace(expected)) {
			return verifyOutcome{Status: verifyPassed, Message: "系统已自动回读验证：状态与预期一致。"}
		}
	}
	return verifyOutcome{
		Status:  verifyFailed,
		Message: fmt.Sprintf("系统自动回读验证失败：当前状态与预期 %q 不一致，本次操作未生效。最终结论以系统验证结果为准，必须明确告知用户操作未生效并建议人工检查，不得宣称成功。", expected),
	}
}

const verifyUnknownMessage = "系统自动回读验证无法确认执行状态。必须明确告知用户执行状态未确认并建议人工检查，不得宣称成功。"

// setActiveMCP 记录当前意图 worker 正在使用的 MCP 管理器，
// 供语音纠错等意图 worker 之外的路径读取实体缓存。
func (a *App) setActiveMCP(mgr *mcpManager) {
	a.mu.Lock()
	a.activeMCP = mgr
	a.mu.Unlock()
}

// entityNameCandidates 返回各服务器实体缓存中的规范名与别名（TTL 内），
// 总长度上限 maxRunes（rune 数）。
func (a *App) entityNameCandidates(maxRunes int) []string {
	a.mu.Lock()
	mgr := a.activeMCP
	a.mu.Unlock()
	if mgr == nil {
		return nil
	}
	return mgr.CachedEntityNames(maxRunes)
}
