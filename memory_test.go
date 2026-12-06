package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestParseSpokenResponse(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		enabled  bool
		required bool
		wantErr  bool
	}{
		{"speech", "<speak>你好。</speak>", false, false, false},
		{"memory", "<speak>好。</speak><memory_update>" + emptyMemory + "</memory_update>", true, true, false},
		{"missing update", "<speak>好。</speak>", true, true, true},
		{"disabled update", "<speak>好。</speak><memory_update>" + emptyMemory + "</memory_update>", false, false, true},
		{"extra text", "前言<speak>好。</speak>", true, false, true},
		{"nested", "<speak>好<other>不读</other></speak>", true, false, true},
		{"multiple", "<speak>好。</speak><speak>再见。</speak>", true, false, true},
		{"bad memory", "<speak>好。</speak><memory_update>[摘要]\n无</memory_update>", true, false, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseSpokenResponse(tt.input, tt.enabled, tt.required)
			if (err != nil) != tt.wantErr {
				t.Fatalf("got %+v, error %v", got, err)
			}
		})
	}
}

func TestMemoryStoreRejectsStaleSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	first, second := newMemoryStore(path), newMemoryStore(path)
	stale, err := first.load("")
	if err != nil {
		t.Fatal(err)
	}
	if err := second.commit(emptyMemory, memoryTurn{ID: 1, User: "first", Assistant: "ok"}, false, 0); err != nil {
		t.Fatal(err)
	}
	if err := first.commit(emptyMemory, memoryTurn{ID: 1, User: "second", Assistant: "ok"}, false, 0, stale.Version); err == nil {
		t.Fatal("stale snapshot was accepted")
	}
	got, err := first.load("")
	if err != nil || len(got.Recent) != 1 || got.Recent[0].User != "first" {
		t.Fatalf("committed history changed: %+v, %v", got, err)
	}
}

func TestMemoryStoreConcurrentInstances(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	writer, reader := newMemoryStore(path), newMemoryStore(path)
	var group sync.WaitGroup
	group.Add(2)
	go func() {
		defer group.Done()
		for i := int64(1); i <= 20; i++ {
			if err := writer.commit(emptyMemory, memoryTurn{ID: i, User: fmt.Sprint(i), Assistant: "ok"}, false, 0); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	go func() {
		defer group.Done()
		for i := 0; i < 30; i++ {
			if _, err := reader.load(""); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	group.Wait()
	got, err := reader.load("")
	if err != nil || got.Turn != 20 {
		t.Fatalf("final history = %+v, %v", got, err)
	}
}

func TestValidateMemoryLimits(t *testing.T) {
	if err := validateMemory(emptyMemory); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{
		"[摘要]\n" + strings.Repeat("字", 201) + "\n[事实]\n- 无\n[偏好]\n- 无\n[任务]\n- 无",
		"[摘要]\n无\n[事实]\n- " + strings.Repeat("字", 31) + "\n[偏好]\n- 无\n[任务]\n- 无",
		"[摘要]\n无\n[事实]\n" + strings.Repeat("- 条目\n", 16) + "[偏好]\n- 无\n[任务]\n- 无",
	} {
		if err := validateMemory(invalid); err == nil {
			t.Fatalf("accepted invalid memory: %s", invalid)
		}
	}
}

func TestMemoryStorePersistsAndRetrieves(t *testing.T) {
	store := newMemoryStore(filepath.Join(t.TempDir(), "settings.json"))
	for i := int64(1); i <= 14; i++ {
		user := "普通对话"
		if i == 2 {
			user = "我喜欢喝绿茶"
		}
		if err := store.commit(emptyMemory, memoryTurn{ID: i, User: user, Assistant: "好的"}, false, 0); err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
	}
	reopened := newMemoryStore(filepath.Join(filepath.Dir(store.dir), "settings.json"))
	got, err := reopened.load("绿茶")
	if err != nil {
		t.Fatal(err)
	}
	if got.Turn != 14 || len(got.Recent) != 10 || got.Recent[0].ID != 5 || len(got.Related) != 1 || got.Related[0].ID != 2 {
		t.Fatalf("context = %+v", got)
	}
	if err := reopened.commit(emptyMemory, memoryTurn{ID: 14}, true, 0); err != nil {
		t.Fatal(err)
	}
	got, err = reopened.load("绿茶")
	if err != nil || len(got.Recent) != 0 || len(got.Related) != 0 {
		t.Fatalf("cleared context = %+v, %v", got, err)
	}
}

func TestMemoryStoreRecoversUncommittedSnapshot(t *testing.T) {
	store := newMemoryStore(filepath.Join(t.TempDir(), "settings.json"))
	if err := store.commit(emptyMemory, memoryTurn{ID: 1, User: "第一轮", Assistant: "好的"}, false, 0); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(store.dir, "generation-orphan")
	if err := os.Mkdir(orphan, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := store.load(""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan was not removed: %v", err)
	}
}
