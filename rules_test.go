package main

import "testing"

func TestMatchIntentRules(t *testing.T) {
	tools := []ToolInfo{{Name: "home__turn_on", Server: "home", Original: "turn_on"}}
	rules := []IntentRule{{
		Name:     "开客厅灯",
		Keywords: []string{"打开客厅灯", "开客厅灯"},
		Tool:     "home.turn_on",
		Args:     map[string]any{"entity_id": "light.living_room"},
	}}

	got, ok := matchIntentRules(rules, "请打开客厅灯。", tools)
	if !ok {
		t.Fatal("规则没有命中")
	}
	if got.Tool != "home__turn_on" {
		t.Fatalf("tool = %q", got.Tool)
	}
	if got.Keyword != "打开客厅灯" {
		t.Fatalf("keyword = %q", got.Keyword)
	}
	if got.Args["entity_id"] != "light.living_room" {
		t.Fatalf("args = %#v", got.Args)
	}
}

func TestMatchIntentRulesPlaceholders(t *testing.T) {
	tools := []ToolInfo{{Name: "web__search"}}
	rules := []IntentRule{{
		Keywords: []string{"搜索"},
		Tool:     "web__search",
		Args: map[string]any{
			"query": "{rest}",
			"full":  "{text}",
			"kw":    "{keyword}",
			"limit": 5,
		},
	}}

	got, ok := matchIntentRules(rules, "搜索 天气。", tools)
	if !ok {
		t.Fatal("规则没有命中")
	}
	if got.Args["query"] != "天气" {
		t.Fatalf("query = %#v", got.Args["query"])
	}
	if got.Args["full"] != "搜索 天气。" {
		t.Fatalf("full = %#v", got.Args["full"])
	}
	if got.Args["kw"] != "搜索" {
		t.Fatalf("kw = %#v", got.Args["kw"])
	}
	if got.Args["limit"] != 5 {
		t.Fatalf("limit = %#v", got.Args["limit"])
	}
}

func TestMatchIntentRulesCommand(t *testing.T) {
	rules := []IntentRule{{
		Name:        "查磁盘",
		Keywords:    []string{"查磁盘"},
		Command:     "df",
		CommandArgs: []string{"-h", "{rest}"},
	}}
	got, ok := matchIntentRules(rules, "查磁盘 根目录", nil)
	if !ok {
		t.Fatal("命令规则没有命中")
	}
	if got.Command != "df" {
		t.Fatalf("command = %q", got.Command)
	}
	if len(got.CommandArgs) != 2 || got.CommandArgs[0] != "-h" || got.CommandArgs[1] != "根目录" {
		t.Fatalf("commandArgs = %#v", got.CommandArgs)
	}
	if got.Tool != "" {
		t.Fatalf("命令规则不应带 tool: %q", got.Tool)
	}
}

func TestMatchIntentRulesSkipsUnavailable(t *testing.T) {
	tools := []ToolInfo{{Name: "ok__tool"}}
	rules := []IntentRule{
		{Keywords: []string{"开"}, Tool: "missing__tool"},
		{Keywords: []string{"开"}, Tool: "ok__tool", Disabled: true},
	}
	if _, ok := matchIntentRules(rules, "开灯", tools); ok {
		t.Fatal("不存在或停用的规则不应命中")
	}
}

func TestConfigNormalizeIntentMode(t *testing.T) {
	off := false
	on := true

	for _, tc := range []struct {
		name string
		cfg  Config
		want string
	}{
		{"旧版关闭", Config{LLMEnabled: &off}, intentModeOff},
		{"旧版开启", Config{LLMEnabled: &on}, intentModeHybrid},
		{"全新配置", Config{}, intentModeOff},
		{"已有模式", Config{IntentMode: intentModeLLM}, intentModeLLM},
	} {
		cfg := tc.cfg
		cfg.normalize()
		if cfg.IntentMode != tc.want {
			t.Errorf("%s: IntentMode = %q, want %q", tc.name, cfg.IntentMode, tc.want)
		}
		if cfg.LLMEnabled != nil {
			t.Errorf("%s: LLMEnabled 应被清空", tc.name)
		}
	}
}

func TestConfigValidateIntentRules(t *testing.T) {
	cfg := defaultConfig()
	cfg.IntentMode = intentModeRules

	cfg.IntentRules = []IntentRule{{Keywords: []string{"开"}}}
	if err := cfg.validate(); err == nil {
		t.Fatal("缺少 tool 时应报错")
	}

	cfg.IntentRules = []IntentRule{{Tool: "x", Keywords: []string{" "}}}
	if err := cfg.validate(); err == nil {
		t.Fatal("缺少 keywords 时应报错")
	}

	cfg.IntentRules = []IntentRule{{Tool: "x", Keywords: []string{"开"}}}
	if err := cfg.validate(); err != nil {
		t.Fatalf("有效规则不应报错: %v", err)
	}

	cfg.IntentRules = []IntentRule{{Tool: "", Keywords: nil, Disabled: true}}
	if err := cfg.validate(); err != nil {
		t.Fatalf("停用规则不应参与校验: %v", err)
	}

	cfg.IntentRules = []IntentRule{{Tool: "x", Command: "echo", Keywords: []string{"开"}}}
	if err := cfg.validate(); err == nil {
		t.Fatal("tool 和 command 同时填写应报错")
	}

	cfg.IntentRules = []IntentRule{{Command: "echo", Args: map[string]any{"a": 1}, Keywords: []string{"开"}}}
	if err := cfg.validate(); err == nil {
		t.Fatal("命令规则使用 args 应报错")
	}

	cfg.IntentRules = []IntentRule{{Command: "echo", CommandArgs: []string{"hi"}, Keywords: []string{"开"}}}
	if err := cfg.validate(); err != nil {
		t.Fatalf("有效命令规则不应报错: %v", err)
	}

	cfg.IntentRules = []IntentRule{{Command: "echo", TimeoutMS: maxCommandTimeoutMS + 1, Keywords: []string{"开"}}}
	if err := cfg.validate(); err == nil {
		t.Fatal("超时超过上限应报错")
	}
}

func TestConfigNormalizeCommandTimeout(t *testing.T) {
	cfg := defaultConfig()
	cfg.IntentRules = []IntentRule{{Command: "echo", Keywords: []string{"开"}}}
	cfg.normalize()
	if got := cfg.IntentRules[0].TimeoutMS; got != defaultCommandTimeoutMS {
		t.Fatalf("TimeoutMS = %d", got)
	}
}
