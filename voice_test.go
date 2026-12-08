package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestProcessingErrorsSpeakPlainLanguageButPreserveDiagnostics(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		spoken string
	}{
		{"budget", fmt.Errorf("模型请求: %w", contextBudgetError(8300, 512, 8192, "没有可继续压缩的完整轮次")),
			"处理请求失败，这次需要处理的内容有些多，请把问题分成几次告诉我。"},
		{"timeout", fmt.Errorf("POST request: %w", context.DeadlineExceeded),
			"处理请求失败，这次等得有点久，请先确认事情是否已经办好。"},
		{"unknown", errors.New("HTTP 500 at https://example.invalid/private?token=diagnostic-marker"),
			"处理请求失败，刚才没能顺利处理您的请求，请先确认事情是否已经办好。"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := newApp(defaultConfig(), "")
			app.running = true
			app.voicePrompts = make(chan spokenMessage, 1)
			ctx := context.WithValue(context.Background(), speakerTurnKey{}, speakerTurn{
				Speaker: speakerIdentity{ID: "speaker-a", Name: "张三", Reliable: true}, RequestID: "request-a",
			})
			app.finishIntentFor(ctx, "tool", "args", "", tt.err)
			select {
			case message := <-app.voicePrompts:
				if message.text != tt.spoken || message.speakerID != "speaker-a" || message.requestID != "request-a" {
					t.Fatalf("spoken error = %+v", message)
				}
			default:
				t.Fatal("missing spoken error")
			}
			state := app.state()
			if state.Intent.LastError != tt.err.Error() || len(state.Logs) != 1 || state.Logs[0].Text != tt.err.Error() {
				t.Fatalf("detailed diagnostic was lost: %+v", state.Intent)
			}
		})
	}
}

func TestGreetingUsesLLMAndRecentContext(t *testing.T) {
	var messages []dialogueMessage
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []dialogueMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		messages = request.Messages
		fmt.Fprint(w, `{"choices":[{"message":{"content":"我在，请继续。"}}]}`)
	}))
	defer server.Close()
	cfg := defaultConfig()
	cfg.SpeakerEnabled = false
	cfg.IntentMode = intentModeLLM
	cfg.LLMURL = server.URL
	app := newApp(cfg, "")
	app.intent.LastText = "客厅温度"
	app.intent.LastResult = "二十度"
	app.intentLastAt = time.Now()
	if got := app.greeting(context.Background(), cfg, false); got != "我在，请继续。" {
		t.Fatalf("greeting = %q", got)
	}
	if len(messages) != 2 || !strings.Contains(messages[1].Content, "客厅温度") || !strings.Contains(messages[1].Content, "二十度") {
		t.Fatalf("messages = %+v", messages)
	}
	app.intentLastAt = time.Now().Add(-dialogueIdleTimeout - time.Second)
	app.greeting(context.Background(), cfg, false)
	if strings.Contains(messages[1].Content, "客厅温度") {
		t.Fatalf("expired context sent: %+v", messages)
	}
	app.greeting(context.Background(), cfg, true)
	if !strings.Contains(messages[1].Content, "监听刚刚启动") {
		t.Fatalf("ready context = %+v", messages)
	}
	cfg.SpeakerEnabled = true
	app.intentLastAt = time.Now()
	app.greeting(context.Background(), cfg, false)
	if strings.Contains(messages[1].Content, "客厅温度") || strings.Contains(messages[1].Content, "二十度") {
		t.Fatalf("another speaker's context was sent before identification: %+v", messages)
	}
}

func TestGreetingFallbackAndDisabledLLM(t *testing.T) {
	cfg := defaultConfig()
	app := newApp(cfg, "")
	if got := app.greeting(context.Background(), cfg, true); got != "语音助手已就绪。" {
		t.Fatalf("ready fallback = %q", got)
	}
	if got := app.greeting(context.Background(), cfg, false); got != "我在，请说。" {
		t.Fatalf("wake fallback = %q", got)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	cfg.IntentMode = intentModeLLM
	cfg.LLMURL = server.URL
	if got := app.greeting(context.Background(), cfg, false); got != "我在，请说。" {
		t.Fatalf("error fallback = %q", got)
	}
	if len(app.state().Logs) == 0 {
		t.Fatal("LLM failure was not logged")
	}
}

func TestDiscardQueuedQuestionKeepsAnswers(t *testing.T) {
	app := newApp(defaultConfig(), "")
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 3)
	app.requestSpokenAnswer(context.Background(), "正在连接")
	app.requestSpokenReply(context.Background(), "过期的问题")
	app.requestSpokenAnswer(context.Background(), "连接失败")
	app.discardQueuedQuestion(context.Background())
	for _, want := range []string{"正在连接", "连接失败"} {
		if got := <-app.voicePrompts; got.text != want {
			t.Fatalf("message = %q, want %q", got.text, want)
		}
	}
}

