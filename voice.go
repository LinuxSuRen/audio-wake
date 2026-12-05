package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gordonklaus/portaudio"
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
		count := len(a.voicePrompts)
		for i := 0; i < count; i++ {
			select {
			case message := <-a.voicePrompts:
				if !message.waitForReply {
					a.voicePrompts <- message
				}
			default:
				return
			}
		}
	}
}

func (a *App) greeting(ctx context.Context, cfg Config, ready bool) string {
	fallback := "我在，请说。"
	event := "用户刚说了唤醒词，正在等待用户说话。"
	if ready {
		fallback = "语音助手已就绪。"
		event = "语音监听刚刚启动，已准备好接收唤醒词。"
	}
	if !cfg.IntentUsesLLM() {
		return fallback
	}
	a.mu.Lock()
	lastText, lastResult, lastError, lastAt := a.intent.LastText, a.intent.LastResult, a.intent.LastError, a.intentLastAt
	a.mu.Unlock()
	if !ready && !lastAt.IsZero() && time.Since(lastAt) <= dialogueIdleTimeout {
		event += fmt.Sprintf("最近一轮用户说：%s；助手的结果：%s；错误：%s。",
			clipText(lastText, 120), clipText(lastResult, 120), clipText(lastError, 120))
	}
	promptCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	text, err := newLLMClient(cfg).greeting(promptCtx, event)
	if err != nil {
		if ctx.Err() == nil {
			a.log("error", "生成语音提示失败，使用本地提示: "+err.Error())
		}
		return fallback
	}
	return text
}

func (a *App) speakGreeting(ctx context.Context, cfg Config, ready bool, synth *voiceSynthesizer, prompt []int16) error {
	text := a.greeting(ctx, cfg, ready)
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := synth.speak(ctx, text); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, portaudio.OutputUnderflowed) {
			a.log("error", fmt.Sprintf("语音提示播放时输出缓冲不足: %v", err))
			return nil
		}
		a.log("error", fmt.Sprintf("语音提示合成失败，使用提示音: %v", err))
		return playPCMAtRate(ctx, prompt, sampleRate)
	}
	return nil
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
	dir            string
	engine         string
	onlineURL      string
	onlineModel    string
	onlineVoice    string
	onlineAPIKey   string
	onlineRetryAt  time.Time
	offlineTooSlow bool
	log            func(string, string)
	tts            *sherpa.OfflineTts
}

func (v *voiceSynthesizer) close() {
	if v.tts != nil {
		sherpa.DeleteOfflineTts(v.tts)
	}
}

func (v *voiceSynthesizer) speak(ctx context.Context, text string) error {
	audio, useEspeak, err := selectSpeech(ctx, v.engine, v.onlineURL != "" && time.Now().After(v.onlineRetryAt),
		func(ctx context.Context) (synthesizedAudio, error) {
			audio, err := onlineSpeech(ctx, v.onlineURL, v.onlineModel, v.onlineVoice, v.onlineAPIKey, text)
			if err != nil && ctx.Err() == nil {
				v.onlineRetryAt = time.Now().Add(30 * time.Second)
			}
			return audio, err
		},
		func(ctx context.Context) (synthesizedAudio, error) {
			return v.generateOffline(ctx, func(ctx context.Context) (synthesizedAudio, error) {
				audio, err := v.generate(ctx, text)
				if err != nil {
					return synthesizedAudio{}, err
				}
				pcm := make([]int16, len(audio.Samples))
				for i, sample := range audio.Samples {
					pcm[i] = int16(max(-1, min(1, sample)) * 32767)
				}
				return synthesizedAudio{samples: pcm, rate: audio.SampleRate}, nil
			})
		}, v.log)
	if err != nil {
		return err
	}
	if useEspeak {
		return speakWithEspeak(ctx, text)
	}
	err = playPCMAtRate(ctx, audio.samples, audio.rate)
	if errors.Is(err, portaudio.OutputUnderflowed) {
		if v.log != nil {
			v.log("error", fmt.Sprintf("语音播放时输出缓冲不足: %v", err))
		}
		return nil
	}
	return err
}

func (v *voiceSynthesizer) generateOffline(ctx context.Context, generate func(context.Context) (synthesizedAudio, error)) (synthesizedAudio, error) {
	if v.engine == ttsEngineAuto && v.offlineTooSlow {
		return synthesizedAudio{}, fmt.Errorf("离线语音之前生成过慢")
	}
	parent := ctx
	if v.engine == ttsEngineAuto {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
	}
	audio, err := generate(ctx)
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	if v.engine == ttsEngineAuto && parent.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		v.offlineTooSlow = true
	}
	return audio, err
}

func selectSpeech(ctx context.Context, engine string, onlineEnabled bool,
	online, offline func(context.Context) (synthesizedAudio, error), log func(string, string),
) (synthesizedAudio, bool, error) {
	if engine == ttsEngineEspeak {
		return synthesizedAudio{}, true, nil
	}
	if engine != "" && engine != ttsEngineAuto && engine != ttsEngineOnline && engine != ttsEngineSherpa {
		return synthesizedAudio{}, false, fmt.Errorf("语音合成方式无效: %q", engine)
	}
	attempt := func(name string, generate func(context.Context) (synthesizedAudio, error)) (synthesizedAudio, bool) {
		audio, err := generate(ctx)
		if err == nil {
			return audio, true
		}
		if ctx.Err() == nil && log != nil {
			log("error", fmt.Sprintf("%s语音合成失败，尝试备用方式: %v", name, err))
		}
		return synthesizedAudio{}, false
	}
	if (engine == ttsEngineAuto || engine == ttsEngineOnline) && onlineEnabled {
		if audio, ok := attempt("在线", online); ok {
			return audio, false, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return synthesizedAudio{}, false, err
	}
	if engine == "" || engine == ttsEngineSherpa || engine == ttsEngineAuto {
		if audio, ok := attempt("离线", offline); ok {
			return audio, false, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return synthesizedAudio{}, false, err
	}
	return synthesizedAudio{}, true, nil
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
