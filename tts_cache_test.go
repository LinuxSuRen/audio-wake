package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"testing"
	"time"
)

type testTTSClock struct {
	now time.Time
}

func (c *testTTSClock) Now() time.Time { return c.now }

func (c *testTTSClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

func newTestTTSCache(t *testing.T, policy ttsCachePolicy) (*ttsCache, *testTTSClock) {
	t.Helper()
	clock := &testTTSClock{now: time.Now().Truncate(time.Second)}
	cache := newTTSCacheWithClock(t.TempDir(), policy, nil, clock.Now)
	t.Cleanup(cache.close)
	return cache, clock
}

func testCachePolicy() ttsCachePolicy {
	return ttsCachePolicy{
		minHits:    2,
		window:     10 * time.Minute,
		baseTTL:    time.Hour,
		hitExtend:  30 * time.Minute,
		maxTTL:     2 * time.Hour,
		maxBytes:   ttsCacheMaxBytes,
		maxEntries: ttsCacheMaxEntries,
	}
}

func testCacheAudio(samples int) synthesizedAudio {
	pcm := make([]int16, samples)
	for i := range pcm {
		pcm[i] = int16((i*37)%30000 - 15000)
	}
	return synthesizedAudio{samples: pcm, rate: 24000}
}

func cacheEntryMeta(t *testing.T, cache *ttsCache, key string) ttsCacheMeta {
	t.Helper()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	entry := cache.entries[key]
	if entry == nil {
		t.Fatalf("missing cache entry %s", key)
	}
	return entry.meta
}

func TestTTSCacheOnlyAfterRepeatedText(t *testing.T) {
	cache, _ := newTestTTSCache(t, testCachePolicy())
	audio := testCacheAudio(120)
	const text = "这项操作需要您的确认，请说确认执行，或取消。"

	if cache.observe("voice-a", text, audio) {
		t.Fatal("first occurrence must not be cached")
	}
	if !cache.observe("voice-a", text, audio) {
		t.Fatal("second occurrence should be cached")
	}
	key := cache.key("voice-a", text)
	got, ok := cache.lookup(key)
	if !ok || got.rate != audio.rate || len(got.samples) != len(audio.samples) {
		t.Fatalf("lookup = %+v, ok = %v", got, ok)
	}
	if got.samples[0] != audio.samples[0] || got.samples[len(got.samples)-1] != audio.samples[len(audio.samples)-1] {
		t.Fatal("cached audio samples changed")
	}
}

func TestTTSCacheWindowResetsCount(t *testing.T) {
	policy := testCachePolicy()
	policy.minHits = 3
	cache, clock := newTestTTSCache(t, policy)
	audio := testCacheAudio(32)
	const text = "测试窗口"

	cache.observe("voice", text, audio)
	cache.observe("voice", text, audio)
	clock.Advance(11 * time.Minute)
	if cache.observe("voice", text, audio) {
		t.Fatal("count must reset after the window")
	}
	if cache.observe("voice", text, audio) {
		t.Fatal("not enough occurrences in the new window")
	}
	if !cache.observe("voice", text, audio) {
		t.Fatal("third occurrence in the new window should cache")
	}
}

func TestTTSCacheKeyIsExactTextAndVoice(t *testing.T) {
	cache, _ := newTestTTSCache(t, testCachePolicy())
	if cache.key("voice-a", "你好") == cache.key("voice-a", "你好 ") {
		t.Fatal("text must match exactly")
	}
	if cache.key("voice-a", "你好") == cache.key("voice-b", "你好") {
		t.Fatal("voice must match exactly")
	}
	if cache.key("voice-a", "你好") == cache.key("voice-a", "您好") {
		t.Fatal("different text must not share a key")
	}
}

func TestTTSCacheTouchExtendsThenCaps(t *testing.T) {
	policy := testCachePolicy()
	policy.minHits = 1
	cache, clock := newTestTTSCache(t, policy)
	const text = "命中续期"
	if !cache.observe("voice", text, testCacheAudio(32)) {
		t.Fatal("first occurrence should cache with minHits=1")
	}
	key := cache.key("voice", text)
	created := cacheEntryMeta(t, cache, key)
	if !created.ExpiresAt.Equal(clock.Now().Add(policy.baseTTL)) {
		t.Fatalf("initial expiry = %v", created.ExpiresAt)
	}

	clock.Advance(10 * time.Minute)
	beforeTouch := cacheEntryMeta(t, cache, key)
	cache.touch(key)
	meta := cacheEntryMeta(t, cache, key)
	if !meta.ExpiresAt.Equal(beforeTouch.ExpiresAt.Add(policy.hitExtend)) {
		t.Fatalf("extended expiry = %v, want %v", meta.ExpiresAt, beforeTouch.ExpiresAt.Add(policy.hitExtend))
	}
	if meta.Hits != 1 {
		t.Fatalf("hits = %d", meta.Hits)
	}

	for i := 0; i < 20; i++ {
		cache.touch(key)
	}
	meta = cacheEntryMeta(t, cache, key)
	if !meta.ExpiresAt.Equal(clock.Now().Add(policy.maxTTL)) {
		t.Fatalf("capped expiry = %v, want %v", meta.ExpiresAt, clock.Now().Add(policy.maxTTL))
	}
	if meta.Hits != 21 {
		t.Fatalf("hits = %d", meta.Hits)
	}
}

func TestTTSCacheExpiresAndDeletesFiles(t *testing.T) {
	policy := testCachePolicy()
	policy.minHits = 1
	cache, clock := newTestTTSCache(t, policy)
	const text = "到期删除"
	if !cache.observe("voice", text, testCacheAudio(32)) {
		t.Fatal("first occurrence should cache")
	}
	key := cache.key("voice", text)
	clock.Advance(policy.baseTTL)
	if _, ok := cache.lookup(key); ok {
		t.Fatal("expired entry must not be returned")
	}
	if _, err := os.Stat(cache.audioPath(key)); !os.IsNotExist(err) {
		t.Fatalf("audio file still exists: %v", err)
	}
	if _, err := os.Stat(cache.metaPath(key)); !os.IsNotExist(err) {
		t.Fatalf("meta file still exists: %v", err)
	}
	if cache.statsSnapshot().Expired == 0 {
		t.Fatal("expiry was not counted")
	}
}

func TestTTSCachePersistsAcrossReload(t *testing.T) {
	dir := t.TempDir()
	policy := testCachePolicy()
	clock := &testTTSClock{now: time.Now().Truncate(time.Second)}
	const text = "重启后仍命中"

	first := newTTSCacheWithClock(dir, policy, nil, clock.Now)
	if first.observe("voice", text, testCacheAudio(48)) {
		t.Fatal("first occurrence must not be cached")
	}
	if !first.observe("voice", text, testCacheAudio(48)) {
		t.Fatal("second occurrence should be cached")
	}
	key := first.key("voice", text)
	if _, ok := first.lookup(key); !ok {
		t.Fatal("first cache entry is not readable")
	}
	first.touch(key)
	beforeReload := cacheEntryMeta(t, first, key)
	first.close()

	second := newTTSCacheWithClock(dir, policy, nil, clock.Now)
	defer second.close()
	if _, ok := second.lookup(key); !ok {
		t.Fatal("cache entry was not restored")
	}
	afterReload := cacheEntryMeta(t, second, key)
	if afterReload.Hits != beforeReload.Hits || !afterReload.ExpiresAt.Equal(beforeReload.ExpiresAt) {
		t.Fatalf("metadata was not restored: before=%+v after=%+v", beforeReload, afterReload)
	}
	if len(second.counts) != 0 {
		t.Fatal("frequency counters must not persist")
	}
	if second.observe("voice", text, testCacheAudio(48)) != true {
		t.Fatal("existing cache entry should report cached")
	}
}

func TestTTSCacheStartupRemovesExpiredFiles(t *testing.T) {
	dir := t.TempDir()
	policy := testCachePolicy()
	policy.minHits = 1
	clock := &testTTSClock{now: time.Now().Truncate(time.Second)}
	const text = "启动清理"

	first := newTTSCacheWithClock(dir, policy, nil, clock.Now)
	if !first.observe("voice", text, testCacheAudio(32)) {
		t.Fatal("first occurrence should cache")
	}
	key := first.key("voice", text)
	first.close()

	clock.Advance(policy.baseTTL + time.Second)
	second := newTTSCacheWithClock(dir, policy, nil, clock.Now)
	defer second.close()
	if len(second.entries) != 0 {
		t.Fatal("expired entry was restored")
	}
	if _, err := os.Stat(second.audioPath(key)); !os.IsNotExist(err) {
		t.Fatalf("expired audio was not removed: %v", err)
	}
	if _, err := os.Stat(second.metaPath(key)); !os.IsNotExist(err) {
		t.Fatalf("expired meta was not removed: %v", err)
	}
}

func TestTTSCacheRemovesCorruptAudio(t *testing.T) {
	policy := testCachePolicy()
	policy.minHits = 1
	cache, _ := newTestTTSCache(t, policy)
	const text = "损坏文件"
	if !cache.observe("voice", text, testCacheAudio(32)) {
		t.Fatal("first occurrence should cache")
	}
	key := cache.key("voice", text)
	if err := os.WriteFile(cache.audioPath(key), []byte("not a wav"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.lookup(key); ok {
		t.Fatal("corrupt audio must not be returned")
	}
	if _, err := os.Stat(cache.audioPath(key)); !os.IsNotExist(err) {
		t.Fatal("corrupt audio was not deleted")
	}
	if _, err := os.Stat(cache.metaPath(key)); !os.IsNotExist(err) {
		t.Fatal("orphan meta was not deleted")
	}
}

func TestTTSCacheEvictsEarliestExpiry(t *testing.T) {
	policy := testCachePolicy()
	policy.minHits = 1
	policy.maxEntries = 4
	cache, clock := newTestTTSCache(t, policy)
	for i := 0; i < 5; i++ {
		text := fmt.Sprintf("条目 %d", i)
		if !cache.observe("voice", text, testCacheAudio(64)) {
			t.Fatalf("occurrence %d should cache", i)
		}
		clock.Advance(time.Minute)
	}
	cache.mu.Lock()
	count := len(cache.entries)
	_, newest := cache.entries[cache.key("voice", "条目 4")]
	_, oldest := cache.entries[cache.key("voice", "条目 0")]
	cache.mu.Unlock()
	if count != 3 {
		t.Fatalf("entries = %d, want 3", count)
	}
	if !newest || oldest {
		t.Fatalf("wrong entries evicted: newest=%v oldest=%v", newest, oldest)
	}
}

func TestTTSCacheFilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission bits are not portable on Windows")
	}
	policy := testCachePolicy()
	policy.minHits = 1
	cache, _ := newTestTTSCache(t, policy)
	const text = "权限检查"
	if !cache.observe("voice", text, testCacheAudio(32)) {
		t.Fatal("first occurrence should cache")
	}
	key := cache.key("voice", text)
	dirInfo, err := os.Stat(cache.dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := dirInfo.Mode().Perm(); got != 0o700 {
		t.Fatalf("dir mode = %04o", got)
	}
	for _, path := range []string{cache.audioPath(key), cache.metaPath(key)} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("%s mode = %04o", path, got)
		}
	}
}

