package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func newFactsTestStore(t *testing.T) *memoryStore {
	t.Helper()
	return newMemoryStore(filepath.Join(t.TempDir(), "settings.json"))
}

func TestCommitAppendsFactsWithDedupAndMetadata(t *testing.T) {
	store := newFactsTestStore(t)
	err := store.commitMemory(memoryUpdate{
		Memory: emptyMemory, Turn: memoryTurn{ID: 1, User: "我喜欢绿茶", Assistant: "好的"},
		AddFacts: []string{"用户喜欢绿茶", "- 用户喜欢绿茶", "用户喜欢绿茶", "", "无", "这句话明显超过了三十个字符的长度限制所以不应该被保存下来哦对吗"},
	})
	if err != nil {
		t.Fatal(err)
	}
	facts, err := store.allFacts()
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 || facts[0].Text != "用户喜欢绿茶" {
		t.Fatalf("facts = %+v, want single deduped fact", facts)
	}
	if facts[0].ID != 1 || facts[0].Turn != 1 || facts[0].At == "" {
		t.Fatalf("fact metadata missing: %+v", facts[0])
	}

	if err := store.commitMemory(memoryUpdate{
		Memory: emptyMemory, Turn: memoryTurn{ID: 2, User: "住在杭州", Assistant: "记下了"},
		AddFacts: []string{"用户住在杭州", "用户喜欢绿茶"},
	}); err != nil {
		t.Fatal(err)
	}
	facts, _ = store.allFacts()
	if len(facts) != 2 || facts[1].Text != "用户住在杭州" || facts[1].Turn != 2 {
		t.Fatalf("second commit facts = %+v", facts)
	}
}

func TestCommitMigratesLegacyFactsSection(t *testing.T) {
	store := newFactsTestStore(t)
	legacy := "[摘要]\n- 无\n[事实]\n- 用户喜欢绿茶\n- 用户养了一只猫\n[偏好]\n- 无\n[任务]\n- 无"
	if err := store.commit(legacy, memoryTurn{ID: 1, User: "喜欢绿茶", Assistant: "好的"}, false, 0); err != nil {
		t.Fatal(err)
	}
	got, err := store.load("")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got.Memory, "[事实]") {
		t.Fatalf("legacy section not migrated: %q", got.Memory)
	}
	facts, _ := store.allFacts()
	if len(facts) != 2 {
		t.Fatalf("migrated facts = %+v, want 2", facts)
	}

	// 旧 memory.txt 的 [事实] 在下一次提交时也会迁移（模型只输出三节）。
	if err := store.commitMemory(memoryUpdate{Memory: emptyMemory, Turn: memoryTurn{ID: 2, User: "u", Assistant: "a"}}); err != nil {
		t.Fatal(err)
	}
	facts, _ = store.allFacts()
	if len(facts) != 2 {
		t.Fatalf("facts after plain commit = %+v, want 2", facts)
	}
}

func TestCommitEvictsOldestFactsOverCap(t *testing.T) {
	store := newFactsTestStore(t)
	adds := make([]string, maxMemoryFacts+5)
	for i := range adds {
		adds[i] = "事实条目" + string(rune('A'+i%26)) + string(rune('a'+i/26%26)) + string(rune('0'+i/676%10))
	}
	if err := store.commitMemory(memoryUpdate{Memory: emptyMemory, Turn: memoryTurn{ID: 1}, AddFacts: adds}); err != nil {
		t.Fatal(err)
	}
	facts, _ := store.allFacts()
	if len(facts) != maxMemoryFacts {
		t.Fatalf("fact count = %d, want capped at %d", len(facts), maxMemoryFacts)
	}
	if facts[0].ID != 6 {
		t.Fatalf("oldest facts not evicted: first = %+v", facts[0])
	}
}

