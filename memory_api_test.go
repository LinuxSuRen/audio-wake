package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestMemoryAPIHistoryAndDelete(t *testing.T) {
	app := newApp(defaultConfig(), filepath.Join(t.TempDir(), "settings.json"))
	for i := int64(1); i <= 25; i++ {
		if err := app.memory.commit(emptyMemory, memoryTurn{ID: i, User: fmt.Sprintf("第%d条", i), Assistant: "好的"}, false, 0); err != nil {
			t.Fatal(err)
		}
	}
	request := httptest.NewRequest(http.MethodGet, "/api/memory/history?speakerId=legacy", nil)
	recorder := httptest.NewRecorder()
	app.handleMemoryHistory(recorder, request)
	var page struct {
		Items []memoryTurn `json:"items"`
		More  bool         `json:"more"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &page); err != nil || !page.More || len(page.Items) != 20 || page.Items[0].ID != 25 || page.Items[19].ID != 6 {
		t.Fatalf("page = %+v, error = %v", page, err)
	}
	recorder = httptest.NewRecorder()
	app.handleMemoryHistory(recorder, httptest.NewRequest(http.MethodGet, "/api/memory/history?speakerId=legacy&before=6", nil))
	if err := json.Unmarshal(recorder.Body.Bytes(), &page); err != nil || page.More || len(page.Items) != 5 || page.Items[0].ID != 5 {
		t.Fatalf("second page = %+v, error = %v", page, err)
	}
	current, err := app.memory.load("")
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"speakerId":"legacy","version":%q,"deleteId":3}`, current.Version)
	recorder = httptest.NewRecorder()
	app.handleMemoryEdit(recorder, httptest.NewRequest(http.MethodPost, "/api/memory/edit", strings.NewReader(body)))
	if recorder.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", recorder.Code, recorder.Body.String())
	}
	got, err := app.memory.load("第3条")
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range got.Related {
		if item.ID == 3 {
			t.Fatal("deleted item remained searchable")
		}
	}
	recorder = httptest.NewRecorder()
	app.handleMemoryEdit(recorder, httptest.NewRequest(http.MethodPost, "/api/memory/edit", strings.NewReader(body)))
	if recorder.Code != http.StatusConflict {
		t.Fatalf("stale edit status = %d", recorder.Code)
	}
}

func TestMemoryAPIRejectsChangesWhileRunning(t *testing.T) {
	app := newApp(defaultConfig(), filepath.Join(t.TempDir(), "settings.json"))
	app.running = true
	recorder := httptest.NewRecorder()
	app.handleMemoryClear(recorder, httptest.NewRequest(http.MethodPost, "/api/memory/clear", strings.NewReader(`{"memory":true,"history":true}`)))
	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d", recorder.Code)
	}
}
