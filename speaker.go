package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	sherpa "github.com/k2-fsa/sherpa-onnx-go/sherpa_onnx"
)

const (
	defaultSpeakerMatchThreshold = 0.70
	defaultSpeakerNewThreshold   = 0.40
	defaultSpeakerMargin         = 0.10
	defaultSpeakerMinSpeechMS    = 2000
	speakerSampleRate            = 16000
	speakerFrameSamples          = speakerSampleRate / 50
	maxSpeakerTemplates          = 12
	maxSpeakerAudioSamples       = speakerSampleRate * 120
	speakerStoreVersion          = 1
)

// The .70 match, .40 novelty, and .10 margin thresholds are uncalibrated starting
// values, not accuracy guarantees. Similarity varies by model and recording setup.
type speakerIdentity struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Reliable bool   `json:"reliable"`
}

type speakerOptions struct {
	Model          string
	MatchThreshold float64
	NewThreshold   float64
	Margin         float64
	MinSpeechMS    int
}

type speakerRecognizer struct {
	mu          sync.Mutex
	extractor   *sherpa.SpeakerEmbeddingExtractor
	store       *speakerStore
	dimension   int
	fingerprint string
	opts        speakerOptions
	closed      bool
}

type speakerStore struct {
	mu   sync.Mutex
	path string
}

type speakerStoreData struct {
	Version           int             `json:"version"`
	ModelFingerprint  string          `json:"modelFingerprint"`
	Dimension         int             `json:"dimension"`
	NextUnknownNumber int             `json:"nextUnknownNumber"`
	Speakers          []speakerRecord `json:"speakers"`
}

type speakerRecord struct {
	ID        string      `json:"id"`
	Name      string      `json:"name"`
	Templates [][]float32 `json:"templates"`
}

type speakerDecision struct {
	index  int
	enroll bool
}

var (
	selfNamePatterns = []*regexp.Regexp{
		regexp.MustCompile(`^我叫([^，。！？、\s]+)$`),
		regexp.MustCompile(`^我的名字是([^，。！？、\s]+)$`),
		regexp.MustCompile(`^把我的名字改成([^，。！？、\s]+)$`),
	}
)

func newSpeakerRecognizer(ctx context.Context, configPath string, opts speakerOptions, models *modelManager) (*speakerRecognizer, error) {
	if models == nil && strings.TrimSpace(opts.Model) == "" {
		return nil, errors.New("speaker embedding model path is empty")
	}
	if opts.MatchThreshold == 0 {
		opts.MatchThreshold = defaultSpeakerMatchThreshold
	}
	if opts.NewThreshold == 0 {
		opts.NewThreshold = defaultSpeakerNewThreshold
	}
	if opts.Margin == 0 {
		opts.Margin = defaultSpeakerMargin
	}
	if opts.MinSpeechMS == 0 {
		opts.MinSpeechMS = defaultSpeakerMinSpeechMS
	}
	if math.IsNaN(opts.MatchThreshold) || math.IsInf(opts.MatchThreshold, 0) ||
		math.IsNaN(opts.NewThreshold) || math.IsInf(opts.NewThreshold, 0) ||
		math.IsNaN(opts.Margin) || math.IsInf(opts.Margin, 0) ||
		opts.MatchThreshold < -1 || opts.MatchThreshold > 1 ||
		opts.NewThreshold < -1 || opts.NewThreshold >= opts.MatchThreshold ||
		opts.Margin < 0 || opts.Margin > 2 || opts.MinSpeechMS < 1 {
		return nil, errors.New("invalid speaker recognition thresholds or minimum speech duration")
	}

	modelPath := strings.TrimSpace(opts.Model)
	if models != nil {
		var err error
		modelPath, err = models.prepare(ctx, speakerModelSpec, modelPath)
		if err != nil {
			return nil, err
		}
	}
	fingerprint, err := speakerModelFingerprint(modelPath)
	if err != nil {
		return nil, fmt.Errorf("fingerprint speaker model: %w", err)
	}
	extractor := sherpa.NewSpeakerEmbeddingExtractor(&sherpa.SpeakerEmbeddingExtractorConfig{
		Model:      modelPath,
		NumThreads: 1,
		Provider:   "cpu",
	})
	if extractor == nil {
		return nil, fmt.Errorf("Sherpa ONNX could not load speaker embedding model %q", modelPath)
	}
	dimension := extractor.Dim()
	if dimension <= 0 {
		sherpa.DeleteSpeakerEmbeddingExtractor(extractor)
		return nil, errors.New("speaker embedding model reported an invalid dimension")
	}
	store := newSpeakerStore(configPath)
	if err := store.bindModel(fingerprint, dimension); err != nil {
		sherpa.DeleteSpeakerEmbeddingExtractor(extractor)
		return nil, fmt.Errorf("validate speaker profile store: %w", err)
	}
	return &speakerRecognizer{
		extractor:   extractor,
		store:       store,
		dimension:   dimension,
		fingerprint: fingerprint,
		opts:        opts,
	}, nil
}

