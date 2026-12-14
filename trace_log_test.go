package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTraceWriterRoundTrip(t *testing.T) {
	dir := t.TempDir()
	w := newTraceWriter(dir)
	now := time.Now()
	w.write(traceEntry{Time: now.Format(time.RFC3339Nano), Kind: "speech", Text: "打开客厅摄像头", RequestID: "r1"})
	w.write(traceEntry{Time: now.Add(time.Second).Format(time.RFC3339Nano), Kind: "tool", Text: "回读验证：状态与预期一致", SpeakerName: "Rick"})
	w.close()

	entries := traceRecent(dir, 100)
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	if entries[0].Kind != "speech" || entries[0].RequestID != "r1" {
		t.Fatalf("entries[0] = %+v", entries[0])
	}
	if entries[1].SpeakerName != "Rick" {
		t.Fatalf("entries[1] = %+v", entries[1])
	}
}

func TestTraceRecentLimitKeepsNewest(t *testing.T) {
	dir := t.TempDir()
	w := newTraceWriter(dir)
	for i := 0; i < 5; i++ {
		w.write(traceEntry{Time: time.Now().Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano), Kind: "info", Text: string(rune('a' + i))})
	}
	w.close()
	entries := traceRecent(dir, 3)
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(entries))
	}
	if entries[len(entries)-1].Text != "e" {
		t.Fatalf("last = %+v, want newest 'e'", entries[len(entries)-1])
	}
}

func TestPruneTraceLogsKeepsRecentDays(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	old := filepath.Join(dir, "audio-wake-"+now.AddDate(0, 0, -(traceKeepDays+2)).Format("20060102")+".jsonl")
	fresh := filepath.Join(dir, "audio-wake-"+now.Format("20060102")+".jsonl")
	for _, path := range []string{old, fresh} {
		if err := os.WriteFile(path, []byte(`{"time":"x","kind":"info","text":"y"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pruneTraceLogs(dir, now)
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old log still present: %v", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatalf("fresh log removed: %v", err)
	}
}