func TestSpeechFallbackOrder(t *testing.T) {
	for _, tt := range []struct {
		name          string
		engine        string
		onlineEnabled bool
		onlineError   bool
		offlineError  bool
		wantCalls     string
		wantEspeak    bool
	}{
		{"online succeeds", ttsEngineAuto, true, false, false, "online", false},
		{"offline fallback", ttsEngineAuto, true, true, false, "online,offline", false},
		{"both fail", ttsEngineAuto, true, true, true, "online,offline", true},
		{"no online config", ttsEngineAuto, false, false, false, "offline", false},
		{"explicit online fallback", ttsEngineOnline, true, true, false, "online", true},
		{"explicit offline fallback", ttsEngineSherpa, false, false, true, "offline", true},
		{"explicit espeak", ttsEngineEspeak, true, false, false, "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			var logs []string
			generate := func(name string, fail bool) func(context.Context) (synthesizedAudio, error) {
				return func(context.Context) (synthesizedAudio, error) {
					calls = append(calls, name)
					if fail {
						return synthesizedAudio{}, errors.New(name + " failed")
					}
					return synthesizedAudio{samples: []int16{1}, rate: 24000}, nil
				}
			}
			_, espeak, err := selectSpeech(context.Background(), tt.engine, tt.onlineEnabled,
				generate("online", tt.onlineError), generate("offline", tt.offlineError),
				func(_ string, message string) { logs = append(logs, message) })
			if err != nil || espeak != tt.wantEspeak || strings.Join(calls, ",") != tt.wantCalls {
				t.Fatalf("calls=%v espeak=%v err=%v", calls, espeak, err)
			}
			if (tt.onlineEnabled && tt.onlineError || tt.offlineError && strings.Contains(tt.wantCalls, "offline")) && len(logs) == 0 {
				t.Fatal("fallback failure was not logged")
			}
		})
	}
}

func TestSpeechFallbackStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	_, _, err := selectSpeech(ctx, ttsEngineAuto, true, func(context.Context) (synthesizedAudio, error) {
		cancel()
		return synthesizedAudio{}, context.Canceled
	}, func(context.Context) (synthesizedAudio, error) {
		calls++
		return synthesizedAudio{}, nil
	}, nil)
	if !errors.Is(err, context.Canceled) || calls != 0 {
		t.Fatalf("err = %v, offline calls = %d", err, calls)
	}
}

func TestSpeechFallbackRetriesOnlineAfterCooldown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses a shell script")
	}
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "espeak-ng"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	var logs []string
	synth := &voiceSynthesizer{
		dir: t.TempDir(), engine: ttsEngineAuto,
		onlineURL: server.URL, onlineModel: "model", onlineVoice: "voice",
		log: func(_ string, message string) { logs = append(logs, message) },
	}
	defer synth.close()
	for i := 0; i < 2; i++ {
		if err := synth.speak(context.Background(), "测试"); err != nil {
			t.Fatalf("fallback playback %d: %v", i, err)
		}
	}
	if requests != 1 || len(logs) == 0 {
		t.Fatalf("requests=%d logs=%v", requests, logs)
	}
	synth.onlineRetryAt = time.Now().Add(-time.Second)
	if err := synth.speak(context.Background(), "测试"); err != nil {
		t.Fatal(err)
	}
	if requests != 2 {
		t.Fatalf("requests after cooldown = %d", requests)
	}
}

func TestOfflineAutoTimeBudgetAndSlowModel(t *testing.T) {
	synth := &voiceSynthesizer{engine: ttsEngineAuto}
	calls := 0
	generate := func(ctx context.Context) (synthesizedAudio, error) {
		calls++
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) < 4900*time.Millisecond || time.Until(deadline) > 5*time.Second {
			t.Errorf("offline deadline = %v, present = %v", deadline, ok)
		}
		return synthesizedAudio{}, context.DeadlineExceeded
	}
	if _, err := synth.generateOffline(context.Background(), generate); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v", err)
	}
	if _, err := synth.generateOffline(context.Background(), generate); err == nil || calls != 1 {
		t.Fatalf("slow model should be skipped: calls = %d, err = %v", calls, err)
	}
}

