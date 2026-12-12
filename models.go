package main

import (
	"archive/tar"
	"compress/bzip2"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	archivepath "path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	modelsHomeEnv          = "AUDIO_WAKE_HOME"
	modelMirrorEnv         = "AUDIO_WAKE_MODEL_MIRROR"
	defaultModelsHome      = ".audio-wake"
	defaultModelsSubdir    = "models"
	modelDownloadAttempts  = 3
	modelDownloadRetryWait = 2 * time.Second
	modelDiskReserve       = 64 << 20
	modelMemoryBase        = 128 << 20
	modelMemoryFactor      = 3
	modelMemoryRound       = 64 << 20
	modelStaleTTL          = 24 * time.Hour
	modelMaxFileBytes      = 1 << 30
)

// modelSpec 描述一个可自动准备的模型。Files 是相对模型目录的必需文件及其
// SHA256；FileName 非空表示直接下载单个文件。
type modelSpec struct {
	Name          string
	DirName       string
	FileName      string
	TopDir        string
	Files         map[string]string
	FileSHA256    string
	ArchiveURL    string
	ArchiveSHA256 string
	DownloadBytes int64
	ExtractBytes  int64
	WeightBytes   int64
}

var (
	kwsModelSpec = modelSpec{
		Name:          "唤醒模型",
		DirName:       "sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20",
		TopDir:        "sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20",
		ArchiveURL:    "https://github.com/k2-fsa/sherpa-onnx/releases/download/kws-models/sherpa-onnx-kws-zipformer-zh-en-3M-2025-12-20.tar.bz2",
		ArchiveSHA256: "68447f4fbc67e70eee3a93961f36e81e98f47aef73ce7e7ca00885c6cd3616a6",
		DownloadBytes: 32885699,
		ExtractBytes:  6 << 20,
		WeightBytes:   5 << 20,
		Files: map[string]string{
			"encoder-epoch-13-avg-2-chunk-16-left-64.int8.onnx": "408bbd740838c42d5bf6d1c5b80b3c88b616c7860b92d980328b5b068c76ae48",
			"decoder-epoch-13-avg-2-chunk-16-left-64.onnx":      "63a22dd60f40fff082ac3e09afa507f6787da36df76ded2fbe145fa233e22c21",
			"joiner-epoch-13-avg-2-chunk-16-left-64.int8.onnx":  "190d4067b4cc20b72a42a1916e69d92052000fb7051a427ebb1bc72a69207dc1",
			"tokens.txt": "2d3f32311f9b692b964da3c90e830258d3e78e013cb0c992dbfb15cd5a1a71b0",
		},
	}
	asrModelSpec = modelSpec{
		Name:          "ASR 模型",
		DirName:       "paraformer-zh-small",
		TopDir:        "sherpa-onnx-paraformer-zh-small-2024-03-09",
		ArchiveURL:    "https://github.com/k2-fsa/sherpa-onnx/releases/download/asr-models/sherpa-onnx-paraformer-zh-small-2024-03-09.tar.bz2",
		DownloadBytes: 77920048,
		ExtractBytes:  79 << 20,
		WeightBytes:   78 << 20,
		Files: map[string]string{
			"model.int8.onnx": "3ef6c19369b912f7caf3cef8e545c5ccd1a33d9d7ec792a46668dc41c4b229ec",
			"tokens.txt":      "4b2d964e18b9cf139b473003b6698fb2ed9a2a5ec55b93daa677b28f578897aa",
		},
	}
	ttsModelSpec = modelSpec{
		Name:          "语音合成模型",
		DirName:       "vits-melo-tts-zh_en",
		TopDir:        "vits-melo-tts-zh_en",
		ArchiveURL:    "https://github.com/k2-fsa/sherpa-onnx/releases/download/tts-models/vits-melo-tts-zh_en.tar.bz2",
		DownloadBytes: 167006755,
		ExtractBytes:  170 << 20,
		WeightBytes:   163 << 20,
		Files: map[string]string{
			"model.onnx":  "bf30582eb1b012250a35b1a4a80e7dfbcf8485e7bb9de0d95efbbeef0e4ad86d",
			"tokens.txt":  "d18664a7e12bd7ea1022ddaf951e534e136815016c5a809d6b64156bffb4369d",
			"lexicon.txt": "7236884b02435ac5d10cf69b4be40a61b45aa676b5300f0e412f185748fee528",
			"date.fst":    "eb8aa079ae3cb81d8f4404992f39d61a0cb990947512b5b8d1e54d1f6980e718",
			"number.fst":  "743f402181fcfebf76cc2f0546b71fa26476e626fbe4e460fb7b4c3a7a8bd5bd",
		},
	}
	speakerModelSpec = modelSpec{
		Name:          "声纹模型",
		FileName:      "3dspeaker_speech_campplus_sv_zh-cn_16k-common.onnx",
		ArchiveURL:    "https://github.com/k2-fsa/sherpa-onnx/releases/download/speaker-recongition-models/3dspeaker_speech_campplus_sv_zh-cn_16k-common.onnx",
		FileSHA256:    "e6af4d4c444f3dab01d991bb9b7d5af98eb979e329f6c8880a19d5553561ed25",
		DownloadBytes: 28281139,
		ExtractBytes:  27 << 20,
		WeightBytes:   27 << 20,
	}
)

