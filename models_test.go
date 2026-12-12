package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testModelManager(t *testing.T, root string, probe modelResources) *modelManager {
	t.Helper()
	return &modelManager{
		root:      root,
		log:       func(kind, text string) { t.Logf("%s: %s", kind, text) },
		probe:     func(string) modelResources { return probe },
		retryWait: time.Millisecond,
		locks:     make(map[string]*sync.Mutex),
	}
}

func tinyModelSpec(url string, size int64) modelSpec {
	sum := fmt.Sprintf("%x", sha256.Sum256([]byte("hello-model")))
	return modelSpec{
		Name:          "测试模型",
		DirName:       "tiny-model",
		TopDir:        "tiny-1.0",
		Files:         map[string]string{"hello.txt": sum},
		ArchiveURL:    url,
		DownloadBytes: size,
		ExtractBytes:  1024,
		WeightBytes:   1024,
	}
}

func serveFixture(t *testing.T, path string, requests *atomic.Int32) *httptest.Server {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests != nil {
			requests.Add(1)
		}
		_, _ = w.Write(raw)
	}))
}

func TestModelManagerDownloadsAndInstalls(t *testing.T) {
	var requests atomic.Int32
	server := serveFixture(t, filepath.Join("testdata", "models", "tiny.tar.bz2"), &requests)
	defer server.Close()
	raw, _ := os.ReadFile(filepath.Join("testdata", "models", "tiny.tar.bz2"))
	manager := testModelManager(t, t.TempDir(), modelResources{
		MemoryAvailable: 1 << 40, MemoryKnown: true, DiskFree: 1 << 40, DiskKnown: true,
	})
	manager.client = server.Client()
	spec := tinyModelSpec(server.URL, int64(len(raw)))

	dir, err := manager.prepare(context.Background(), spec, "")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if dir != filepath.Join(manager.root, "tiny-model") {
		t.Fatalf("dir = %q", dir)
	}
	data, err := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if err != nil || string(data) != "hello-model" {
		t.Fatalf("installed file = %q, err = %v", data, err)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want 1", requests.Load())
	}
	if _, err := manager.prepare(context.Background(), spec, ""); err != nil {
		t.Fatalf("second prepare: %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("second prepare downloaded again: requests = %d", requests.Load())
	}
}

func TestModelManagerRepairsCorruptFiles(t *testing.T) {
	var requests atomic.Int32
	server := serveFixture(t, filepath.Join("testdata", "models", "tiny.tar.bz2"), &requests)
	defer server.Close()
	raw, _ := os.ReadFile(filepath.Join("testdata", "models", "tiny.tar.bz2"))
	manager := testModelManager(t, t.TempDir(), modelResources{
		MemoryAvailable: 1 << 40, MemoryKnown: true, DiskFree: 1 << 40, DiskKnown: true,
	})
	manager.client = server.Client()
	spec := tinyModelSpec(server.URL, int64(len(raw)))

	dir, err := manager.prepare(context.Background(), spec, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.prepare(context.Background(), spec, ""); err != nil {
		t.Fatalf("repair: %v", err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "hello.txt"))
	if string(data) != "hello-model" {
		t.Fatalf("file not repaired: %q", data)
	}
	if requests.Load() != 2 {
		t.Fatalf("requests = %d, want 2", requests.Load())
	}
}

func TestModelManagerChecksumMismatchRetriesThenFails(t *testing.T) {
	var requests atomic.Int32
	server := serveFixture(t, filepath.Join("testdata", "models", "tiny.tar.bz2"), &requests)
	defer server.Close()
	raw, _ := os.ReadFile(filepath.Join("testdata", "models", "tiny.tar.bz2"))
	manager := testModelManager(t, t.TempDir(), modelResources{
		MemoryAvailable: 1 << 40, MemoryKnown: true, DiskFree: 1 << 40, DiskKnown: true,
	})
	manager.client = server.Client()
	spec := tinyModelSpec(server.URL, int64(len(raw)))
	spec.Files["hello.txt"] = strings.Repeat("0", 64)

	if _, err := manager.prepare(context.Background(), spec, ""); err == nil {
		t.Fatal("checksum mismatch accepted")
	} else if !strings.Contains(err.Error(), "SHA256") {
		t.Fatalf("error = %v", err)
	}
	if requests.Load() != modelDownloadAttempts {
		t.Fatalf("requests = %d, want %d", requests.Load(), modelDownloadAttempts)
	}
	if _, err := os.Stat(filepath.Join(manager.root, "tiny-model")); !os.IsNotExist(err) {
		t.Fatalf("broken model was installed: %v", err)
	}
}

func TestModelManagerRejectsTarTraversal(t *testing.T) {
	var requests atomic.Int32
	server := serveFixture(t, filepath.Join("testdata", "models", "traversal.tar.bz2"), &requests)
	defer server.Close()
	raw, _ := os.ReadFile(filepath.Join("testdata", "models", "traversal.tar.bz2"))
	root := t.TempDir()
	manager := testModelManager(t, root, modelResources{
		MemoryAvailable: 1 << 40, MemoryKnown: true, DiskFree: 1 << 40, DiskKnown: true,
	})
	manager.client = server.Client()
	spec := tinyModelSpec(server.URL, int64(len(raw)))

	if _, err := manager.prepare(context.Background(), spec, ""); err == nil {
		t.Fatal("path traversal archive accepted")
	} else if !strings.Contains(err.Error(), "越界") {
		t.Fatalf("error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "evil.txt")); !os.IsNotExist(err) {
		t.Fatalf("traversal wrote outside model root: %v", err)
	}
}

func TestModelManagerRejectsSymlinkArchive(t *testing.T) {
	var requests atomic.Int32
	server := serveFixture(t, filepath.Join("testdata", "models", "symlink.tar.bz2"), &requests)
	defer server.Close()
	raw, _ := os.ReadFile(filepath.Join("testdata", "models", "symlink.tar.bz2"))
	manager := testModelManager(t, t.TempDir(), modelResources{
		MemoryAvailable: 1 << 40, MemoryKnown: true, DiskFree: 1 << 40, DiskKnown: true,
	})
	manager.client = server.Client()
	spec := tinyModelSpec(server.URL, int64(len(raw)))

	if _, err := manager.prepare(context.Background(), spec, ""); err == nil {
		t.Fatal("symlink archive accepted")
	} else if !strings.Contains(err.Error(), "不支持的文件类型") {
		t.Fatalf("error = %v", err)
	}
}

func TestModelManagerSkipsDownloadOnInsufficientMemory(t *testing.T) {
	var requests atomic.Int32
	server := serveFixture(t, filepath.Join("testdata", "models", "tiny.tar.bz2"), &requests)
	defer server.Close()
	raw, _ := os.ReadFile(filepath.Join("testdata", "models", "tiny.tar.bz2"))
	manager := testModelManager(t, t.TempDir(), modelResources{
		MemoryAvailable: 1 << 20, MemoryKnown: true, DiskFree: 1 << 40, DiskKnown: true,
	})
	manager.client = server.Client()
	spec := tinyModelSpec(server.URL, int64(len(raw)))

	_, err := manager.prepare(context.Background(), spec, "")
	var resourceErr *modelResourceError
	if !errors.As(err, &resourceErr) || resourceErr.Resource != "内存" {
		t.Fatalf("error = %v", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("downloaded despite insufficient memory: %d", requests.Load())
	}
}

func TestModelManagerSkipsDownloadOnInsufficientDisk(t *testing.T) {
	var requests atomic.Int32
	server := serveFixture(t, filepath.Join("testdata", "models", "tiny.tar.bz2"), &requests)
	defer server.Close()
	raw, _ := os.ReadFile(filepath.Join("testdata", "models", "tiny.tar.bz2"))
	manager := testModelManager(t, t.TempDir(), modelResources{
		MemoryAvailable: 1 << 40, MemoryKnown: true, DiskFree: 1 << 20, DiskKnown: true,
	})
	manager.client = server.Client()
	spec := tinyModelSpec(server.URL, int64(len(raw)))

	_, err := manager.prepare(context.Background(), spec, "")
	var resourceErr *modelResourceError
	if !errors.As(err, &resourceErr) || resourceErr.Resource != "磁盘空间" {
		t.Fatalf("error = %v", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("downloaded despite insufficient disk: %d", requests.Load())
	}
}

func TestModelManagerCustomPathIsNeverDownloaded(t *testing.T) {
	var requests atomic.Int32
	server := serveFixture(t, filepath.Join("testdata", "models", "tiny.tar.bz2"), &requests)
	defer server.Close()
	raw, _ := os.ReadFile(filepath.Join("testdata", "models", "tiny.tar.bz2"))
	manager := testModelManager(t, t.TempDir(), modelResources{
		MemoryAvailable: 1 << 40, MemoryKnown: true, DiskFree: 1 << 40, DiskKnown: true,
	})
	manager.client = server.Client()
	spec := tinyModelSpec(server.URL, int64(len(raw)))

	custom := filepath.Join(t.TempDir(), "custom")
	if _, err := manager.prepare(context.Background(), spec, custom); err == nil {
		t.Fatal("missing custom path accepted")
	} else if !strings.Contains(err.Error(), "自定义路径不会自动下载") {
		t.Fatalf("error = %v", err)
	}
	if requests.Load() != 0 {
		t.Fatalf("custom path triggered download: %d", requests.Load())
	}
}

func TestModelManagerConcurrentPrepareDownloadsOnce(t *testing.T) {
	var requests atomic.Int32
	raw, _ := os.ReadFile(filepath.Join("testdata", "models", "tiny.tar.bz2"))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		time.Sleep(20 * time.Millisecond)
		_, _ = w.Write(raw)
	}))
	defer server.Close()
	manager := testModelManager(t, t.TempDir(), modelResources{
		MemoryAvailable: 1 << 40, MemoryKnown: true, DiskFree: 1 << 40, DiskKnown: true,
	})
	manager.client = server.Client()
	spec := tinyModelSpec(server.URL, int64(len(raw)))

	const workers = 4
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := manager.prepare(context.Background(), spec, "")
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want 1", requests.Load())
	}
}

func TestModelMemoryNeed(t *testing.T) {
	cases := []struct {
		spec modelSpec
		want uint64
	}{
		{kwsModelSpec, 192 << 20},
		{asrModelSpec, 384 << 20},
		{ttsModelSpec, 640 << 20},
		{speakerModelSpec, 256 << 20},
	}
	for _, tc := range cases {
		if got := modelMemoryNeed(tc.spec); got != tc.want {
			t.Errorf("%s need = %s, want %s", tc.spec.Name, humanBytes(int64(got)), humanBytes(int64(tc.want)))
		}
	}
}

func TestModelsRootResolution(t *testing.T) {
	base := t.TempDir()
	t.Setenv(modelsHomeEnv, base)
	cfg := Config{}
	if got, want := cfg.modelsRoot(), filepath.Join(base, "models"); got != want {
		t.Fatalf("modelsRoot = %q, want %q", got, want)
	}
	cfg.ModelsDir = filepath.Join(base, "custom")
	if got := cfg.modelsRoot(); got != cfg.ModelsDir {
		t.Fatalf("modelsRoot custom = %q", got)
	}
	cfg = Config{}
	t.Setenv("HOME", base)
	if got, want := expandUserPath("~/models"), filepath.Join(base, "models"); got != want {
		t.Fatalf("expandUserPath = %q, want %q", got, want)
	}
}

func TestConfigMigratesLegacyModelPaths(t *testing.T) {
	t.Chdir(t.TempDir())
	for name := range kwsModelSpec.Files {
		path := filepath.Join(legacyKwsDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("dummy"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{
		KwsDir:       legacyKwsDir,
		AsrDir:       legacyAsrDir,
		TTSDir:       legacyTTSDir,
		SpeakerModel: legacySpeakerModel,
	}
	cfg.migrateLegacyModelPaths()
	if cfg.KwsDir != legacyKwsDir {
		t.Fatalf("complete legacy KWS dir migrated away: %q", cfg.KwsDir)
	}
	if cfg.AsrDir != "" || cfg.TTSDir != "" || cfg.SpeakerModel != "" {
		t.Fatalf("missing legacy paths not cleared: %+v", cfg)
	}
}

func TestModelManagerDownloadsDirectFile(t *testing.T) {
	payload := []byte("speaker-model")
	sum := fmt.Sprintf("%x", sha256.Sum256(payload))
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write(payload)
	}))
	defer server.Close()
	manager := testModelManager(t, t.TempDir(), modelResources{
		MemoryAvailable: 1 << 40, MemoryKnown: true, DiskFree: 1 << 40, DiskKnown: true,
	})
	manager.client = server.Client()
	spec := modelSpec{
		Name:          "声纹模型测试",
		FileName:      "speaker.onnx",
		ArchiveURL:    server.URL,
		FileSHA256:    sum,
		DownloadBytes: int64(len(payload)),
		ExtractBytes:  int64(len(payload)),
		WeightBytes:   1024,
	}

	path, err := manager.prepare(context.Background(), spec, "")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if path != filepath.Join(manager.root, "speaker.onnx") {
		t.Fatalf("path = %q", path)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != string(payload) {
		t.Fatalf("installed file = %q, err = %v", data, err)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d", requests.Load())
	}
}

func TestDefaultConfigUsesManagedModelPaths(t *testing.T) {
	cfg := defaultConfig()
	cfg.normalize()
	if cfg.ModelsDir != "" || cfg.KwsDir != "" || cfg.AsrDir != "" || cfg.TTSDir != "" || cfg.SpeakerModel != "" {
		t.Fatalf("default config still pins model paths: %+v", cfg)
	}
}

func TestModelManagerBlocksCompleteModelOnLowMemory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "tiny-model")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello-model"), 0o644); err != nil {
		t.Fatal(err)
	}
	manager := testModelManager(t, root, modelResources{
		MemoryAvailable: 1 << 20, MemoryKnown: true, DiskFree: 1 << 40, DiskKnown: true,
	})
	spec := tinyModelSpec("http://127.0.0.1/never", 0)
	_, err := manager.prepare(context.Background(), spec, "")
	var resourceErr *modelResourceError
	if !errors.As(err, &resourceErr) || resourceErr.Resource != "内存" {
		t.Fatalf("error = %v", err)
	}
}

