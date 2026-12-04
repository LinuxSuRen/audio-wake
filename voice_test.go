package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSpokenToolConfirmationIncludesArguments(t *testing.T) {
	tool := ToolInfo{Server: "panel", Original: "set_switch", Title: "打开或关闭电子开关"}
	text := spokenToolConfirmation(tool, map[string]any{"name": "客厅灯", "on": false, "pin": 17})
	for _, want := range []string{"panel", "打开或关闭电子开关", "客厅灯", "关闭", "17", "确认执行", "取消"} {
		if !strings.Contains(text, want) {
			t.Errorf("confirmation %q missing %q", text, want)
		}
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
