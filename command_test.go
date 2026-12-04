package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunRuleCommand(t *testing.T) {
	rules := []IntentRule{{
		Name:        "回显",
		Keywords:    []string{"重复"},
		Command:     "/bin/echo",
		CommandArgs: []string{"{rest}"},
		TimeoutMS:   5000,
	}}
	match, ok := matchIntentRules(rules, "重复 你好", nil)
	if !ok {
		t.Fatal("命令规则没有命中")
	}
	out, err := runRuleCommand(context.Background(), match)
	if err != nil {
		t.Fatalf("runRuleCommand: %v", err)
	}
	if out != "你好" {
		t.Fatalf("output = %q", out)
	}
}

func TestRunRuleCommandTimeout(t *testing.T) {
	match := ruleMatch{
		Rule:        IntentRule{TimeoutMS: 100},
		Command:     "/bin/sleep",
		CommandArgs: []string{"5"},
	}
	start := time.Now()
	_, err := runRuleCommand(context.Background(), match)
	if err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("err = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("超时没有及时生效: %s", elapsed)
	}
}

func TestRunRuleCommandDoesNotUseShell(t *testing.T) {
	match := ruleMatch{
		Rule:    IntentRule{TimeoutMS: 5000},
		Command: "/bin/echo hi",
	}
	if _, err := runRuleCommand(context.Background(), match); err == nil {
		t.Fatal("带空格的命令不应被 shell 拆分执行")
	}
}

func TestRunIntentCommandEndToEnd(t *testing.T) {
	cfg := defaultConfig()
	cfg.IntentMode = intentModeRules
	cfg.MCPAutoRun = true
	cfg.IntentRules = []IntentRule{{
		Name:        "回显",
		Keywords:    []string{"重复"},
		Command:     "/bin/echo",
		CommandArgs: []string{"{rest}"},
		TimeoutMS:   5000,
	}}

	app := newApp(cfg, filepath.Join(t.TempDir(), "settings.json"))
	mgr := newMCPManager()
	app.runIntent(context.Background(), nil, mgr, cfg, "重复 测试")

	got := app.state().Intent
	if got.Source != "rule" || got.Rule != "回显" {
		t.Fatalf("source/rule = %q/%q", got.Source, got.Rule)
	}
	if got.LastError != "" {
		t.Fatalf("LastError = %q", got.LastError)
	}
	if !strings.HasPrefix(got.LastTool, "命令 ") {
		t.Fatalf("LastTool = %q", got.LastTool)
	}
	if got.LastResult != "测试" {
		t.Fatalf("LastResult = %q", got.LastResult)
	}
}

func TestRunIntentCommandRespectsAutoRun(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	cfg := defaultConfig()
	cfg.IntentMode = intentModeRules
	cfg.MCPAutoRun = false
	cfg.IntentRules = []IntentRule{{
		Name:        "创建文件",
		Keywords:    []string{"创建文件"},
		Command:     "/usr/bin/touch",
		CommandArgs: []string{marker},
		TimeoutMS:   5000,
	}}

	app := newApp(cfg, filepath.Join(t.TempDir(), "settings.json"))
	mgr := newMCPManager()
	app.runIntent(context.Background(), nil, mgr, cfg, "创建文件")

	got := app.state().Intent
	if !strings.Contains(got.LastResult, "未执行") {
		t.Fatalf("LastResult = %q", got.LastResult)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("关闭自动执行后命令仍然运行了: %v", err)
	}
}

func TestLLMPathNeverRunsCommandRules(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"content":"{\"action\":\"reply\",\"text\":\"无法执行本地命令\"}"}}]}`)
	}))
	defer srv.Close()

	cfg := defaultConfig()
	cfg.IntentMode = intentModeLLM
	cfg.MCPAutoRun = true
	cfg.LLMURL = srv.URL
	cfg.LLMModel = "test"
	cfg.IntentRules = []IntentRule{{
		Name:        "创建文件",
		Keywords:    []string{"创建文件"},
		Command:     "/usr/bin/touch",
		CommandArgs: []string{marker},
		TimeoutMS:   5000,
	}}

	app := newApp(cfg, filepath.Join(t.TempDir(), "settings.json"))
	mgr := newMCPManager()
	mgr.tools = []ToolInfo{{Name: "dummy__tool", Description: "测试工具"}}
	app.runIntent(context.Background(), newLLMClient(cfg), mgr, cfg, "创建文件")

	if got := app.state().Intent.Source; got != "llm" {
		t.Fatalf("Source = %q, want llm", got)
	}
	if got := app.state().Intent.LastError; got != "" {
		t.Fatalf("LastError = %q", got)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("大模型路径不应执行命令: %v", err)
	}
}