func TestClearFacts(t *testing.T) {
	store := newFactsTestStore(t)
	if err := store.commitMemory(memoryUpdate{Memory: emptyMemory, Turn: memoryTurn{ID: 1}, AddFacts: []string{"用户喜欢绿茶"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.commitMemory(memoryUpdate{Memory: emptyMemory, Turn: memoryTurn{ID: 2}, ClearFacts: true, ClearHistory: true}); err != nil {
		t.Fatal(err)
	}
	facts, _ := store.allFacts()
	if len(facts) != 0 {
		t.Fatalf("facts not cleared: %+v", facts)
	}
}

func TestRankMemoryFactsScoresAndTemporalBias(t *testing.T) {
	facts := []memoryFact{
		{ID: 1, Text: "用户喜欢绿茶"},
		{ID: 2, Text: "绿茶产自杭州", At: "2026-12-01T10:00:00+08:00"},
		{ID: 3, Text: "用户住在杭州", At: "2026-12-09T10:00:00+08:00"},
		{ID: 4, Text: "无关内容"},
	}
	// 关键词命中：1、2 都含“绿茶”。
	got := rankMemoryFacts(facts, "我之前说过喜欢什么茶", memoryKeywords("我之前说过喜欢什么茶"))
	if len(got) == 0 || got[0].Text != "用户喜欢绿茶" {
		t.Fatalf("keyword ranking = %+v", got)
	}
	// 时间查询偏向带时间戳的新条目。
	got = rankMemoryFacts(facts, "最近住在哪里", memoryKeywords("最近住在哪里"))
	if len(got) == 0 || got[0].Text != "用户住在杭州" {
		t.Fatalf("temporal ranking = %+v", got)
	}
	// 注入条数上限。
	many := make([]memoryFact, 20)
	for i := range many {
		many[i] = memoryFact{ID: int64(i + 1), Text: "绿茶相关的记忆" + string(rune('A'+i%26))}
	}
	got = rankMemoryFacts(many, "绿茶", memoryKeywords("绿茶"))
	if len(got) != memoryFactsInject {
		t.Fatalf("inject cap = %d, want %d", len(got), memoryFactsInject)
	}
}

func TestParseSpokenResponseMemoryAdd(t *testing.T) {
	resp, err := parseSpokenResponse("<speak>记下了。</speak><memory_add>用户喜欢绿茶\n用户养了一只猫</memory_add>", true, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.MemoryAdd) != 2 || resp.MemoryAdd[0] != "用户喜欢绿茶" {
		t.Fatalf("memory_add = %v", resp.MemoryAdd)
	}
	if resp.Memory != nil {
		t.Fatalf("unexpected memory_update: %v", *resp.Memory)
	}

	// add + update 可以同时出现。
	resp, err = parseSpokenResponse("<speak>好。</speak><memory_add>用户喜欢绿茶</memory_add><memory_update>"+emptyMemory+"</memory_update>", true, false)
	if err != nil || len(resp.MemoryAdd) != 1 || resp.Memory == nil {
		t.Fatalf("combined blocks: resp=%+v err=%v", resp, err)
	}

	for _, bad := range []string{
		"<speak>好。</speak><memory_add></memory_add>",
		"<speak>好。</speak><memory_add>这句话已经明显超过了三十个字符的长度限制所以绝对不应该被允许保存</memory_add>",
		"<speak>好。</speak><memory_add>" + strings.Repeat("事实\n", 9) + "</memory_add>",
	} {
		if _, err := parseSpokenResponse(bad, true, false); err == nil {
			t.Fatalf("invalid memory_add accepted: %q", bad)
		}
	}
	if _, err := parseSpokenResponse("<speak>好。</speak><memory_add>用户喜欢绿茶</memory_add>", false, false); err == nil {
		t.Fatal("memory_add accepted while memory disabled")
	}
}

func TestValidateMemoryAcceptsBothFormats(t *testing.T) {
	if err := validateMemory(emptyMemory); err != nil {
		t.Fatalf("new format rejected: %v", err)
	}
	if err := validateMemory("[摘要]\n- 无\n[事实]\n- 用户喜欢绿茶\n[偏好]\n- 无\n[任务]\n- 无"); err != nil {
		t.Fatalf("legacy format rejected: %v", err)
	}
	if err := validateMemory("[摘要]\n- 无\n[偏好]\n- 无"); err == nil {
		t.Fatal("missing section accepted")
	}
}

func TestLoadInjectsRankedFacts(t *testing.T) {
	store := newFactsTestStore(t)
	if err := store.commitMemory(memoryUpdate{
		Memory: emptyMemory, Turn: memoryTurn{ID: 1, User: "喜欢绿茶", Assistant: "好的"},
		AddFacts: []string{"用户喜欢绿茶"},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := store.load("我想喝绿茶")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Facts) != 1 || got.Facts[0].Text != "用户喜欢绿茶" {
		t.Fatalf("injected facts = %+v", got.Facts)
	}
	empty, err := store.load("完全无关的问题")
	if err != nil || len(empty.Facts) != 0 {
		t.Fatalf("unrelated query facts = %+v, err = %v", empty.Facts, err)
	}
}