func TestProbeModelResources(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("platform resource probe is best-effort on this OS")
	}
	res := probeModelResources(t.TempDir())
	if !res.DiskKnown || res.DiskFree == 0 {
		t.Fatalf("disk probe failed: %+v", res)
	}
	if runtime.GOOS == "linux" && (!res.MemoryKnown || res.MemoryAvailable == 0) {
		t.Fatalf("linux memory probe failed: %+v", res)
	}
}

func TestModelManagerCustomCompletePathSkipsDownload(t *testing.T) {
	var requests atomic.Int32
	server := serveFixture(t, filepath.Join("testdata", "models", "tiny.tar.bz2"), &requests)
	defer server.Close()
	raw, _ := os.ReadFile(filepath.Join("testdata", "models", "tiny.tar.bz2"))
	manager := testModelManager(t, t.TempDir(), modelResources{
		MemoryAvailable: 1 << 40, MemoryKnown: true, DiskFree: 1 << 40, DiskKnown: true,
	})
	manager.client = server.Client()
	spec := tinyModelSpec(server.URL, int64(len(raw)))
	custom := filepath.Join(t.TempDir(), "custom")
	if err := os.MkdirAll(custom, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(custom, "hello.txt"), []byte("hello-model"), 0o644); err != nil {
		t.Fatal(err)
	}
	path, err := manager.prepare(context.Background(), spec, custom)
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if path != custom {
		t.Fatalf("path = %q, want %q", path, custom)
	}
	if requests.Load() != 0 {
		t.Fatalf("custom complete path downloaded: %d", requests.Load())
	}
}

