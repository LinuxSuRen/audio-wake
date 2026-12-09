package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode"
)

const (
	searchToolsName       = "search_tools"
	inspectToolName       = "inspect_tool"
	maxMCPTools           = 100_000
	maxToolSearchResults  = 64
	maxCatalogPrefixRunes = 32
)

type toolSearchItem struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type toolSearchPage struct {
	Results    []toolSearchItem `json:"results"`
	HasMore    bool             `json:"has_more"`
	NextOffset int              `json:"next_offset,omitempty"`
}

type toolInspection struct {
	Name          string `json:"name"`
	Title         string `json:"title,omitempty"`
	Description   string `json:"description"`
	Documentation string `json:"documentation,omitempty"`
	InputSchema   any    `json:"inputSchema"`
	OutputSchema  any    `json:"outputSchema,omitempty"`
}

type toolDiscovery struct {
	candidates map[string]struct{}
	inspected  map[string]ToolInfo
}

func isToolDiscoveryName(name string) bool {
	return name == searchToolsName || name == inspectToolName
}

func newToolDiscovery() *toolDiscovery {
	return &toolDiscovery{
		candidates: make(map[string]struct{}),
		inspected:  make(map[string]ToolInfo),
	}
}

func discoveryToolInfos() []ToolInfo {
	return []ToolInfo{
		{
			Name:        searchToolsName,
			Description: "按任务描述搜索 MCP 工具目录，只返回工具名称和简短描述。",
			Args:        "query（必填，搜索词），offset（可选，分页偏移）",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":  map[string]any{"type": "string", "minLength": 1},
					"offset": map[string]any{"type": "integer", "minimum": 0},
				},
				"required":             []string{"query"},
				"additionalProperties": false,
			},
		},
		{
			Name:        inspectToolName,
			Description: "读取一个已搜索到的 MCP 工具的完整输入/输出 schema 和文档。",
			Args:        "name（必填，search_tools 返回的工具名称）",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string", "minLength": 1},
				},
				"required":             []string{"name"},
				"additionalProperties": false,
			},
		},
	}
}

func (d *toolDiscovery) tools() []ToolInfo {
	tools := discoveryToolInfos()
	names := make([]string, 0, len(d.inspected))
	for name := range d.inspected {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		tools = append(tools, d.inspected[name])
	}
	return tools
}

func (d *toolDiscovery) call(mgr *mcpManager, name string, args map[string]any, limit int) (string, bool, error) {
	switch name {
	case searchToolsName:
		if err := validateToolArguments(discoveryToolInfos()[0], args); err != nil {
			return "", true, err
		}
		query := strings.TrimSpace(args["query"].(string))
		offset, err := discoveryOffset(args)
		if err != nil {
			return "", true, err
		}
		page, matches, err := mgr.searchTools(query, offset, limit)
		if err != nil {
			return "", true, err
		}
		for _, match := range matches {
			d.candidates[match.Name] = struct{}{}
		}
		result, err := json.Marshal(page)
		return string(result), true, err
	case inspectToolName:
		if err := validateToolArguments(discoveryToolInfos()[1], args); err != nil {
			return "", true, err
		}
		name := strings.TrimSpace(args["name"].(string))
		if _, ok := d.candidates[name]; !ok {
			return "", true, fmt.Errorf("工具 %q 尚未由 search_tools 搜索到，请先搜索", name)
		}
		binding, ok := mgr.Lookup(name)
		if !ok {
			return "", true, fmt.Errorf("工具 %q 当前不可用", name)
		}
		if binding.info.InputSchema == nil {
			return "", true, fmt.Errorf("工具 %q 未提供 input schema，无法安全调用", name)
		}
		d.inspected[name] = binding.info
		result, err := json.Marshal(toolInspection{
			Name:          binding.info.Name,
			Title:         binding.info.Title,
			Description:   binding.info.Description,
			Documentation: binding.info.Documentation,
			InputSchema:   binding.info.InputSchema,
			OutputSchema:  binding.info.OutputSchema,
		})
		return string(result), true, err
	default:
		return "", false, nil
	}
}

