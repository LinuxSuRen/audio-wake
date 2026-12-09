package main

import (
	"errors"
	"net/http"
	"path/filepath"
	"runtime"
)

func (a *App) handleMCPRecommendations(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, errors.New("只支持 GET"))
		return
	}
	dir, err := filepath.Abs(filepath.Dir(a.cfgPath))
	if err != nil {
		writeError(w, http.StatusInternalServerError, err)
		return
	}
	server := MCPServerConfig{
		Name: "memory", Type: "stdio", Command: "npx",
		Args: []string{"-y", "@modelcontextprotocol/server-memory"},
		Env:  []string{"MEMORY_FILE_PATH=" + filepath.Join(dir, ".audio-wake-mcp-memory.jsonl")},
	}
	if runtime.GOOS == "windows" {
		server.Command = "cmd"
		server.Args = append([]string{"/c", "npx"}, server.Args...)
	}
	writeJSON(w, http.StatusOK, map[string]any{"recommendations": []any{map[string]any{
		"id": "memory", "title": "知识图谱记忆", "package": "@modelcontextprotocol/server-memory",
		"description": "需 Node.js 24+ 和 npx；首次运行可能联网下载。此工具的知识图谱由所有说话人共享，不等同于按声纹隔离的本地个人记忆。",
		"config":      server,
	}}})
}