func TestTTSCacheIgnoresEmptyAudio(t *testing.T) {
	policy := testCachePolicy()
	policy.minHits = 1
	cache, _ := newTestTTSCache(t, policy)
	if cache.observe("voice", "空音频", synthesizedAudio{}) {
		t.Fatal("empty audio must not be cached")
	}
	if len(cache.entries) != 0 {
		t.Fatal("empty audio created an entry")
	}
	if cache.statsSnapshot().Failed == 0 {
		t.Fatal("store failure was not counted")
	}
}

func TestTTSCachePolicyFromConfig(t *testing.T) {
	cfg := defaultConfig()
	policy := ttsCachePolicyFromConfig(cfg)
	if policy.minHits != defaultTTSCacheMinHits ||
		policy.window != time.Duration(defaultTTSCacheWindowMin)*time.Minute ||
		policy.baseTTL != time.Duration(defaultTTSCacheTTLHours)*time.Hour ||
		policy.hitExtend != time.Duration(defaultTTSCacheHitExtendHours)*time.Hour ||
		policy.maxTTL != time.Duration(defaultTTSCacheMaxTTLHours)*time.Hour {
		t.Fatalf("policy = %+v", policy)
	}

	cfg.TTSCacheMinHits = 0
	cfg.TTSCacheWindowMin = 0
	cfg.TTSCacheTTLHours = 0
	cfg.TTSCacheHitExtendHours = 0
	cfg.TTSCacheMaxTTLHours = 0
	cfg.normalize()
	if cfg.TTSCacheMinHits != defaultTTSCacheMinHits ||
		cfg.TTSCacheWindowMin != defaultTTSCacheWindowMin ||
		cfg.TTSCacheTTLHours != defaultTTSCacheTTLHours ||
		cfg.TTSCacheMaxTTLHours != defaultTTSCacheMaxTTLHours {
		t.Fatalf("normalized cache config = %+v", cfg)
	}
	if err := cfg.validate(); err != nil {
		t.Fatalf("default cache config invalid: %v", err)
	}

	bad := defaultConfig()
	bad.TTSCacheMinHits = 0
	if err := bad.validate(); err == nil {
		t.Fatal("zero min hits must be rejected")
	}
	bad = defaultConfig()
	bad.TTSCacheMaxTTLHours = bad.TTSCacheTTLHours - 1
	if err := bad.validate(); err == nil {
		t.Fatal("max TTL below base TTL must be rejected")
	}
}