func (m *mcpManager) searchTools(query string, offset, limit int) (toolSearchPage, []ToolInfo, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return toolSearchPage{}, nil, fmt.Errorf("搜索词不能为空")
	}
	if offset < 0 {
		return toolSearchPage{}, nil, fmt.Errorf("分页偏移不能小于零")
	}
	if limit < 1 {
		limit = defaultLLMMaxTools
	}
	limit = min(limit, maxToolSearchResults)

	type scoredTool struct {
		info  ToolInfo
		score int
	}
	queryNorm := normalizeIntentText(query)
	if queryNorm == "" {
		return toolSearchPage{}, nil, fmt.Errorf("搜索词不能只包含空白或标点")
	}
	queryTerms := catalogTerms(query)
	m.mu.Lock()
	candidateNames := make(map[string]struct{})
	for term := range queryTerms {
		for name := range m.searchIndex[term] {
			candidateNames[name] = struct{}{}
		}
	}
	catalog := make([]ToolInfo, 0, len(candidateNames))
	for name := range candidateNames {
		if binding, ok := m.bindings[name]; ok {
			catalog = append(catalog, binding.info)
		}
	}
	m.mu.Unlock()
	matches := make([]scoredTool, 0)
	for _, tool := range catalog {
		score := scoreCatalogTool(queryNorm, queryTerms, tool)
		if score > 0 {
			matches = append(matches, scoredTool{info: tool, score: score})
		}
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].score == matches[j].score {
			return matches[i].info.Name < matches[j].info.Name
		}
		return matches[i].score > matches[j].score
	})
	if offset >= len(matches) {
		return toolSearchPage{Results: []toolSearchItem{}}, nil, nil
	}
	end := len(matches)
	if limit < end-offset {
		end = offset + limit
	}
	page := toolSearchPage{
		Results: make([]toolSearchItem, 0, end-offset),
		HasMore: end < len(matches),
	}
	if page.HasMore {
		page.NextOffset = end
	}
	selected := make([]ToolInfo, 0, end-offset)
	for _, match := range matches[offset:end] {
		page.Results = append(page.Results, toolSearchItem{
			Name:        match.info.Name,
			Description: match.info.Description,
		})
		selected = append(selected, match.info)
	}
	return page, selected, nil
}

func (m *mcpManager) indexToolLocked(tool ToolInfo) {
	if m.searchIndex == nil {
		m.searchIndex = make(map[string]map[string]struct{})
	}
	text := strings.Join([]string{tool.Name, tool.Title, tool.Description, tool.Documentation, tool.Args}, " ")
	for term := range catalogTerms(text) {
		if m.searchIndex[term] == nil {
			m.searchIndex[term] = make(map[string]struct{})
		}
		m.searchIndex[term][tool.Name] = struct{}{}
	}
}

func (m *mcpManager) rebuildSearchIndexLocked() {
	m.searchIndex = make(map[string]map[string]struct{})
	for _, tool := range m.tools {
		m.indexToolLocked(tool)
	}
}

func scoreCatalogTool(query string, queryTerms map[string]struct{}, tool ToolInfo) int {
	name := normalizeIntentText(strings.Join([]string{tool.Name, tool.Title}, " "))
	details := normalizeIntentText(strings.Join([]string{tool.Description, tool.Documentation, tool.Args}, " "))
	score := 0
	switch {
	case strings.Contains(name, query):
		score += 1000 + len([]rune(query))
	case strings.Contains(details, query):
		score += 500 + len([]rune(query))
	}
	nameTerms := catalogTerms(strings.Join([]string{tool.Name, tool.Title}, " "))
	detailTerms := catalogTerms(strings.Join([]string{tool.Description, tool.Documentation, tool.Args}, " "))
	matched := 0
	for term := range queryTerms {
		if _, ok := nameTerms[term]; ok {
			score += 200
			matched++
		} else if _, ok := detailTerms[term]; ok {
			score += 100
			matched++
		}
	}
	if matched == len(queryTerms) && matched > 0 {
		score += 100
	}
	return score
}

func catalogTerms(text string) map[string]struct{} {
	terms := make(map[string]struct{})
	runes := []rune(strings.ToLower(text))
	for i := 0; i < len(runes); {
		if unicode.Is(unicode.Han, runes[i]) {
			start := i
			for i < len(runes) && unicode.Is(unicode.Han, runes[i]) {
				i++
			}
			if i-start == 1 {
				terms[string(runes[start:i])] = struct{}{}
			}
			for j := start; j+1 < i; j++ {
				terms[string(runes[j:j+2])] = struct{}{}
			}
			for j := start; j < i; j++ {
				terms[string(runes[j])] = struct{}{}
			}
			continue
		}
		if unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i]) {
			start := i
			for i < len(runes) && !unicode.Is(unicode.Han, runes[i]) &&
				(unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i])) {
				i++
			}
			terms[string(runes[start:i])] = struct{}{}
			for end := start + 3; end < min(i, start+maxCatalogPrefixRunes); end++ {
				terms[string(runes[start:end])] = struct{}{}
			}
			continue
		}
		i++
	}
	return terms
}

func discoveryOffset(args map[string]any) (int, error) {
	value, ok := args["offset"]
	if !ok {
		return 0, nil
	}
	switch value := value.(type) {
	case float64:
		offset := int(value)
		maxInt := int(^uint(0) >> 1)
		if value < 0 || value > float64(maxInt) || float64(offset) != value {
			return 0, fmt.Errorf("分页偏移必须是非负整数")
		}
		return offset, nil
	case int:
		if value < 0 {
			return 0, fmt.Errorf("分页偏移必须是非负整数")
		}
		return value, nil
	default:
		return 0, fmt.Errorf("分页偏移必须是整数")
	}
}