func TestListenAfterQuestion(t *testing.T) {
	frames := make(chan []int16, 1)
	frames <- []int16{1}
	called := false
	err := playSpokenMessage(context.Background(), "请确认", func(_ context.Context, question string) error {
		called = question == "请确认"
		return nil
	}, frames)
	if err != nil || !called || len(frames) != 0 {
		t.Fatalf("err = %v, called = %v, remaining frames = %d", err, called, len(frames))
	}
}

func TestListenAfterQuestionReportsPlaybackFailure(t *testing.T) {
	want := errors.New("播放失败")
	err := playSpokenMessage(context.Background(), "请确认", func(context.Context, string) error {
		return want
	}, make(chan []int16))
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}

func TestRequestSpokenReply(t *testing.T) {
	app := newApp(defaultConfig(), "")
	app.running = true
	app.voicePrompts = make(chan spokenMessage, 1)
	app.requestSpokenReply(context.Background(), "哪个设备？")
	select {
	case got := <-app.voicePrompts:
		if got.text != "哪个设备？" || !got.waitForReply {
			t.Fatalf("question = %+v", got)
		}
	default:
		t.Fatal("question was not queued")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	app.requestSpokenReply(ctx, "不应播放")
	if len(app.voicePrompts) != 0 {
		t.Fatal("cancelled question was queued")
	}
	app.requestSpokenReply(context.Background(), "过期的问题")
	app.discardQueuedQuestion(context.Background())
	if len(app.voicePrompts) != 0 {
		t.Fatal("stale question was not discarded")
	}
	app.requestSpokenAnswer(context.Background(), "温度是二十度")
	if got := <-app.voicePrompts; got.text != "温度是二十度" || got.waitForReply {
		t.Fatalf("answer = %+v", got)
	}
}

func TestVoiceSynthesisModel(t *testing.T) {
	dir := os.Getenv("AUDIO_WAKE_TEST_TTS")
	if dir == "" {
		t.Skip("set AUDIO_WAKE_TEST_TTS to test a real offline TTS model")
	}

	synth := &voiceSynthesizer{dir: dir}
	defer synth.close()
	audio, err := synth.generate(context.Background(), "请问要打开哪个设备？")
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	if len(audio.Samples) < audio.SampleRate/2 {
		t.Fatalf("unexpectedly short audio: %d samples at %d Hz", len(audio.Samples), audio.SampleRate)
	}
}

func TestVoiceSynthesisMissingModel(t *testing.T) {
	synth := &voiceSynthesizer{dir: t.TempDir()}
	defer synth.close()
	if _, err := synth.generate(context.Background(), "请确认"); err == nil || !strings.Contains(err.Error(), "语音合成模型") {
		t.Fatalf("missing model error = %v", err)
	}
}

func TestSpeakWithEspeak(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses a shell script")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "spoken")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$MARKER\"\n/bin/cat >> \"$MARKER\"\n"
	if err := os.WriteFile(filepath.Join(dir, "espeak-ng"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("MARKER", marker)
	text := "请确认；$(not a command)"
	synth := &voiceSynthesizer{engine: ttsEngineEspeak}
	if err := synth.speak(context.Background(), text); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "-v\ncmn\n--stdin\n"+text {
		t.Fatalf("arguments and text = %q", got)
	}
}

func TestSpeakWithEspeakReportsFailures(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if err := speakWithEspeak(context.Background(), "请确认"); err == nil {
		t.Fatal("missing espeak-ng must be reported")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := speakWithEspeak(ctx, "请确认"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled playback error = %v", err)
	}
}

func TestESpeakVoicePlayback(t *testing.T) {
	if os.Getenv("AUDIO_WAKE_TEST_ESPEAK") == "" {
		t.Skip("set AUDIO_WAKE_TEST_ESPEAK to test real eSpeak NG playback")
	}
	if err := speakWithEspeak(context.Background(), "语音测试。请说确认执行，或取消。"); err != nil {
		t.Fatal(err)
	}
}
