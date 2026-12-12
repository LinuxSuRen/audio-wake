package main

import (
	"bufio"
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	sherpa "github.com/k2-fsa/sherpa-onnx-go/sherpa_onnx"
)

func TestNormalizeSpeakerEmbedding(t *testing.T) {
	got, err := normalizeSpeakerEmbedding([]float32{3, 4})
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(float64(got[0])-0.6) > 1e-6 || math.Abs(float64(got[1])-0.8) > 1e-6 {
		t.Fatalf("normalized vector = %v, want [0.6 0.8]", got)
	}
	for _, invalid := range [][]float32{nil, {0, 0}, {1, float32(math.NaN())}, {1, float32(math.Inf(1))}} {
		if _, err := normalizeSpeakerEmbedding(invalid); err == nil {
			t.Errorf("normalizeSpeakerEmbedding(%v) unexpectedly succeeded", invalid)
		}
	}
	if _, err := cosineSimilarity([]float32{1, 0}, []float32{1}); err == nil {
		t.Error("cosine similarity accepted mismatched dimensions")
	}
}

func TestDecideSpeakerSeparatesMatchNoveltyAndAmbiguity(t *testing.T) {
	profiles := []speakerRecord{
		{ID: "one", Templates: [][]float32{{1, 0}, {0.99, 0.01}}},
		{ID: "two", Templates: [][]float32{{0, 1}}},
	}
	tests := []struct {
		profiles []speakerRecord
		vector   []float32
		match    float64
		want     speakerDecision
	}{
		{profiles, []float32{1, 0}, .70, speakerDecision{index: 0}},
		{profiles, []float32{1, 1}, .70, speakerDecision{index: -1}},
		{profiles, []float32{-1, 0}, .70, speakerDecision{index: -1, enroll: true}},
		{profiles, []float32{1, 1}, .80, speakerDecision{index: -1}},
		{nil, []float32{1, 0}, .70, speakerDecision{index: -1, enroll: true}},
	}
	for _, tt := range tests {
		got, err := decideSpeaker(tt.profiles, tt.vector, tt.match, .40, .10)
		if err != nil || got != tt.want {
			t.Errorf("decideSpeaker(%v) = %+v, %v; want %+v", tt.vector, got, err, tt.want)
		}
	}
	for _, tc := range []struct {
		profiles []speakerRecord
		vector   []float32
	}{
		{profiles, []float32{0, 0}},
		{[]speakerRecord{{ID: "bad", Templates: [][]float32{{0, 0}}}}, []float32{1, 0}},
		{[]speakerRecord{{ID: "bad", Templates: [][]float32{{1}}}}, []float32{1, 0}},
		{[]speakerRecord{{ID: "bad"}}, []float32{1, 0}},
	} {
		if got, err := decideSpeaker(tc.profiles, tc.vector, .7, .4, .1); err == nil || got.enroll {
			t.Errorf("invalid match data = %+v, %v; expected error and no enrollment", got, err)
		}
	}
}