// modelsRoot 返回统一模型目录。优先级：modelsDir 配置 > AUDIO_WAKE_HOME 环境变量 >
// ~/.audio-wake/models。无法读取用户目录时退回当前目录下的 models。
func (c Config) modelsRoot() string {
	if dir := strings.TrimSpace(c.ModelsDir); dir != "" {
		return expandUserPath(dir)
	}
	if home := strings.TrimSpace(os.Getenv(modelsHomeEnv)); home != "" {
		return filepath.Join(expandUserPath(home), defaultModelsSubdir)
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Join(home, defaultModelsHome, defaultModelsSubdir)
	}
	return defaultModelsSubdir
}

func expandUserPath(path string) string {
	path = strings.TrimSpace(path)
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if path == "~" {
				return home
			}
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

func (c Config) kwsDirResolved() string {
	return resolveModelPath(c.KwsDir, filepath.Join(c.modelsRoot(), kwsModelSpec.DirName))
}

func resolveModelPath(custom, managed string) string {
	if strings.TrimSpace(custom) != "" {
		return expandUserPath(custom)
	}
	return managed
}

// migrateLegacyModelPaths 兼容旧版把默认路径写进 settings.json 的情况：
// 旧目录完整则继续使用，缺失或不完整则留空，改为统一模型目录并自动下载。
func (c *Config) migrateLegacyModelPaths() {
	if c.KwsDir == legacyKwsDir && !modelPathComplete(c.KwsDir, kwsModelSpec) {
		c.KwsDir = ""
	}
	if c.AsrDir == legacyAsrDir && !modelPathComplete(c.AsrDir, asrModelSpec) {
		c.AsrDir = ""
	}
	if c.TTSDir == legacyTTSDir && !modelPathComplete(c.TTSDir, ttsModelSpec) {
		c.TTSDir = ""
	}
	if c.SpeakerModel == legacySpeakerModel && !modelPathComplete(c.SpeakerModel, speakerModelSpec) {
		c.SpeakerModel = ""
	}
}

func (s modelSpec) managedName() string {
	if s.FileName != "" {
		return s.FileName
	}
	return s.DirName
}

type modelManager struct {
	root      string
	mirror    string
	log       func(kind, text string)
	probe     func(dir string) modelResources
	client    *http.Client
	retryWait time.Duration

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func newModelManager(cfg Config, logf func(kind, text string)) *modelManager {
	if logf == nil {
		logf = func(string, string) {}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 30 * time.Second
	transport.TLSHandshakeTimeout = 15 * time.Second
	mirror := strings.TrimSpace(os.Getenv(modelMirrorEnv))
	if mirror == "" {
		mirror = strings.TrimSpace(cfg.ModelMirror)
	}
	return &modelManager{
		root:      cfg.modelsRoot(),
		mirror:    mirror,
		log:       logf,
		probe:     probeModelResources,
		retryWait: modelDownloadRetryWait,
		client: &http.Client{
			Transport:     transport,
			CheckRedirect: checkModelRedirect,
		},
		locks: make(map[string]*sync.Mutex),
	}
}

func checkModelRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("下载重定向次数过多")
	}
	if req.URL.Scheme != "https" {
		return fmt.Errorf("拒绝非 HTTPS 下载地址")
	}
	return nil
}

// mirrorModelURL 把官方地址改写成代理前缀 + 去掉协议头的原始地址。
// 例如 https://files.m.daocloud.io/ + github.com/k2-fsa/...。
func mirrorModelURL(mirror, original string) string {
	mirror = strings.TrimSpace(mirror)
	if mirror == "" {
		return original
	}
	target := strings.TrimPrefix(original, "https://")
	target = strings.TrimPrefix(target, "http://")
	return strings.TrimRight(mirror, "/") + "/" + target
}

func (m *modelManager) downloadURL(original string) string {
	return mirrorModelURL(m.mirror, original)
}

func (m *modelManager) lockFor(name string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.locks == nil {
		m.locks = make(map[string]*sync.Mutex)
	}
	lock := m.locks[name]
	if lock == nil {
		lock = &sync.Mutex{}
		m.locks[name] = lock
	}
	return lock
}

// prepare 保证模型可用并按需静默下载。custom 非空表示用户自定义路径，
// 只校验不下载，避免覆盖用户自己的模型。
func (m *modelManager) prepare(ctx context.Context, spec modelSpec, custom string) (string, error) {
	if strings.TrimSpace(custom) != "" {
		path := expandUserPath(custom)
		if !modelPathComplete(path, spec) {
			return "", fmt.Errorf("%s缺失或文件不完整：%s。自定义路径不会自动下载，请手动准备，或清空该设置以使用统一模型目录。", spec.Name, path)
		}
		if err := m.checkResources(spec, path, true); err != nil {
			return "", err
		}
		return path, nil
	}

	path := filepath.Join(m.root, spec.managedName())
	if modelPathComplete(path, spec) {
		verifyErr := verifyModelFiles(path, spec)
		if verifyErr == nil {
			if err := m.checkResources(spec, path, true); err != nil {
				return "", err
			}
			return path, nil
		}
		m.log("error", fmt.Sprintf("%s文件损坏，将重新下载：%v", spec.Name, verifyErr))
	}
	if err := m.ensure(ctx, spec, path); err != nil {
		return "", err
	}
	return path, nil
}

func (m *modelManager) ensure(ctx context.Context, spec modelSpec, final string) error {
	lock := m.lockFor(spec.Name)
	lock.Lock()
	defer lock.Unlock()

	if ctx.Err() != nil {
		return ctx.Err()
	}
	if modelPathComplete(final, spec) {
		if err := verifyModelFiles(final, spec); err == nil {
			return m.checkResources(spec, final, true)
		}
	}
	if err := os.MkdirAll(m.root, 0o755); err != nil {
		return fmt.Errorf("创建模型目录失败: %w", err)
	}
	m.cleanupStale()
	if err := m.checkResources(spec, final, false); err != nil {
		return err
	}

	var lastErr error
	for attempt := 1; attempt <= modelDownloadAttempts; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt-1) * m.retryWait):
			}
		}
		source := "官方"
		if m.mirror != "" {
			source = "代理"
		}
		m.log("info", fmt.Sprintf("开始下载%s（%s，%s）…", spec.Name, humanBytes(spec.DownloadBytes), source))
		if err := m.install(ctx, spec, final); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = err
			m.log("error", fmt.Sprintf("下载%s失败（第 %d/%d 次）：%v", spec.Name, attempt, modelDownloadAttempts, err))
			continue
		}
		if err := verifyModelFiles(final, spec); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = err
			m.log("error", fmt.Sprintf("%s校验失败（第 %d/%d 次）：%v", spec.Name, attempt, modelDownloadAttempts, err))
			continue
		}
		m.log("info", spec.Name+"已就绪")
		return nil
	}
	return fmt.Errorf("下载%s失败：%w", spec.Name, lastErr)
}

