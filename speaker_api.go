package main

import (
	"errors"
	"net/http"
	"strings"
)

func (a *App) handleSpeakers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, errors.New("只支持 GET"))
		return
	}
	profiles, err := newSpeakerStore(a.cfgPath).List()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"speakers": profiles})
}

func (a *App) handleSpeakerEdit(w http.ResponseWriter, r *http.Request) {
	if !requirePost(w, r) {
		return
	}
	var body struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Delete bool   `json:"delete"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.ID == "" || (!body.Delete && strings.TrimSpace(body.Name) == "") {
		writeError(w, http.StatusBadRequest, errors.New("请选择档案并填写姓名或删除操作"))
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running || a.testing {
		writeError(w, http.StatusConflict, errors.New("请先停止监听后再管理声纹"))
		return
	}
	store := newSpeakerStore(a.cfgPath)
	if body.Delete {
		if err := a.deleteSpeakerMemory(body.ID); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
		if err := store.Delete(body.ID); err != nil {
			writeError(w, http.StatusInternalServerError, err)
			return
		}
	} else if err := store.Rename(body.ID, body.Name); err != nil {
		writeError(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