func (r *speakerRecognizer) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed && r.extractor != nil {
		sherpa.DeleteSpeakerEmbeddingExtractor(r.extractor)
		r.extractor = nil
	}
	r.closed = true
}

func (r *speakerRecognizer) Identify(samples []float32) (speakerIdentity, error) {
	unknown := uncertainSpeakerIdentity()
	if r == nil {
		return unknown, errors.New("speaker recognizer is nil")
	}
	activeSamples, ok := qualityGatedSpeakerSamples(samples, r.opts.MinSpeechMS)
	if !ok {
		return unknown, nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	embedding, err := r.extractEmbeddingLocked(activeSamples)
	if err != nil {
		if errors.Is(err, errSpeakerSampleQuality) {
			// 质量不足时按不确定处理，不能让引擎因此退出。
			return unknown, nil
		}
		return unknown, err
	}
	return r.identifyEmbedding(embedding)
}

// errSpeakerSampleQuality 表示录音未通过质量门（太短、削波或无人声）。
var errSpeakerSampleQuality = errors.New("录音未通过质量门（太短、削波或没有人声）")

// ExtractEmbedding 对一段录音做质量门检查并提取说话人嵌入，不读取或写入档案。
// 供声纹训练等主动录入场景使用。
func (r *speakerRecognizer) ExtractEmbedding(samples []float32) ([]float32, error) {
	if r == nil {
		return nil, errors.New("speaker recognizer is nil")
	}
	activeSamples, ok := qualityGatedSpeakerSamples(samples, r.opts.MinSpeechMS)
	if !ok {
		return nil, errSpeakerSampleQuality
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.extractEmbeddingLocked(activeSamples)
}

// extractEmbeddingLocked 把已过质量门的样本送入嵌入模型，调用方需持有 r.mu。
func (r *speakerRecognizer) extractEmbeddingLocked(activeSamples []float32) ([]float32, error) {
	if r.closed || r.extractor == nil {
		return nil, errors.New("speaker recognizer is closed")
	}
	stream := r.extractor.CreateStream()
	if stream == nil {
		return nil, errors.New("Sherpa ONNX could not create speaker embedding stream")
	}
	defer sherpa.DeleteOnlineStream(stream)
	stream.AcceptWaveform(speakerSampleRate, activeSamples)
	stream.InputFinished()
	if !r.extractor.IsReady(stream) {
		return nil, errSpeakerSampleQuality
	}
	embedding, err := normalizeSpeakerEmbedding(r.extractor.Compute(stream))
	if err != nil {
		return nil, fmt.Errorf("invalid speaker embedding: %w", err)
	}
	if len(embedding) != r.dimension {
		return nil, fmt.Errorf("speaker embedding dimension mismatch: got %d, want %d", len(embedding), r.dimension)
	}
	return embedding, nil
}

func (r *speakerRecognizer) identifyEmbedding(embedding []float32) (speakerIdentity, error) {
	embedding, err := normalizeSpeakerEmbedding(embedding)
	if err != nil {
		return uncertainSpeakerIdentity(), fmt.Errorf("invalid speaker embedding: %w", err)
	}
	if len(embedding) != r.dimension {
		return uncertainSpeakerIdentity(), fmt.Errorf("speaker embedding dimension mismatch: got %d, want %d", len(embedding), r.dimension)
	}
	unlock, err := r.store.lock()
	if err != nil {
		return uncertainSpeakerIdentity(), fmt.Errorf("lock speaker profiles: %w", err)
	}
	defer unlock()
	data, err := r.store.loadLocked()
	if err != nil {
		return uncertainSpeakerIdentity(), fmt.Errorf("load speaker profiles: %w", err)
	}
	if data.Dimension != r.dimension || r.fingerprint != "" && data.ModelFingerprint != r.fingerprint {
		return uncertainSpeakerIdentity(), errors.New("speaker store model fingerprint or dimension changed")
	}
	decision, err := decideSpeaker(data.Speakers, embedding, r.opts.MatchThreshold, r.opts.NewThreshold, r.opts.Margin)
	if err != nil {
		return uncertainSpeakerIdentity(), fmt.Errorf("match speaker profiles: %w", err)
	}
	if decision.index >= 0 {
		profile := &data.Speakers[decision.index]
		if err := appendSpeakerTemplate(profile, embedding); err != nil {
			return uncertainSpeakerIdentity(), fmt.Errorf("update speaker template: %w", err)
		}
		if err := r.store.saveLocked(data); err != nil {
			return uncertainSpeakerIdentity(), fmt.Errorf("save speaker template: %w", err)
		}
		return speakerIdentity{ID: profile.ID, Name: profile.Name, Reliable: true}, nil
	}
	if !decision.enroll {
		return uncertainSpeakerIdentity(), nil
	}

	profile, err := newSpeakerRecord(&data, embedding)
	if err != nil {
		return uncertainSpeakerIdentity(), fmt.Errorf("create speaker profile: %w", err)
	}
	data.Speakers = append(data.Speakers, profile)
	if err := r.store.saveLocked(data); err != nil {
		return uncertainSpeakerIdentity(), fmt.Errorf("save new speaker profile: %w", err)
	}
	return speakerIdentity{ID: profile.ID, Name: profile.Name, Reliable: true}, nil
}

func newSpeakerRecord(data *speakerStoreData, embedding []float32) (speakerRecord, error) {
	if data == nil {
		return speakerRecord{}, errors.New("speaker store data is nil")
	}
	id, err := newSpeakerID()
	if err != nil {
		return speakerRecord{}, err
	}
	number := data.NextUnknownNumber
	if number < 1 {
		number = 1
	}
	data.NextUnknownNumber = number + 1
	return speakerRecord{
		ID:        id,
		Name:      fmt.Sprintf("陌生人%d", number),
		Templates: [][]float32{append([]float32(nil), embedding...)},
	}, nil
}

func decideSpeaker(profiles []speakerRecord, embedding []float32, matchThreshold, newThreshold, margin float64) (speakerDecision, error) {
	if _, err := normalizeSpeakerEmbedding(embedding); err != nil {
		return speakerDecision{index: -1}, fmt.Errorf("invalid embedding: %w", err)
	}
	bestIndex := -1
	bestScore := math.Inf(-1)
	secondScore := math.Inf(-1)
	for i := range profiles {
		if len(profiles[i].Templates) == 0 {
			return speakerDecision{index: -1}, fmt.Errorf("speaker %q has no templates", profiles[i].ID)
		}
		profileScore := math.Inf(-1)
		for _, template := range profiles[i].Templates {
			score, err := cosineSimilarity(embedding, template)
			if err != nil {
				return speakerDecision{index: -1}, fmt.Errorf("speaker %q has an invalid template: %w", profiles[i].ID, err)
			}
			if score > profileScore {
				profileScore = score
			}
		}
		if profileScore > bestScore {
			secondScore = bestScore
			bestScore = profileScore
			bestIndex = i
		} else if profileScore > secondScore {
			secondScore = profileScore
		}
	}
	if bestIndex < 0 {
		return speakerDecision{index: -1, enroll: true}, nil
	}
	if bestScore >= matchThreshold {
		if math.IsInf(secondScore, -1) || bestScore-secondScore >= margin {
			return speakerDecision{index: bestIndex}, nil
		}
		return speakerDecision{index: -1}, nil
	}
	if bestScore <= newThreshold {
		return speakerDecision{index: -1, enroll: true}, nil
	}
	return speakerDecision{index: -1}, nil
}

func normalizeSpeakerEmbedding(input []float32) ([]float32, error) {
	if len(input) == 0 {
		return nil, errors.New("empty vector")
	}
	sum := 0.0
	for _, value := range input {
		if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			return nil, errors.New("vector contains a non-finite value")
		}
		sum += float64(value) * float64(value)
	}
	norm := math.Sqrt(sum)
	if norm < 1e-12 || math.IsInf(norm, 0) || math.IsNaN(norm) {
		return nil, errors.New("vector has zero or invalid magnitude")
	}
	output := make([]float32, len(input))
	for i, value := range input {
		output[i] = float32(float64(value) / norm)
	}
	return output, nil
}

func cosineSimilarity(left, right []float32) (float64, error) {
	if len(left) == 0 || len(left) != len(right) {
		return 0, errors.New("vector dimensions do not match")
	}
	dot, leftNorm, rightNorm := 0.0, 0.0, 0.0
	for i := range left {
		a, b := float64(left[i]), float64(right[i])
		if math.IsNaN(a) || math.IsInf(a, 0) || math.IsNaN(b) || math.IsInf(b, 0) {
			return 0, errors.New("vector contains a non-finite value")
		}
		dot += a * b
		leftNorm += a * a
		rightNorm += b * b
	}
	if leftNorm < 1e-24 || rightNorm < 1e-24 {
		return 0, errors.New("vector has zero magnitude")
	}
	return dot / math.Sqrt(leftNorm*rightNorm), nil
}

func qualityGatedSpeakerSamples(samples []float32, minSpeechMS int) ([]float32, bool) {
	if len(samples) == 0 || len(samples) > maxSpeakerAudioSamples || minSpeechMS < 1 {
		return nil, false
	}
	const (
		rmsFloor       = 0.008
		maxFrameRMS    = 0.55
		clipLevel      = 0.999
		maxClippedPart = 0.01
	)
	clipped := 0
	for _, sample := range samples {
		if math.IsNaN(float64(sample)) || math.IsInf(float64(sample), 0) || sample < -1 || sample > 1 {
			return nil, false
		}
		if math.Abs(float64(sample)) >= clipLevel {
			clipped++
		}
	}
	if float64(clipped)/float64(len(samples)) > maxClippedPart {
		return nil, false
	}

	active := make([]float32, 0, len(samples))
	activeFrames := 0
	for start := 0; start+speakerFrameSamples <= len(samples); start += speakerFrameSamples {
		frame := samples[start : start+speakerFrameSamples]
		sum := 0.0
		for _, sample := range frame {
			sum += float64(sample) * float64(sample)
		}
		rms := math.Sqrt(sum / float64(len(frame)))
		if rms >= rmsFloor && rms <= maxFrameRMS {
			activeFrames++
			active = append(active, frame...)
		}
	}
	requiredFrames := (minSpeechMS + 19) / 20
	if activeFrames < requiredFrames {
		return nil, false
	}
	return active, true
}

func appendSpeakerTemplate(profile *speakerRecord, embedding []float32) error {
	if profile == nil || len(embedding) == 0 {
		return errors.New("missing profile or embedding")
	}
	if len(profile.Templates) > 0 && len(profile.Templates[0]) != len(embedding) {
		return fmt.Errorf("template dimension mismatch: got %d, want %d", len(embedding), len(profile.Templates[0]))
	}
	profile.Templates = append(profile.Templates, append([]float32(nil), embedding...))
	if len(profile.Templates) > maxSpeakerTemplates {
		profile.Templates = append([][]float32(nil), profile.Templates[len(profile.Templates)-maxSpeakerTemplates:]...)
	}
	return nil
}

func uncertainSpeakerIdentity() speakerIdentity {
	return speakerIdentity{Name: "身份不确定"}
}

func speakerModelFingerprint(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("model is not a regular file: %s", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func newSpeakerStore(configPath string) *speakerStore {
	base := filepath.Dir(configPath)
	if configPath == "" {
		base = "."
	}
	return &speakerStore{path: filepath.Join(base, ".audio-wake-speakers", "speakers.json")}
}

func (s *speakerStore) List() ([]speakerIdentity, error) {
	data, err := s.load()
	if err != nil {
		return nil, err
	}
	identities := make([]speakerIdentity, 0, len(data.Speakers))
	for _, profile := range data.Speakers {
		identities = append(identities, speakerIdentity{ID: profile.ID, Name: profile.Name, Reliable: true})
	}
	return identities, nil
}

func (s *speakerStore) Rename(id, name string) error {
	name = strings.TrimSpace(name)
	if !validSpeakerName(name) {
		return errors.New("speaker name must contain 1 to 32 non-control characters")
	}
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	data, err := s.loadLocked()
	if err != nil {
		return err
	}
	for i := range data.Speakers {
		if data.Speakers[i].ID == id {
			data.Speakers[i].Name = name
			return s.saveLocked(data)
		}
	}
	return fmt.Errorf("speaker %q not found", id)
}

func (s *speakerStore) Delete(id string) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	data, err := s.loadLocked()
	if err != nil {
		return err
	}
	for i := range data.Speakers {
		if data.Speakers[i].ID == id {
			data.Speakers = append(data.Speakers[:i], data.Speakers[i+1:]...)
			return s.saveLocked(data)
		}
	}
	return fmt.Errorf("speaker %q not found", id)
}

// ProfileByName 按名字查找档案：先精确匹配，再做归一化包含匹配。
func (s *speakerStore) ProfileByName(name string) (speakerRecord, bool, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return speakerRecord{}, false, nil
	}
	data, err := s.load()
	if err != nil {
		return speakerRecord{}, false, err
	}
	for _, profile := range data.Speakers {
		if profile.Name == name {
			return profile, true, nil
		}
	}
	normalized := normalizeIntentText(name)
	if normalized == "" {
		return speakerRecord{}, false, nil
	}
	for _, profile := range data.Speakers {
		if profileNormalized := normalizeIntentText(profile.Name); profileNormalized != "" && strings.Contains(profileNormalized, normalized) {
			return profile, true, nil
		}
	}
	return speakerRecord{}, false, nil
}

// AppendTemplates 把若干嵌入作为模板追加到指定档案，返回追加后的模板总数。
func (s *speakerStore) AppendTemplates(id string, embeddings [][]float32) (int, error) {
	if len(embeddings) == 0 {
		return 0, errors.New("no speaker embeddings to append")
	}
	unlock, err := s.lock()
	if err != nil {
		return 0, err
	}
	defer unlock()
	data, err := s.loadLocked()
	if err != nil {
		return 0, err
	}
	for i := range data.Speakers {
		if data.Speakers[i].ID == id {
			for _, embedding := range embeddings {
				if err := appendSpeakerTemplate(&data.Speakers[i], embedding); err != nil {
					return 0, fmt.Errorf("append template to speaker %q: %w", id, err)
				}
			}
			count := len(data.Speakers[i].Templates)
			return count, s.saveLocked(data)
		}
	}
	return 0, fmt.Errorf("speaker %q not found", id)
}

// CreateProfile 以指定名字和初始模板新建档案，返回新档案 ID。
func (s *speakerStore) CreateProfile(name string, embeddings [][]float32) (string, error) {
	name = strings.TrimSpace(name)
	if !validSpeakerName(name) {
		return "", errors.New("speaker name must contain 1 to 32 non-control characters")
	}
	if len(embeddings) == 0 {
		return "", errors.New("a new speaker profile needs at least one template")
	}
	unlock, err := s.lock()
	if err != nil {
		return "", err
	}
	defer unlock()
	data, err := s.loadLocked()
	if err != nil {
		return "", err
	}
	profile, err := newSpeakerRecord(&data, embeddings[0])
	if err != nil {
		return "", err
	}
	for _, embedding := range embeddings[1:] {
		if err := appendSpeakerTemplate(&profile, embedding); err != nil {
			return "", fmt.Errorf("append template to new profile: %w", err)
		}
	}
	profile.Name = name
	data.Speakers = append(data.Speakers, profile)
	if err := s.saveLocked(data); err != nil {
		return "", err
	}
	return profile.ID, nil
}

func (s *speakerStore) bindModel(fingerprint string, dimension int) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	data, err := s.loadLocked()
	if err != nil {
		return err
	}
	if data.ModelFingerprint != "" && data.ModelFingerprint != fingerprint {
		return errors.New("stored speaker templates belong to a different embedding model")
	}
	if data.Dimension != 0 && data.Dimension != dimension {
		return fmt.Errorf("stored speaker embedding dimension is %d; loaded model dimension is %d", data.Dimension, dimension)
	}
	if data.ModelFingerprint == fingerprint && data.Dimension == dimension {
		return nil
	}
	data.ModelFingerprint = fingerprint
	data.Dimension = dimension
	return s.saveLocked(data)
}