func (m *modelManager) install(ctx context.Context, spec modelSpec, final string) error {
	tmpDir := filepath.Join(m.root, ".tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return fmt.Errorf("创建临时目录失败: %w", err)
	}
	work, err := os.MkdirTemp(tmpDir, spec.managedName()+"-")
	if err != nil {
		return fmt.Errorf("创建临时目录失败: %w", err)
	}
	defer os.RemoveAll(work)

	downloadPath := filepath.Join(work, "download")
	sum, err := m.download(ctx, m.downloadURL(spec.ArchiveURL), downloadPath, spec.DownloadBytes, spec.Name)
	if err != nil {
		return err
	}
	if spec.ArchiveSHA256 != "" && !strings.EqualFold(sum, spec.ArchiveSHA256) {
		return fmt.Errorf("%s压缩包 SHA256 校验失败", spec.Name)
	}

	if spec.FileName != "" {
		if spec.FileSHA256 != "" && !strings.EqualFold(sum, spec.FileSHA256) {
			return fmt.Errorf("%s文件 SHA256 校验失败", spec.Name)
		}
		if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil {
			return err
		}
		return replacePath(downloadPath, final)
	}

	extractDir := filepath.Join(work, "extract")
	if err := os.MkdirAll(extractDir, 0o755); err != nil {
		return err
	}
	limit := spec.ExtractBytes + 64<<20
	if err := extractModelArchive(ctx, downloadPath, extractDir, spec.TopDir, spec.Files, limit); err != nil {
		return err
	}
	if err := verifyModelFiles(extractDir, spec); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil {
		return err
	}
	return replacePath(extractDir, final)
}

