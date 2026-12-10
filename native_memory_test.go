package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeDialogueTenthTurnRequiresUpdate(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"<speak>你好。</speak>"}}]}`)
	}))
	defer server.Close()
	cfg := defaultConfig()
	cfg.LLMURL, cfg.MemoryEnabled = server.URL, true
	app := newApp(cfg, filepath.Join(t.TempDir(), "settings.json"))
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 1)
	for id := int64(1); id <= 9; id++ {
		if err := app.memory.commit(emptyMemory, memoryTurn{ID: id, User: "你好", Assistant: "你好"}, false, 0); err != nil {
			t.Fatal(err)
		}
	}
	app.runNativeIntentDialogue(context.Background(), newLLMClient(cfg), newMCPManager(), cfg, "你好", &nativeDialogue{})
	got, err := app.memory.load("")
	if err != nil || got.Turn != 9 {
		t.Fatalf("turn = %d, error = %v", got.Turn, err)
	}
	if spoken := <-app.voicePrompts; strings.Contains(spoken.text, "你好") {
		t.Fatalf("invalid response was spoken: %q", spoken.text)
	}
}

func TestNativeForgetRequiresConfirmationAndClearsHistory(t *testing.T) {
	cfg := defaultConfig()
	cfg.MemoryEnabled = true
	app := newApp(cfg, filepath.Join(t.TempDir(), "settings.json"))
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 2)
	if err := app.memory.commit("[摘要]\n- 无\n[事实]\n- 用户喜欢绿茶\n[偏好]\n- 无\n[任务]\n- 无", memoryTurn{ID: 1, User: "喜欢绿茶", Assistant: "好的"}, false, 0); err != nil {
		t.Fatal(err)
	}

	dialogue := &nativeDialogue{}
	app.runNativeIntentDialogue(context.Background(), nil, newMCPManager(), cfg, "忘记绿茶", dialogue)
	if !dialogue.pendingForget {
		t.Fatal("forget request was not confirmed")
	}
	if question := <-app.voicePrompts; !question.waitForReply {
		t.Fatal("forget confirmation did not wait for reply")
	}
	before, err := app.memory.load("绿茶")
	// 旧版 [事实] 节在首次提交时迁移为原子事实；确认前事实必须原样保留。
	if err != nil || before.Turn != 2 || len(before.Facts) != 1 || !strings.Contains(before.Facts[0].Text, "绿茶") {
		t.Fatalf("memory changed before confirmation: %+v, %v", before, err)
	}
	app.runNativeIntentDialogue(context.Background(), nil, newMCPManager(), cfg, "确认", dialogue)
	after, err := app.memory.load("绿茶")
	if err != nil || after.Memory != emptyMemory || after.Turn != 3 || len(after.Recent) != 0 || len(after.Related) != 0 || len(after.Facts) != 0 {
		t.Fatalf("memory not cleared: %+v, %v", after, err)
	}
	if result := <-app.voicePrompts; !strings.Contains(result.text, "已清空") {
		t.Fatalf("unexpected confirmation: %s", result.text)
	}
}

func TestForgetRequestDetection(t *testing.T) {
	for _, text := range []string{"请把我的生日忘掉", "忘记绿茶", "请删除记忆"} {
		if !isForgetRequest(text) {
			t.Errorf("missed forget request %q", text)
		}
	}
	if isForgetRequest("我忘记密码了") {
		t.Fatal("mistook user forgetting something for a deletion request")
	}
}

func TestNativeDialoguePersistsMemoryAddFacts(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"<speak>记下了。</speak><memory_add>用户喜欢绿茶</memory_add>"}}]}`)
	}))
	defer server.Close()
	cfg := defaultConfig()
	cfg.LLMURL, cfg.MemoryEnabled = server.URL, true
	app := newApp(cfg, filepath.Join(t.TempDir(), "settings.json"))
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 1)

	app.runNativeIntentDialogue(context.Background(), newLLMClient(cfg), newMCPManager(), cfg, "我喜欢喝绿茶", &nativeDialogue{})
	got, err := app.memory.load("绿茶")
	if err != nil {
		t.Fatal(err)
	}
	if got.Turn != 1 {
		t.Fatalf("turn = %d, want 1", got.Turn)
	}
	if len(got.Facts) != 1 || got.Facts[0].Text != "用户喜欢绿茶" || got.Facts[0].At == "" {
		t.Fatalf("facts = %+v, want persisted atomic fact", got.Facts)
	}
	if got.Memory != emptyMemory {
		t.Fatalf("memory body changed unexpectedly: %q", got.Memory)
	}
}
