package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	ttsCacheDirName       = ".audio-wake-tts-cache"
	ttsCacheFormatVersion = 1
	ttsCacheAudioSuffix   = ".wav"
	ttsCacheMetaSuffix    = ".json"
	ttsCacheMaxBytes      = int64(32 << 20)
	ttsCacheMaxEntries    = 512
	ttsCacheMaxAudioBytes = int64(8 << 20)
	ttsCacheSweepInterval = 10 * time.Minute
	ttsCacheTempMaxAge    = time.Hour
	ttsCacheCountLimit    = 2048
)

// ttsCachePolicy 是语音缓存的运行参数，由 Config 换算而来。
type ttsCachePolicy struct {
	minHits    int
	window     time.Duration
	baseTTL    time.Duration
	hitExtend  time.Duration
	maxTTL     time.Duration
	maxBytes   int64
	maxEntries int
}

func ttsCachePolicyFromConfig(c Config) ttsCachePolicy {
	return ttsCachePolicy{
		minHits:    c.TTSCacheMinHits,
		window:     time.Duration(c.TTSCacheWindowMin) * time.Minute,
		baseTTL:    time.Duration(c.TTSCacheTTLHours) * time.Hour,
		hitExtend:  time.Duration(c.TTSCacheHitExtendHours) * time.Hour,
		maxTTL:     time.Duration(c.TTSCacheMaxTTLHours) * time.Hour,
		maxBytes:   ttsCacheMaxBytes,
		maxEntries: ttsCacheMaxEntries,
	}.sanitized()
}

func (p ttsCachePolicy) sanitized() ttsCachePolicy {
	if p.minHits < 1 {
		p.minHits = defaultTTSCacheMinHits
	}
	if p.window <= 0 {
		p.window = time.Duration(defaultTTSCacheWindowMin) * time.Minute
	}
	if p.baseTTL <= 0 {
		p.baseTTL = time.Duration(defaultTTSCacheTTLHours) * time.Hour
	}
	if p.hitExtend < 0 {
		p.hitExtend = 0
	}
	if p.maxTTL < p.baseTTL {
		p.maxTTL = p.baseTTL
	}
	if p.maxBytes <= 0 {
		p.maxBytes = ttsCacheMaxBytes
	}
	if p.maxEntries <= 0 {
		p.maxEntries = ttsCacheMaxEntries
	}
	return p
}