func (m *modelManager) download(ctx context.Context, url, dest string, expectedBytes int64, name string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("创建下载请求失败: %w", err)
	}
	req.Header.Set("User-Agent", "audio-wake/model-downloader")
	client := m.client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("连接下载地址失败: %w", stripURLError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载地址返回 HTTP %d", resp.StatusCode)
	}
	total := expectedBytes
	if resp.ContentLength > 0 {
		total = resp.ContentLength
	}
	file, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", fmt.Errorf("创建下载文件失败: %w", err)
	}
	hash := sha256.New()
	progress := &modelProgress{name: name, total: total, log: m.log, lastAt: time.Now()}
	written, copyErr := io.Copy(io.MultiWriter(file, hash, progress), io.LimitReader(resp.Body, modelMaxFileBytes+1))
	closeErr := file.Close()
	if copyErr != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("下载中断: %w", stripURLError(copyErr))
	}
	if closeErr != nil {
		return "", fmt.Errorf("写入下载文件失败: %w", closeErr)
	}
	if expectedBytes > 0 && written != expectedBytes {
		return "", fmt.Errorf("下载大小不符：期望 %d 字节，实际 %d 字节", expectedBytes, written)
	}
	if written > modelMaxFileBytes {
		return "", fmt.Errorf("下载文件超过大小上限")
	}
	progress.finish(written)
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// stripURLError 避免把带签名的完整下载地址写入用户可见日志。
func stripURLError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if urlErr.Timeout() {
			return errors.New("下载连接超时")
		}
		return urlErr.Err
	}
	return err
}

type modelProgress struct {
	name     string
	total    int64
	done     int64
	lastPct  int
	lastAt   time.Time
	log      func(kind, text string)
	finished bool
}

func (p *modelProgress) Write(buf []byte) (int, error) {
	p.done += int64(len(buf))
	now := time.Now()
	if p.total > 0 {
		pct := int(p.done * 100 / p.total)
		if pct >= p.lastPct+10 && pct < 100 {
			p.lastPct = pct / 10 * 10
			p.lastAt = now
			p.log("info", fmt.Sprintf("下载%s %d%%（%s/%s）", p.name, pct, humanBytes(p.done), humanBytes(p.total)))
		}
	} else if now.Sub(p.lastAt) >= 5*time.Second {
		p.lastAt = now
		p.log("info", fmt.Sprintf("下载%s %s", p.name, humanBytes(p.done)))
	}
	return len(buf), nil
}

func (p *modelProgress) finish(total int64) {
	if p.finished {
		return
	}
	p.finished = true
	p.log("info", fmt.Sprintf("下载%s完成（%s），正在校验…", p.name, humanBytes(total)))
}

func extractModelArchive(ctx context.Context, archivePath, dest, topDir string, wanted map[string]string, limit int64) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return fmt.Errorf("打开压缩包失败: %w", err)
	}
	defer file.Close()
	tr := tar.NewReader(bzip2.NewReader(file))
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("读取压缩包失败: %w", err)
		}
		name := archivepath.Clean(strings.ReplaceAll(hdr.Name, "\\", "/"))
		if name == "." {
			continue
		}
		if archivepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			return fmt.Errorf("压缩包包含越界路径 %q", hdr.Name)
		}
		if name == topDir {
			continue
		}
		prefix := topDir + "/"
		if !strings.HasPrefix(name, prefix) {
			// 压缩包里的其他顶层条目（例如 LICENSE）不使用也不写入。
			continue
		}
		rel := strings.TrimPrefix(name, prefix)
		switch hdr.Typeflag {
		case tar.TypeDir:
			continue
		case tar.TypeReg, tar.TypeRegA:
			if _, ok := wanted[rel]; !ok {
				continue
			}
			if limit > 0 && total+hdr.Size > limit {
				return fmt.Errorf("解压内容超过大小上限")
			}
			target := filepath.Join(dest, filepath.FromSlash(rel))
			if !strings.HasPrefix(target, dest+string(os.PathSeparator)) {
				return fmt.Errorf("压缩包文件路径越界: %q", hdr.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
			if err != nil {
				return err
			}
			n, copyErr := io.CopyN(out, tr, hdr.Size)
			closeErr := out.Close()
			if copyErr != nil {
				return fmt.Errorf("解压 %q 失败: %w", hdr.Name, copyErr)
			}
			if closeErr != nil {
				return closeErr
			}
			if n != hdr.Size {
				return fmt.Errorf("解压 %q 大小不符", hdr.Name)
			}
			total += n
		default:
			return fmt.Errorf("压缩包包含不支持的文件类型: %q", hdr.Name)
		}
	}
}