func TestVoiceSpeakUsesOnlineCache(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(testSpeechWAV())
	}))
	defer server.Close()

	policy := testCachePolicy()
	policy.minHits = 1
	cache, _ := newTestTTSCache(t, policy)
	synth := &voiceSynthesizer{
		engine: ttsEngineAuto, onlineURL: server.URL, onlineModel: "model", onlineVoice: "voice",
		onlineID: onlineSpeechIdentity(server.URL, "model", "voice"),
		cache:    cache,
		playback: func(context.Context, synthesizedAudio) error { return nil },
	}
	defer synth.close()

	if err := synth.speak(context.Background(), "你好"); err != nil {
		t.Fatal(err)
	}
	if err := synth.speak(context.Background(), "你好"); err != nil {
		t.Fatal(err)
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want 1 (second playback should hit cache)", requests)
	}
	key := cache.key(synth.onlineID, "你好")
	meta := cacheEntryMeta(t, cache, key)
	if meta.Hits != 1 {
		t.Fatalf("cache hits = %d, want 1", meta.Hits)
	}
	beforeExpiry := meta.ExpiresAt
	synth.onlineRetryAt = time.Now().Add(time.Minute)
	if err := synth.speak(context.Background(), "你好"); err != nil {
		t.Fatal(err)
	}
	if requests != 1 {
		t.Fatalf("requests = %d, cache hit must not use the network", requests)
	}
	if got := cacheEntryMeta(t, cache, key).ExpiresAt; !got.After(beforeExpiry) {
		t.Fatalf("expiry was not extended on cached playback: %v", got)
	}
	synth.onlineRetryAt = time.Time{}
	if err := synth.speak(context.Background(), "你好 "); err != nil {
		t.Fatal(err)
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want 2 (text must match exactly)", requests)
	}
}

func TestVoiceSpeakUsesOfflineCacheWithoutModel(t *testing.T) {
	policy := testCachePolicy()
	policy.minHits = 1
	cache, _ := newTestTTSCache(t, policy)
	const text = "离线缓存"
	if !cache.observe("sherpa|test", text, testCacheAudio(32)) {
		t.Fatal("seed cache entry")
	}
	played := 0
	synth := &voiceSynthesizer{
		engine: ttsEngineSherpa, dir: t.TempDir(), offlineID: "sherpa|test",
		cache:    cache,
		playback: func(context.Context, synthesizedAudio) error { played++; return nil },
	}
	defer synth.close()
	if err := synth.speak(context.Background(), text); err != nil {
		t.Fatal(err)
	}
	if played != 1 {
		t.Fatalf("offline cache hit was not played: %d", played)
	}
}