// ttsCacheMeta 是缓存条目的元数据。原文不落盘，只保存哈希和长度。
type ttsCacheMeta struct {
	Version    int       `json:"v"`
	Voice      string    `json:"voice"`
	TextLen    int       `json:"textLen"`
	TextSHA256 string    `json:"textSha256"`
	CreatedAt  time.Time `json:"createdAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
	LastUsed   time.Time `json:"lastUsed"`
	Hits       int       `json:"hits"`
	Size       int64     `json:"size"`
}

type ttsCacheEntry struct {
	key  string
	meta ttsCacheMeta
}

type ttsFreqCount struct {
	windowStart time.Time
	count       int
}

type ttsCacheStats struct {
	Lookups int
	Hits    int
	Stores  int
	Expired int
	Evicted int
	Failed  int
}

// ttsCache 保存“文本 + 音色”完全一致、且在窗口内重复出现过的合成音频。
// 到期条目会被删除；命中会延长有效期。
type ttsCache struct {
	dir    string
	policy ttsCachePolicy
	now    func() time.Time
	log    func(string, string)

	mu             sync.Mutex
	entries        map[string]*ttsCacheEntry
	counts         map[string]*ttsFreqCount
	bytes          int64
	stats          ttsCacheStats
	lastCountPrune time.Time

	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

func newTTSCache(dir string, policy ttsCachePolicy, log func(string, string)) *ttsCache {
	return newTTSCacheWithClock(dir, policy, log, time.Now)
}

func newTTSCacheWithClock(dir string, policy ttsCachePolicy, log func(string, string), now func() time.Time) *ttsCache {
	c := &ttsCache{
		dir:     dir,
		policy:  policy.sanitized(),
		now:     now,
		log:     log,
		entries: make(map[string]*ttsCacheEntry),
		counts:  make(map[string]*ttsFreqCount),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
	c.scan()
	go c.janitor()
	return c
}

func (c *ttsCache) close() {
	c.closeOnce.Do(func() {
		close(c.stop)
		<-c.done
		c.mu.Lock()
		stats, bytes, entries := c.stats, c.bytes, len(c.entries)
		c.mu.Unlock()
		if stats.Lookups == 0 && stats.Stores == 0 && stats.Expired == 0 && stats.Evicted == 0 {
			return
		}
		c.logf("info", fmt.Sprintf(
			"TTS 缓存：命中 %d 次，新增 %d 条，到期删除 %d 条，淘汰 %d 条，失败 %d 次，当前 %.1fMB/%d 条",
			stats.Hits, stats.Stores, stats.Expired, stats.Evicted, stats.Failed, float64(bytes)/(1<<20), entries))
	})
}

func (c *ttsCache) janitor() {
	defer close(c.done)
	ticker := time.NewTicker(ttsCacheSweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			c.sweep()
		case <-c.stop:
			return
		}
	}
}

func (c *ttsCache) logf(kind, message string) {
	if c.log != nil {
		c.log(kind, message)
	}
}

// key 计算“音色 + 原始文本”的精确匹配键。文本不做归一化。
func (c *ttsCache) key(voice, text string) string {
	sum := sha256.Sum256([]byte("tts-v1\x00" + voice + "\x00" + text))
	return hex.EncodeToString(sum[:])
}

func (c *ttsCache) audioPath(key string) string {
	return filepath.Join(c.dir, key+ttsCacheAudioSuffix)
}

func (c *ttsCache) metaPath(key string) string {
	return filepath.Join(c.dir, key+ttsCacheMetaSuffix)
}

// lookup 读取缓存音频。过期、损坏或缺失时删除条目并返回未命中。
func (c *ttsCache) lookup(key string) (synthesizedAudio, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stats.Lookups++
	entry := c.entries[key]
	if entry == nil {
		return synthesizedAudio{}, false
	}
	now := c.now()
	if !now.Before(entry.meta.ExpiresAt) {
		c.removeEntryLocked(entry)
		c.stats.Expired++
		return synthesizedAudio{}, false
	}
	info, err := os.Stat(c.audioPath(key))
	if err != nil || info.Size() != entry.meta.Size || info.Size() > ttsCacheMaxAudioBytes || info.Size() <= 44 {
		c.removeEntryLocked(entry)
		return synthesizedAudio{}, false
	}
	raw, err := os.ReadFile(c.audioPath(key))
	if err != nil {
		c.removeEntryLocked(entry)
		c.stats.Failed++
		return synthesizedAudio{}, false
	}
	audio, err := decodeSpeechWAV(raw)
	if err != nil {
		c.removeEntryLocked(entry)
		c.stats.Failed++
		return synthesizedAudio{}, false
	}
	return audio, true
}

// touch 记录一次命中，并按策略延长有效期。
func (c *ttsCache) touch(key string) {
	var logMessage string
	c.mu.Lock()
	defer func() {
		c.mu.Unlock()
		if logMessage != "" {
			c.logf("error", logMessage)
		}
	}()
	entry := c.entries[key]
	if entry == nil {
		return
	}
	now := c.now()
	if !now.Before(entry.meta.ExpiresAt) {
		c.removeEntryLocked(entry)
		c.stats.Expired++
		return
	}
	entry.meta.Hits++
	entry.meta.LastUsed = now
	next := entry.meta.ExpiresAt.Add(c.policy.hitExtend)
	if limit := now.Add(c.policy.maxTTL); next.After(limit) {
		next = limit
	}
	entry.meta.ExpiresAt = next
	if err := c.writeMeta(entry); err != nil {
		c.stats.Failed++
		logMessage = "更新语音缓存有效期失败: " + err.Error()
	}
	c.stats.Hits++
}

// observe 记录一次成功合成；同一“音色 + 文本”在窗口内达到阈值时写入缓存。
func (c *ttsCache) observe(voice, text string, audio synthesizedAudio) (stored bool) {
	var logKind, logMessage string
	c.mu.Lock()
	defer func() {
		c.mu.Unlock()
		if logMessage != "" {
			c.logf(logKind, logMessage)
		}
	}()
	now := c.now()
	key := c.key(voice, text)
	if _, ok := c.entries[key]; ok {
		return true
	}
	count := c.counts[key]
	if count == nil || !now.Before(count.windowStart.Add(c.policy.window)) {
		count = &ttsFreqCount{windowStart: now}
		c.counts[key] = count
	}
	count.count++
	if count.count < c.policy.minHits {
		c.pruneCountsLocked(now)
		return false
	}
	if err := c.storeLocked(key, voice, text, audio, now); err != nil {
		// 保留计数，下一次出现时继续尝试写入。
		c.stats.Failed++
		logKind, logMessage = "error", "写入语音缓存失败: "+err.Error()
		c.pruneCountsLocked(now)
		return false
	}
	delete(c.counts, key)
	c.stats.Stores++
	c.evictLocked()
	c.pruneCountsLocked(now)
	logKind = "info"
	logMessage = fmt.Sprintf("已缓存重复语音 %s…（%d 字）", key[:8], len([]rune(text)))
	return true
}

func (c *ttsCache) storeLocked(key, voice, text string, audio synthesizedAudio, now time.Time) error {
	if _, ok := c.entries[key]; ok {
		return nil
	}
	raw, err := encodeSpeechWAV(audio)
	if err != nil {
		return err
	}
	if err := c.ensureDir(); err != nil {
		return err
	}
	if err := writeFileAtomic(c.audioPath(key), raw, 0o600); err != nil {
		return err
	}
	meta := ttsCacheMeta{
		Version:    ttsCacheFormatVersion,
		Voice:      voice,
		TextLen:    len([]rune(text)),
		TextSHA256: textHash(text),
		CreatedAt:  now,
		ExpiresAt:  now.Add(c.policy.baseTTL),
		LastUsed:   now,
		Size:       int64(len(raw)),
	}
	entry := &ttsCacheEntry{key: key, meta: meta}
	if err := c.writeMeta(entry); err != nil {
		_ = os.Remove(c.audioPath(key))
		return err
	}
	c.entries[key] = entry
	c.bytes += meta.Size
	return nil
}

func (c *ttsCache) ensureDir() error {
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(c.dir, 0o700)
	return nil
}

func (c *ttsCache) writeMeta(entry *ttsCacheEntry) error {
	raw, err := json.Marshal(entry.meta)
	if err != nil {
		return err
	}
	return writeFileAtomic(c.metaPath(entry.key), raw, 0o600)
}

func (c *ttsCache) removeEntryLocked(entry *ttsCacheEntry) {
	delete(c.entries, entry.key)
	delete(c.counts, entry.key)
	c.bytes -= entry.meta.Size
	if c.bytes < 0 {
		c.bytes = 0
	}
	_ = os.Remove(c.audioPath(entry.key))
	_ = os.Remove(c.metaPath(entry.key))
}

func (c *ttsCache) evictLocked() {
	if c.bytes <= c.policy.maxBytes && len(c.entries) <= c.policy.maxEntries {
		return
	}
	targetBytes := c.policy.maxBytes * 3 / 4
	targetEntries := c.policy.maxEntries * 3 / 4
	for len(c.entries) > 1 && (c.bytes > targetBytes || len(c.entries) > targetEntries) {
		var victim *ttsCacheEntry
		for _, entry := range c.entries {
			if victim == nil || entry.meta.ExpiresAt.Before(victim.meta.ExpiresAt) ||
				(entry.meta.ExpiresAt.Equal(victim.meta.ExpiresAt) && entry.key < victim.key) {
				victim = entry
			}
		}
		if victim == nil {
			return
		}
		c.removeEntryLocked(victim)
		c.stats.Evicted++
	}
}

func (c *ttsCache) sweep() {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	for _, entry := range c.entries {
		if !now.Before(entry.meta.ExpiresAt) {
			c.removeEntryLocked(entry)
			c.stats.Expired++
		}
	}
	c.pruneCountsLocked(now)
}

func (c *ttsCache) pruneCountsLocked(now time.Time) {
	if len(c.counts) == 0 {
		return
	}
	if len(c.counts) < ttsCacheCountLimit && now.Sub(c.lastCountPrune) < time.Minute {
		return
	}
	c.lastCountPrune = now
	for key, count := range c.counts {
		if !now.Before(count.windowStart.Add(c.policy.window)) {
			delete(c.counts, key)
		}
	}
	if len(c.counts) > ttsCacheCountLimit*2 {
		// 极端情况下直接清空计数，避免高频动态文本把内存撑大。
		c.counts = make(map[string]*ttsFreqCount)
	}
}

// scan 在启动时恢复缓存索引，并清理过期、损坏、孤立和临时文件。
func (c *ttsCache) scan() {
	info, err := os.Stat(c.dir)
	if err != nil {
		if !os.IsNotExist(err) {
			c.logf("error", "读取语音缓存目录失败: "+err.Error())
		}
		return
	}
	if !info.IsDir() {
		c.logf("error", "语音缓存路径不是目录: "+c.dir)
		return
	}
	_ = os.Chmod(c.dir, 0o700)
	now := c.now()
	names, err := os.ReadDir(c.dir)
	if err != nil {
		c.logf("error", "扫描语音缓存目录失败: "+err.Error())
		return
	}
	metas := make(map[string]ttsCacheMeta)
	for _, item := range names {
		name := item.Name()
		path := filepath.Join(c.dir, name)
		switch {
		case strings.HasPrefix(name, ".tmp-"):
			if fi, err := item.Info(); err == nil && now.Sub(fi.ModTime()) > ttsCacheTempMaxAge {
				_ = os.Remove(path)
			}
		case strings.HasSuffix(name, ttsCacheMetaSuffix):
			key := strings.TrimSuffix(name, ttsCacheMetaSuffix)
			if !validTTSCacheKey(key) {
				_ = os.Remove(path)
				continue
			}
			meta, ok := readTTSCacheMeta(path)
			if !ok || meta.Version != ttsCacheFormatVersion || meta.Size <= 44 ||
				meta.Size > ttsCacheMaxAudioBytes || !now.Before(meta.ExpiresAt) {
				if ok && !now.Before(meta.ExpiresAt) {
					c.stats.Expired++
				}
				_ = os.Remove(path)
				_ = os.Remove(c.audioPath(key))
				continue
			}
			fi, err := os.Stat(c.audioPath(key))
			if err != nil || fi.Size() != meta.Size {
				_ = os.Remove(path)
				_ = os.Remove(c.audioPath(key))
				continue
			}
			metas[key] = meta
			c.bytes += meta.Size
		}
	}
	for _, item := range names {
		name := item.Name()
		if !strings.HasSuffix(name, ttsCacheAudioSuffix) {
			continue
		}
		key := strings.TrimSuffix(name, ttsCacheAudioSuffix)
		if _, ok := metas[key]; !ok {
			_ = os.Remove(filepath.Join(c.dir, name))
		}
	}
	for key, meta := range metas {
		c.entries[key] = &ttsCacheEntry{key: key, meta: meta}
	}
	c.evictLocked()
}

func (c *ttsCache) statsSnapshot() ttsCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stats
}

func validTTSCacheKey(key string) bool {
	if len(key) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(key)
	return err == nil
}

func readTTSCacheMeta(path string) (ttsCacheMeta, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ttsCacheMeta{}, false
	}
	var meta ttsCacheMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return ttsCacheMeta{}, false
	}
	return meta, true
}

func textHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// onlineSpeechIdentity 描述在线音色。API Key 不参与，避免把密钥材料掺进缓存键。
func onlineSpeechIdentity(baseURL, model, voice string) string {
	return "online|" + strings.TrimRight(strings.TrimSpace(baseURL), "/") + "|" +
		strings.TrimSpace(model) + "|" + strings.TrimSpace(voice)
}

// offlineSpeechIdentity 描述离线音色；模型文件变化时自动换键。
func offlineSpeechIdentity(dir string) string {
	dir = strings.TrimSpace(dir)
	stamp := ""
	if info, err := os.Stat(filepath.Join(dir, "model.onnx")); err == nil {
		stamp = fmt.Sprintf("|%d|%d", info.Size(), info.ModTime().UnixNano())
	}
	return "sherpa|" + dir + stamp
}

func encodeSpeechWAV(audio synthesizedAudio) ([]byte, error) {
	if audio.rate < 8000 || audio.rate > 192000 {
		return nil, fmt.Errorf("语音采样率无效: %d", audio.rate)
	}
	if len(audio.samples) == 0 {
		return nil, errors.New("语音没有采样数据")
	}
	dataSize := len(audio.samples) * 2
	size := 44 + dataSize
	if int64(size) > ttsCacheMaxAudioBytes {
		return nil, errors.New("语音过长，无法缓存")
	}
	raw := make([]byte, size)
	copy(raw[0:4], "RIFF")
	binary.LittleEndian.PutUint32(raw[4:8], uint32(size-8))
	copy(raw[8:12], "WAVE")
	copy(raw[12:16], "fmt ")
	binary.LittleEndian.PutUint32(raw[16:20], 16)
	binary.LittleEndian.PutUint16(raw[20:22], 1)
	binary.LittleEndian.PutUint16(raw[22:24], 1)
	binary.LittleEndian.PutUint32(raw[24:28], uint32(audio.rate))
	binary.LittleEndian.PutUint32(raw[28:32], uint32(audio.rate*2))
	binary.LittleEndian.PutUint16(raw[32:34], 2)
	binary.LittleEndian.PutUint16(raw[34:36], 16)
	copy(raw[36:40], "data")
	binary.LittleEndian.PutUint32(raw[40:44], uint32(dataSize))
	for i, sample := range audio.samples {
		binary.LittleEndian.PutUint16(raw[44+i*2:], uint16(sample))
	}
	return raw, nil
}

func writeFileAtomic(path string, raw []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
