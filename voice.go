package main

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	sherpa "github.com/k2-fsa/sherpa-onnx-go/sherpa_onnx"
)

type spokenMessage struct {
	text         string
	waitForReply bool
}

func (a *App) requestSpokenReply(ctx context.Context, question string) {
	a.queueSpokenMessage(ctx, spokenMessage{text: question, waitForReply: true})
}

func (a *App) requestSpokenAnswer(ctx context.Context, answer string) {
	a.queueSpokenMessage(ctx, spokenMessage{text: answer})
}

func (a *App) queueSpokenMessage(ctx context.Context, message spokenMessage) {
	a.mu.Lock()
	ch := a.voicePrompts
	running := a.running
	if ctx.Err() != nil || !running || ch == nil {
		a.mu.Unlock()
		return
	}
	select {
	case ch <- message:
		a.mu.Unlock()
	default:
		a.mu.Unlock()
		a.log("error", "语音播报队列已满，请查看文字提示")
	}
}

func (a *App) discardQueuedQuestion(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx.Err() == nil && a.voicePrompts != nil {
		select {
		case <-a.voicePrompts:
		default:
		}
	}
}

func spokenToolConfirmation(tool ToolInfo, args map[string]any) string {
	title := tool.Title
	if title == "" {
		title = strings.ReplaceAll(tool.Original, "_", " ")
	}
	names := make([]string, 0, len(args))
	for name := range args {
		names = append(names, name)
	}
	sort.Strings(names)
	var b strings.Builder
	fmt.Fprintf(&b, "准备在服务器 %s 调用 %s。", tool.Server, title)
	for _, name := range names {
		label := name
		switch name {
		case "name":
			label = "名称"
		case "pin":
			label = "GPIO 编号"
		case "on":
			label = "开关状态"
		case "minutes":
			label = "分钟数"
		}
		value := spokenValue(args[name])
		if name == "on" {
			if enabled, ok := args[name].(bool); ok {
				if enabled {
					value = "打开"
				} else {
					value = "关闭"
				}
			}
		}
		fmt.Fprintf(&b, "%s 是 %s。", strings.ReplaceAll(label, "_", " "), value)
	}
	b.WriteString("请说确认执行，或取消。")
	return b.String()
}

func spokenValue(value any) string {
	switch v := value.(type) {
	case bool:
		if v {
			return "真"
		}
		return "假"
	case string:
		return v
	case nil:
		return "空"
	case map[string]any:
		keys := make([]string, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, key := range keys {
			parts = append(parts, strings.ReplaceAll(key, "_", " ")+" 是 "+spokenValue(v[key]))
		}
		return "对象，" + strings.Join(parts, "，") + "，对象结束"
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			parts = append(parts, spokenValue(item))
		}
		return "列表，" + strings.Join(parts, "，") + "，列表结束"
	default:
		return fmt.Sprint(v)
	}
}

type voiceSynthesizer struct {
	dir    string
	engine string
	tts    *sherpa.OfflineTts
}

func (v *voiceSynthesizer) close() {
	if v.tts != nil {
		sherpa.DeleteOfflineTts(v.tts)
	}
}

func (v *voiceSynthesizer) speak(ctx context.Context, text string) error {
	switch v.engine {
	case "", ttsEngineSherpa:
	case ttsEngineEspeak:
		return speakWithEspeak(ctx, text)
	default:
		return fmt.Errorf("语音合成方式无效: %q", v.engine)
	}
	audio, err := v.generate(ctx, text)
	if err != nil {
		return err
	}
	pcm := make([]int16, len(audio.Samples))
	for i, sample := range audio.Samples {
		pcm[i] = int16(max(-1, min(1, sample)) * 32767)
	}
	return playPCMAtRate(ctx, pcm, audio.SampleRate)
}

func speakWithEspeak(ctx context.Context, text string) error {
	cmd := exec.CommandContext(ctx, "espeak-ng", "-v", "cmn", "--stdin")
	cmd.Stdin = strings.NewReader(text)
	output := &limitedCommandOutput{limit: maxCommandOutput}
	cmd.Stderr = output
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if message := strings.TrimSpace(output.String()); message != "" {
			return fmt.Errorf("espeak-ng 播放失败: %w: %s", err, clipText(message, 300))
		}
		return fmt.Errorf("espeak-ng 播放失败: %w", err)
	}
	return nil
}

func (v *voiceSynthesizer) generate(ctx context.Context, text string) (*sherpa.GeneratedAudio, error) {
	if v.tts == nil {
		model := filepath.Join(v.dir, "model.onnx")
		tokens := filepath.Join(v.dir, "tokens.txt")
		lexicon := filepath.Join(v.dir, "lexicon.txt")
		date := filepath.Join(v.dir, "date.fst")
		number := filepath.Join(v.dir, "number.fst")
		for _, item := range []struct{ path, description string }{
			{model, "语音合成模型"}, {tokens, "语音合成词表"},
			{lexicon, "语音合成词典"}, {date, "日期规则"}, {number, "数字规则"},
		} {
			if err := requireFile(item.path, item.description); err != nil {
				return nil, err
			}
		}
		cfg := sherpa.OfflineTtsConfig{
			Model: sherpa.OfflineTtsModelConfig{
				Vits: sherpa.OfflineTtsVitsModelConfig{
					Model: model, Tokens: tokens, Lexicon: lexicon,
					NoiseScale: 0.667, NoiseScaleW: 0.8, LengthScale: 1,
				},
				NumThreads: 2, Provider: "cpu",
			},
			RuleFsts: date + "," + number, MaxNumSentences: 1,
		}
		v.tts = sherpa.NewOfflineTts(&cfg)
		if v.tts == nil {
			return nil, fmt.Errorf("无法加载语音合成模型: %s", v.dir)
		}
	}
	audio := v.tts.GenerateWithProgressCallback(text, 0, 1, func(_ []float32, _ float32) bool {
		return ctx.Err() == nil
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if audio == nil || len(audio.Samples) == 0 || audio.SampleRate <= 0 {
		return nil, fmt.Errorf("语音合成未生成音频")
	}
	return audio, nil
}

func playSpokenMessage(ctx context.Context, message string, speak func(context.Context, string) error, frames <-chan []int16) error {
	if err := speak(ctx, message); err != nil {
		return err
	}
	timer := time.NewTimer(150 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		drainFrames(frames)
		return nil
	}
}