func (s *speakerStore) load() (speakerStoreData, error) {
	unlock, err := s.lock()
	if err != nil {
		return speakerStoreData{}, err
	}
	defer unlock()
	return s.loadLocked()
}

func (s *speakerStore) loadLocked() (speakerStoreData, error) {
	data := freshSpeakerStoreData()
	info, err := os.Lstat(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return data, nil
	}
	if err != nil {
		return data, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return data, fmt.Errorf("speaker store is not a regular file: %s", s.path)
	}
	if err := s.restrictExistingPath(); err != nil {
		return data, err
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return data, err
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return data, fmt.Errorf("decode speaker store: %w", err)
	}
	if err := validateSpeakerStoreData(data); err != nil {
		return data, err
	}
	return data, nil
}

func (s *speakerStore) save(data speakerStoreData) error {
	unlock, err := s.lock()
	if err != nil {
		return err
	}
	defer unlock()
	return s.saveLocked(data)
}

func (s *speakerStore) lock() (func(), error) {
	s.mu.Lock()
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		s.mu.Unlock()
		return nil, fmt.Errorf("speaker store directory is not a real directory: %s", dir)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	lockPath := filepath.Join(dir, ".lock")
	info, err = os.Lstat(lockPath)
	if err == nil && (info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular()) {
		s.mu.Unlock()
		return nil, fmt.Errorf("speaker store lock is not a regular file: %s", lockPath)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		s.mu.Unlock()
		return nil, err
	}
	unlockFile, err := lockMemoryFile(lockPath)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if err := os.Chmod(lockPath, 0600); err != nil {
		unlockFile()
		s.mu.Unlock()
		return nil, err
	}
	return func() {
		unlockFile()
		s.mu.Unlock()
	}, nil
}

