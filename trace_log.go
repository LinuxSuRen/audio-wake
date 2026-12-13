package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// 结构化追踪日志：把运行期全部日志（speech/intent/tool/error/assistant…）
// 以 JSONL 落盘，一行一条完整事件，便于导出后交给大模型做行为分析。
// 与界面内存日志（最多 200 条）不同，这里只做按天滚动与过期清理，不做内容丢弃。

const (
	traceDirSub   = "logs" // AUDIO_WAKE_HOME 下的子目录名
	traceKeepDays = 14     // 超过该天数的旧日志文件启动时清理
)

type traceEntry struct {
	Time        string `json:"time"` // RFC3339，含日期与亚秒精度
	Kind        string `json:"kind"`
	Text        string `json:"text"`
	SpeakerID   string `json:"speakerId,omitempty"`
	SpeakerName string `json:"speakerName,omitempty"`
	RequestID   string `json:"requestId,omitempty"`
}

// traceDir 返回追踪日志目录：AUDIO_WAKE_HOME/logs（无环境变量时用用户目录）。
func traceDir() string {
	home := strings.TrimSpace(os.Getenv(modelsHomeEnv))
	if home == "" {
		if userHome, err := os.UserHomeDir(); err == nil {
			home = userHome
		}
	}
	return filepath.Join(expandUserPath(home), traceDirSub)
}

// traceFilePath 返回当天日志文件路径：audio-wake-YYYYMMDD.jsonl。
func traceFilePath(dir string, now time.Time) string {
	return filepath.Join(dir, fmt.Sprintf("audio-wake-%s.jsonl", now.Format("20060102")))
}

// pruneTraceLogs 删除超过保留期的旧日志文件。失败只忽略，不影响启动。
func pruneTraceLogs(dir string, now time.Time) {
	cutoff := now.AddDate(0, 0, -traceKeepDays)
	cutoffDay := time.Date(cutoff.Year(), cutoff.Month(), cutoff.Day(), 0, 0, 0, 0, time.UTC)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "audio-wake-") || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		day := strings.TrimSuffix(strings.TrimPrefix(name, "audio-wake-"), ".jsonl")
		dayTime, err := time.Parse("20060102", day)
		if err != nil {
			continue
		}
		if dayTime.Before(cutoffDay) {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// traceWriter 管理按天滚动的 JSONL 日志文件。
type traceWriter struct {
	mu   sync.Mutex
	dir  string
	day  string
	file *os.File
}

func newTraceWriter(dir string) *traceWriter {
	return &traceWriter{dir: dir}
}

// write 追加一条事件；任何错误都不向上传播，不干扰主流程。
func (w *traceWriter) write(entry traceEntry) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file == nil {
		if err := w.openLocked(entry.parseTime()); err != nil {
			return
		}
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return
	}
	if _, err := w.file.Write(append(raw, '\n')); err != nil {
		// 磁盘满等场景：关闭文件，下次写时尝试重建。
		_ = w.file.Close()
		w.file = nil
	}
}

func (w *traceWriter) openLocked(now time.Time) error {
	if err := os.MkdirAll(w.dir, 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(traceFilePath(w.dir, now), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	w.day = now.Format("20060102")
	w.file = file
	return nil
}

func (w *traceWriter) close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}
}

func (e traceEntry) parseTime() time.Time {
	t, err := time.Parse(time.RFC3339Nano, e.Time)
	if err != nil {
		return time.Now()
	}
	return t
}

// initTraceLog 启动追踪日志：打开当天文件并清理过期日志，返回日志路径。
func (a *App) initTraceLog() string {
	dir := traceDir()
	pruneTraceLogs(dir, time.Now())
	a.trace = newTraceWriter(dir)
	path := traceFilePath(dir, time.Now())
	a.traceWrite(traceEntry{Time: time.Now().Format(time.RFC3339Nano), Kind: "info", Text: "追踪日志已启动"})
	return path
}

// closeTraceLog 在应用停止时关闭日志文件。
func (a *App) closeTraceLog() {
	a.mu.Lock()
	trace := a.trace
	a.mu.Unlock()
	if trace != nil {
		trace.close()
	}
}

// traceWrite 补齐会话信息后写入（traceWriter 自带锁）。
func (a *App) traceWrite(entry traceEntry) {
	a.mu.Lock()
	trace := a.trace
	a.mu.Unlock()
	if trace == nil {
		return
	}
	trace.write(entry)
}

// traceRecent 读取目录下全部日志（旧→新），最多保留最近 limit 条。
func traceRecent(dir string, limit int) []traceEntry {
	if limit <= 0 {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var files []string
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() && strings.HasPrefix(name, "audio-wake-") && strings.HasSuffix(name, ".jsonl") {
			files = append(files, name)
		}
	}
	sort.Strings(files)
	var out []traceEntry
	for _, name := range files {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(strings.TrimRight(string(raw), "\n"), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			var entry traceEntry
			if json.Unmarshal([]byte(line), &entry) == nil {
				out = append(out, entry)
			}
		}
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}