func TestStripURLErrorHidesSignedURL(t *testing.T) {
	err := stripURLError(&url.Error{Op: "Get", URL: "https://example.com/asset?signature=secret", Err: errors.New("boom")})
	if err == nil || strings.Contains(err.Error(), "signature") {
		t.Fatalf("error leaks URL: %v", err)
	}
}

func TestMirrorModelURL(t *testing.T) {
	original := "https://github.com/k2-fsa/sherpa-onnx/releases/download/kws-models/demo.tar.bz2"
	cases := []struct {
		mirror string
		want   string
	}{
		{"", original},
		{"https://files.m.daocloud.io/", "https://files.m.daocloud.io/github.com/k2-fsa/sherpa-onnx/releases/download/kws-models/demo.tar.bz2"},
		{"https://files.m.daocloud.io", "https://files.m.daocloud.io/github.com/k2-fsa/sherpa-onnx/releases/download/kws-models/demo.tar.bz2"},
	}
	for _, tc := range cases {
		if got := mirrorModelURL(tc.mirror, original); got != tc.want {
			t.Errorf("mirror %q = %q, want %q", tc.mirror, got, tc.want)
		}
	}
}

func TestModelManagerDownloadsFromMirror(t *testing.T) {
	raw, _ := os.ReadFile(filepath.Join("testdata", "models", "tiny.tar.bz2"))
	var requestPath atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestPath.Store(r.URL.Path)
		_, _ = w.Write(raw)
	}))
	defer server.Close()
	manager := testModelManager(t, t.TempDir(), modelResources{
		MemoryAvailable: 1 << 40, MemoryKnown: true, DiskFree: 1 << 40, DiskKnown: true,
	})
	manager.mirror = server.URL + "/proxy"
	manager.client = server.Client()
	spec := tinyModelSpec("https://github.com/example/repo/releases/download/v1/tiny.tar.bz2", int64(len(raw)))

	if _, err := manager.prepare(context.Background(), spec, ""); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	got, _ := requestPath.Load().(string)
	want := "/proxy/github.com/example/repo/releases/download/v1/tiny.tar.bz2"
	if got != want {
		t.Fatalf("request path = %q, want %q", got, want)
	}
}