func replacePath(prepared, final string) error {
	backup := ""
	if _, err := os.Lstat(final); err == nil {
		backup = final + ".old-" + strconv.FormatInt(time.Now().UnixNano(), 10)
		if err := os.Rename(final, backup); err != nil {
			return fmt.Errorf("备份旧模型失败: %w", err)
		}
	}
	if err := os.Rename(prepared, final); err != nil {
		if backup != "" {
			_ = os.Rename(backup, final)
		}
		return fmt.Errorf("安装模型失败: %w", err)
	}
	if backup != "" {
		_ = os.RemoveAll(backup)
	}
	return nil
}

func modelPathComplete(path string, spec modelSpec) bool {
	if spec.FileName != "" {
		return regularModelFile(path)
	}
	for rel := range spec.Files {
		if !regularModelFile(filepath.Join(path, rel)) {
			return false
		}
	}
	return true
}

func regularModelFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

func verifyModelFiles(path string, spec modelSpec) error {
	if spec.FileName != "" {
		sum, err := fileSHA256(path)
		if err != nil {
			return err
		}
		if !strings.EqualFold(sum, spec.FileSHA256) {
			return fmt.Errorf("文件 SHA256 不符")
		}
		return nil
	}
	names := make([]string, 0, len(spec.Files))
	for rel := range spec.Files {
		names = append(names, rel)
	}
	sort.Strings(names)
	for _, rel := range names {
		sum, err := fileSHA256(filepath.Join(path, rel))
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		if !strings.EqualFold(sum, spec.Files[rel]) {
			return fmt.Errorf("%s SHA256 不符", rel)
		}
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, io.LimitReader(file, modelMaxFileBytes+1)); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (m *modelManager) checkResources(spec modelSpec, path string, complete bool) error {
	if m.probe == nil {
		return nil
	}
	res := m.probe(filepath.Dir(path))
	need := modelMemoryNeed(spec)
	if res.MemoryKnown && res.MemoryAvailable < need {
		return &modelResourceError{Model: spec.Name, Resource: "内存", Need: need, Available: res.MemoryAvailable}
	}
	if !complete {
		diskNeed := uint64(spec.DownloadBytes + spec.ExtractBytes + modelDiskReserve)
		if res.DiskKnown && res.DiskFree < diskNeed {
			return &modelResourceError{Model: spec.Name, Resource: "磁盘空间", Need: diskNeed, Available: res.DiskFree}
		}
	}
	return nil
}

func modelMemoryNeed(spec modelSpec) uint64 {
	weight := spec.WeightBytes
	if weight <= 0 {
		weight = spec.ExtractBytes
	}
	need := int64(modelMemoryBase) + modelMemoryFactor*weight
	round := int64(modelMemoryRound)
	need = (need + round - 1) / round * round
	if need < 0 {
		return uint64(modelMemoryRound)
	}
	return uint64(need)
}

type modelResourceError struct {
	Model     string
	Resource  string
	Need      uint64
	Available uint64
}

func (e *modelResourceError) Error() string {
	return fmt.Sprintf("%s不足：加载%s至少需要约 %s，当前可用约 %s。已跳过下载或加载。", e.Resource, e.Model, humanBytes(int64(e.Need)), humanBytes(int64(e.Available)))
}

func (m *modelManager) cleanupStale() {
	now := time.Now()
	tmpDir := filepath.Join(m.root, ".tmp")
	if entries, err := os.ReadDir(tmpDir); err == nil {
		for _, entry := range entries {
			info, err := entry.Info()
			if err == nil && now.Sub(info.ModTime()) > modelStaleTTL {
				_ = os.RemoveAll(filepath.Join(tmpDir, entry.Name()))
			}
		}
	}
	entries, err := os.ReadDir(m.root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !strings.Contains(entry.Name(), ".old-") {
			continue
		}
		info, err := entry.Info()
		if err == nil && now.Sub(info.ModTime()) > modelStaleTTL {
			_ = os.RemoveAll(filepath.Join(m.root, entry.Name()))
		}
	}
}

func humanBytes(bytes int64) string {
	if bytes < 0 {
		return "未知"
	}
	const (
		kb = 1 << 10
		mb = 1 << 20
		gb = 1 << 30
	)
	switch {
	case bytes >= gb:
		return fmt.Sprintf("%.1f GB", float64(bytes)/gb)
	case bytes >= mb:
		return fmt.Sprintf("%.1f MB", float64(bytes)/mb)
	case bytes >= kb:
		return fmt.Sprintf("%.1f KB", float64(bytes)/kb)
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}