func TestSpeakerStorePersistsProfilesAndAllowsDuplicateNames(t *testing.T) {
	store := newTestSpeakerStore(t)
	data := freshSpeakerStoreData()
	data.ModelFingerprint = "model-hash"
	data.Dimension = 2
	data.Speakers = []speakerRecord{
		{ID: "speaker-a", Name: "陌生人1", Templates: [][]float32{{1, 0}}},
		{ID: "speaker-b", Name: "陌生人2", Templates: [][]float32{{0, 1}}},
	}
	data.NextUnknownNumber = 3
	if err := store.save(data); err != nil {
		t.Fatal(err)
	}
	if err := store.Rename("speaker-a", "张三"); err != nil {
		t.Fatal(err)
	}
	if err := store.Rename("speaker-b", "张三"); err != nil {
		t.Fatal(err)
	}
	got, err := newSpeakerStore(filepath.Join(filepath.Dir(filepath.Dir(store.path)), "settings.json")).List()
	if err != nil {
		t.Fatal(err)
	}
	want := []speakerIdentity{
		{ID: "speaker-a", Name: "张三", Reliable: true},
		{ID: "speaker-b", Name: "张三", Reliable: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("List() = %#v, want %#v", got, want)
	}
	next, err := newSpeakerRecord(&data, []float32{0.6, 0.8})
	if err != nil {
		t.Fatal(err)
	}
	if next.Name != "陌生人3" || next.ID == "speaker-a" || next.ID == "speaker-b" {
		t.Fatalf("next profile = %+v", next)
	}
	if err := store.Delete("speaker-a"); err != nil {
		t.Fatal(err)
	}
	got, err = store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "speaker-b" {
		t.Fatalf("deleting one identity affected unexpected profiles: %#v", got)
	}
	if err := store.Delete("speaker-a"); err == nil {
		t.Fatal("deleting a missing ID unexpectedly succeeded")
	}
}

func TestSpeakerStoreChecksModelAndProtectsFiles(t *testing.T) {
	store := newTestSpeakerStore(t)
	if err := store.bindModel("first-model", 2); err != nil {
		t.Fatal(err)
	}
	if err := store.bindModel("second-model", 2); err == nil {
		t.Fatal("model fingerprint change was accepted")
	}
	if err := store.bindModel("first-model", 3); err == nil {
		t.Fatal("embedding dimension change was accepted")
	}
	dirInfo, err := os.Stat(filepath.Dir(store.path))
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0700 {
		t.Fatalf("store directory permissions = %04o, want 0700", dirInfo.Mode().Perm())
	}
	fileInfo, err := os.Stat(store.path)
	if err != nil {
		t.Fatal(err)
	}
	if fileInfo.Mode().Perm() != 0600 {
		t.Fatalf("store file permissions = %04o, want 0600", fileInfo.Mode().Perm())
	}
}

func TestAppendSpeakerTemplateIsBounded(t *testing.T) {
	profile := speakerRecord{Templates: [][]float32{{0, 1}}}
	for i := 0; i < maxSpeakerTemplates+3; i++ {
		if err := appendSpeakerTemplate(&profile, []float32{float32(i + 1), 0}); err != nil {
			t.Fatal(err)
		}
	}
	if len(profile.Templates) != maxSpeakerTemplates {
		t.Fatalf("template count = %d, want %d", len(profile.Templates), maxSpeakerTemplates)
	}
	if profile.Templates[len(profile.Templates)-1][0] != float32(maxSpeakerTemplates+3) {
		t.Fatalf("latest reliable template was not retained: %v", profile.Templates)
	}
	if err := appendSpeakerTemplate(&profile, []float32{1}); err == nil {
		t.Fatal("template dimension mismatch was accepted")
	}
}

func TestQualityGateRequiresEffectiveSpeechAndRejectsBadSamples(t *testing.T) {
	speech := make([]float32, speakerSampleRate*2)
	for i := range speech {
		speech[i] = 0.1 * float32(math.Sin(2*math.Pi*220*float64(i)/speakerSampleRate))
	}
	active, ok := qualityGatedSpeakerSamples(speech, 2000)
	if !ok || len(active) != len(speech) {
		t.Fatalf("valid two-second voice was rejected or truncated: ok=%v len=%d", ok, len(active))
	}
	if _, ok := qualityGatedSpeakerSamples(make([]float32, speakerSampleRate*4), 2000); ok {
		t.Fatal("silence passed the quality gate")
	}
	short := speech[:speakerSampleRate]
	if _, ok := qualityGatedSpeakerSamples(short, 2000); ok {
		t.Fatal("one-second sample passed the minimum speech gate")
	}
	bad := append([]float32(nil), speech...)
	bad[0] = float32(math.NaN())
	if _, ok := qualityGatedSpeakerSamples(bad, 2000); ok {
		t.Fatal("non-finite sample passed the quality gate")
	}
}

func TestSpeakerSelfNameRequiresExplicitFirstPersonForm(t *testing.T) {
	tests := []struct {
		text string
		want string
	}{
		{"我叫张三。", "张三"},
		{"我的名字是李四", "李四"},
		{"把我的名字改成王五！", "王五"},
		{"我是小明", ""},
		{"我是想开灯", ""},
		{"我是来问天气的", ""},
		{"李四说我叫王五", ""},
		{"我认识张三", ""},
		{"张三", ""},
		{"我叫", ""},
		{"我叫“张三”", ""},
	}
	for _, tt := range tests {
		if got := speakerSelfName(tt.text); got != tt.want {
			t.Errorf("speakerSelfName(%q) = %q, want %q", tt.text, got, tt.want)
		}
	}
}

func TestSpeakerStoreTransactionsAcrossInstancesAndProcesses(t *testing.T) {
	if root := os.Getenv("SPEAKER_TEST_LOCK_ROOT"); root != "" {
		store := newSpeakerStore(filepath.Join(root, "settings.json"))
		os.Stdout.WriteString("ready\n")
		if err := store.Rename("speaker-a", "新名字"); err != nil {
			t.Fatal(err)
		}
		return
	}
	store := newTestSpeakerStore(t)
	data := freshSpeakerStoreData()
	data.ModelFingerprint, data.Dimension = "model", 2
	data.Speakers = []speakerRecord{{ID: "speaker-a", Name: "陌生人1", Templates: [][]float32{{1, 0}}}}
	if err := store.save(data); err != nil {
		t.Fatal(err)
	}
	unlock, err := store.lock()
	if err != nil {
		t.Fatal(err)
	}
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()
	root, err := filepath.Abs(filepath.Dir(filepath.Dir(store.path)))
	if err != nil {
		t.Fatal(err)
	}
	command := exec.Command(os.Args[0], "-test.run=^TestSpeakerStoreTransactionsAcrossInstancesAndProcesses$")
	command.Env = append(os.Environ(), "SPEAKER_TEST_LOCK_ROOT="+root)
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	scanner := bufio.NewScanner(stdout)
	if !scanner.Scan() || scanner.Text() != "ready" {
		t.Fatal("child did not start store transaction")
	}
	select {
	case err := <-done:
		t.Fatalf("child bypassed store lock: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	data.Speakers[0].Templates = append(data.Speakers[0].Templates, []float32{1, 0})
	if err := store.saveLocked(data); err != nil {
		t.Fatal(err)
	}
	unlock()
	locked = false
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		_ = command.Process.Kill()
		t.Fatal("child remained blocked after unlock")
	}
	got, err := newSpeakerStore(filepath.Join(root, "settings.json")).load()
	if err != nil {
		t.Fatal(err)
	}
	if got.Speakers[0].Name != "新名字" || len(got.Speakers[0].Templates) != 2 {
		t.Fatalf("transaction lost a rename or template update: %+v", got.Speakers[0])
	}
}

func TestSpeakerIdentifyEmbeddingRejectsInvalidInput(t *testing.T) {
	store := newTestSpeakerStore(t)
	if err := store.bindModel("model", 2); err != nil {
		t.Fatal(err)
	}
	r := &speakerRecognizer{store: store, dimension: 2, fingerprint: "model", opts: speakerOptions{
		MatchThreshold: .7, NewThreshold: .4, Margin: .1,
	}}
	for _, vector := range [][]float32{nil, {0, 0}, {1}, {float32(math.NaN()), 1}} {
		if id, err := r.identifyEmbedding(vector); err == nil || id.Reliable || id.ID != "" {
			t.Errorf("invalid input %v = %+v, %v", vector, id, err)
		}
	}
	profiles, err := store.List()
	if err != nil || len(profiles) != 0 {
		t.Fatalf("invalid input changed profiles: %+v, %v", profiles, err)
	}
	id, err := r.identifyEmbedding([]float32{1, 0})
	if err != nil || !id.Reliable {
		t.Fatalf("valid identification = %+v, %v", id, err)
	}
	other := newSpeakerStore(filepath.Join(filepath.Dir(filepath.Dir(store.path)), "settings.json"))
	if err := other.Rename(id.ID, "张三"); err != nil {
		t.Fatal(err)
	}
	id, err = r.identifyEmbedding([]float32{1, 0})
	if err != nil || id.Name != "张三" {
		t.Fatalf("identification did not preserve separate-instance rename: %+v, %v", id, err)
	}
	corrupt := []byte(`{"version":1,"modelFingerprint":"model","dimension":2,"nextUnknownNumber":2,"speakers":[{"id":"a","name":"陌生人1","templates":[[0,0]]}]}`)
	if err := os.WriteFile(store.path, corrupt, 0600); err != nil {
		t.Fatal(err)
	}
	if id, err := r.identifyEmbedding([]float32{1, 0}); err == nil || id.Reliable {
		t.Fatalf("corrupt store accepted: %+v, %v", id, err)
	}
	after, err := os.ReadFile(store.path)
	if err != nil || string(after) != string(corrupt) {
		t.Fatalf("corrupt store was overwritten: %v", err)
	}
}

// Set AUDIO_WAKE_SPEAKER_MODEL to an ONNX embedding model to exercise Sherpa.
// The generated signal checks the integration only, not identification accuracy.
func TestSpeakerRealModelSmoke(t *testing.T) {
	model := os.Getenv("AUDIO_WAKE_SPEAKER_MODEL")
	if model == "" {
		t.Skip("AUDIO_WAKE_SPEAKER_MODEL not set")
	}
	store := newTestSpeakerStore(t)
	configPath := filepath.Join(filepath.Dir(filepath.Dir(store.path)), "settings.json")
	r, err := newSpeakerRecognizer(context.Background(), configPath, speakerOptions{Model: model}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	samples := make([]float32, speakerSampleRate*3)
	for i := range samples {
		x := float64(i) / speakerSampleRate
		samples[i] = float32(.08*math.Sin(2*math.Pi*180*x) + .03*math.Sin(2*math.Pi*310*x))
	}
	stream := r.extractor.CreateStream()
	if stream == nil {
		t.Fatal("extractor did not create stream")
	}
	defer sherpa.DeleteOnlineStream(stream)
	stream.AcceptWaveform(speakerSampleRate, samples)
	stream.InputFinished()
	if !r.extractor.IsReady(stream) {
		t.Fatal("extractor not ready for synthetic waveform")
	}
	vector, err := normalizeSpeakerEmbedding(r.extractor.Compute(stream))
	if err != nil || len(vector) != r.dimension {
		t.Fatalf("invalid model embedding: dimension=%d want=%d err=%v", len(vector), r.dimension, err)
	}
	norm := 0.0
	for _, value := range vector {
		if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			t.Fatal("embedding is non-finite")
		}
		norm += float64(value) * float64(value)
	}
	if math.Abs(norm-1) > 1e-5 {
		t.Fatalf("normalized embedding has squared norm %g", norm)
	}
	identity, err := r.Identify(samples)
	if err != nil || !identity.Reliable || identity.ID == "" {
		t.Fatalf("Identify = %+v, %v", identity, err)
	}
	r.Close()
	if _, err := r.Identify(samples); err == nil {
		t.Fatal("Identify after Close succeeded")
	}
}
func newTestSpeakerStore(t *testing.T) *speakerStore {
	t.Helper()
	id, err := newSpeakerID()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(".speaker-test-data", id)
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.RemoveAll(root)
		_ = os.Remove(filepath.Dir(root))
	})
	return newSpeakerStore(filepath.Join(root, "settings.json"))
}