func TestModelMirrorConfigAndEnv(t *testing.T) {
	cfg := defaultConfig()
	if cfg.ModelMirror != defaultModelMirror {
		t.Fatalf("default mirror = %q", cfg.ModelMirror)
	}
	cfg.ModelMirror = "https://example.com/proxy/"
	if err := cfg.validate(); err != nil {
		t.Fatalf("valid mirror rejected: %v", err)
	}
	cfg.ModelMirror = "ftp://example.com/proxy/"
	if err := cfg.validate(); err == nil {
		t.Fatal("invalid mirror accepted")
	}
	cfg.ModelMirror = "https://example.com/proxy?token=1"
	if err := cfg.validate(); err == nil {
		t.Fatal("mirror with query accepted")
	}
	t.Setenv(modelMirrorEnv, "https://env.example/proxy/")
	manager := newModelManager(Config{}, nil)
	if manager.mirror != "https://env.example/proxy/" {
		t.Fatalf("env mirror = %q", manager.mirror)
	}
	cfg = defaultConfig()
	cfg.ModelMirror = "https://config.example/proxy/"
	manager = newModelManager(cfg, nil)
	if manager.mirror != "https://env.example/proxy/" {
		t.Fatalf("env should override config mirror, got %q", manager.mirror)
	}
}