func (s *speakerStore) saveLocked(data speakerStoreData) error {
	data.Version = speakerStoreVersion
	if data.NextUnknownNumber < 1 {
		data.NextUnknownNumber = 1
	}
	if err := validateSpeakerStoreData(data); err != nil {
		return err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("speaker store directory is not a real directory: %s", dir)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return err
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".speakers-*.tmp")
	if err != nil {
		return err
	}
	tempPath := file.Name()
	defer os.Remove(tempPath)
	if err := file.Chmod(0600); err != nil {
		file.Close()
		return err
	}
	if _, err := file.Write(encoded); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempPath, s.path); err != nil {
		return err
	}
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

func (s *speakerStore) restrictExistingPath() error {
	dir := filepath.Dir(s.path)
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("speaker store directory is not a real directory: %s", dir)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return err
	}
	return os.Chmod(s.path, 0600)
}

func freshSpeakerStoreData() speakerStoreData {
	return speakerStoreData{
		Version:           speakerStoreVersion,
		NextUnknownNumber: 1,
		Speakers:          []speakerRecord{},
	}
}

func validateSpeakerStoreData(data speakerStoreData) error {
	if data.Version != speakerStoreVersion {
		return fmt.Errorf("unsupported speaker store version %d", data.Version)
	}
	if data.NextUnknownNumber < 1 || data.Dimension < 0 {
		return errors.New("speaker store has invalid metadata")
	}
	seen := make(map[string]struct{}, len(data.Speakers))
	for _, profile := range data.Speakers {
		if !validSpeakerID(profile.ID) || !validSpeakerName(profile.Name) {
			return errors.New("speaker store contains an invalid identity")
		}
		if _, exists := seen[profile.ID]; exists {
			return fmt.Errorf("speaker store contains duplicate ID %q", profile.ID)
		}
		seen[profile.ID] = struct{}{}
		if len(profile.Templates) == 0 || len(profile.Templates) > maxSpeakerTemplates {
			return fmt.Errorf("speaker %q has an invalid number of templates", profile.ID)
		}
		for _, template := range profile.Templates {
			if len(template) == 0 || data.Dimension > 0 && len(template) != data.Dimension {
				return fmt.Errorf("speaker %q has an embedding dimension mismatch", profile.ID)
			}
			if _, err := normalizeSpeakerEmbedding(template); err != nil {
				return fmt.Errorf("speaker %q has an invalid embedding: %w", profile.ID, err)
			}
		}
	}
	if len(data.Speakers) > 0 && (data.ModelFingerprint == "" || data.Dimension == 0) {
		return errors.New("speaker store is missing model metadata")
	}
	return nil
}

func newSpeakerID() (string, error) {
	var bytes [16]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return "", err
	}
	bytes[6] = (bytes[6] & 0x0f) | 0x40
	bytes[8] = (bytes[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(bytes[:])
	return encoded[:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:], nil
}

func validSpeakerID(id string) bool {
	if len(id) == 0 || len(id) > 128 || id == "legacy" {
		return false
	}
	for _, r := range id {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func validSpeakerName(name string) bool {
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) == 0 || utf8.RuneCountInString(name) > 32 {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// speakerSelfName only accepts short, explicit first-person self-identification
// forms. The caller must additionally ensure the current identity is reliable.
func speakerSelfName(text string) string {
	text = strings.TrimSpace(text)
	text = strings.TrimRight(text, " \t\r\n，。！？!?、")
	for _, pattern := range selfNamePatterns {
		match := pattern.FindStringSubmatch(text)
		if len(match) != 2 || !validSpeakerName(match[1]) {
			continue
		}
		name := strings.TrimSpace(match[1])
		if name == "" || strings.ContainsAny(name, "“”\"'‘’") {
			continue
		}
		return name
	}
	return ""
}
