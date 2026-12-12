package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gordonklaus/portaudio"
	sherpa "github.com/k2-fsa/sherpa-onnx-go/sherpa_onnx"
)

const (
	sampleRate = 16000
	frameSize  = 512
)

func kwsTokensPath(kwsDir string) string {
	return filepath.Join(kwsDir, "tokens.txt")
}

func loadPrompt(path string) ([]int16, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(raw)%2 != 0 {
		return nil, fmt.Errorf("提示音不是 16-bit 采样: %s", path)
	}
	pcm := make([]int16, len(raw)/2)
	for i := range pcm {
		pcm[i] = int16(binary.LittleEndian.Uint16(raw[i*2:]))
	}
	return pcm, nil
}

// playPCM 用 PortAudio 输出播放提示音（不依赖外部播放器）。
func playPCM(pcm []int16) error {
	return playPCMAtRate(context.Background(), pcm, sampleRate)
}

func handlePromptPlaybackError(a *App, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, portaudio.OutputUnderflowed) {
		a.log("error", fmt.Sprintf("播放提示音时输出缓冲不足，将继续监听: %v", err))
		return nil
	}
	return fmt.Errorf("播放提示音失败: %w", err)
}

func playPCMAtRate(ctx context.Context, pcm []int16, rate int) error {
	out := make([]int16, frameSize)
	stream, err := portaudio.OpenDefaultStream(0, 1, float64(rate), len(out), &out)
	if err != nil {
		return err
	}
	defer stream.Close()
	if err := stream.Start(); err != nil {
		return err
	}
	defer stream.Stop()

	return writePCM(ctx, pcm, out, stream.Write)
}

func writePCM(ctx context.Context, pcm, out []int16, write func() error) error {
	var underflow error
	for i := 0; i < len(pcm); {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := len(out)
		if remaining := len(pcm) - i; remaining < n {
			n = remaining
		}
		clear(out)
		copy(out, pcm[i:i+n])
		if err := write(); err != nil {
			if !errors.Is(err, portaudio.OutputUnderflowed) {
				return err
			}
			underflow = err
		}
		i += n
	}
	return underflow
}

func requireFile(path, desc string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%s不存在: %s", desc, path)
	}
	if info.IsDir() {
		return fmt.Errorf("%s是目录，不是文件: %s", desc, path)
	}
	return nil
}

func newSpotter(ctx context.Context, c Config, models *modelManager) (*sherpa.KeywordSpotter, *sherpa.OnlineStream, error) {
	dir, err := models.prepare(ctx, kwsModelSpec, c.KwsDir)
	if err != nil {
		return nil, nil, err
	}
	encoder := filepath.Join(dir, "encoder-epoch-13-avg-2-chunk-16-left-64.int8.onnx")
	decoder := filepath.Join(dir, "decoder-epoch-13-avg-2-chunk-16-left-64.onnx")
	joiner := filepath.Join(dir, "joiner-epoch-13-avg-2-chunk-16-left-64.int8.onnx")
	tokens := kwsTokensPath(dir)
	for _, f := range []struct{ path, desc string }{
		{encoder, "唤醒模型 encoder"},
		{decoder, "唤醒模型 decoder"},
		{joiner, "唤醒模型 joiner"},
		{tokens, "唤醒模型 tokens.txt"},
		{c.KeywordsFile, "关键词文件"},
	} {
		if err := requireFile(f.path, f.desc); err != nil {
			return nil, nil, err
		}
	}

	cfg := sherpa.KeywordSpotterConfig{
		FeatConfig: sherpa.FeatureConfig{SampleRate: sampleRate, FeatureDim: 80},
		ModelConfig: sherpa.OnlineModelConfig{
			Transducer: sherpa.OnlineTransducerModelConfig{
				Encoder: encoder,
				Decoder: decoder,
				Joiner:  joiner,
			},
			Tokens:     tokens,
			NumThreads: 2,
			Provider:   "cpu",
		},
		KeywordsFile:      c.KeywordsFile,
		KeywordsThreshold: float32(c.KeywordsThreshold),
	}
	spotter := sherpa.NewKeywordSpotter(&cfg)
	if spotter == nil {
		return nil, nil, fmt.Errorf("创建唤醒词检测器失败，请检查模型和关键词文件")
	}
	stream := sherpa.NewKeywordStream(spotter)
	if stream == nil {
		sherpa.DeleteKeywordSpotter(spotter)
		return nil, nil, fmt.Errorf("创建唤醒词音频流失败")
	}
	return spotter, stream, nil
}

func newRecognizer(ctx context.Context, c Config, models *modelManager) (*sherpa.OfflineRecognizer, error) {
	dir, err := models.prepare(ctx, asrModelSpec, c.AsrDir)
	if err != nil {
		return nil, err
	}
	model := filepath.Join(dir, "model.int8.onnx")
	tokens := filepath.Join(dir, "tokens.txt")
	for _, f := range []struct{ path, desc string }{
		{model, "ASR 模型"},
		{tokens, "ASR tokens.txt"},
	} {
		if err := requireFile(f.path, f.desc); err != nil {
			return nil, err
		}
	}

	cfg := sherpa.OfflineRecognizerConfig{
		FeatConfig: sherpa.FeatureConfig{SampleRate: sampleRate, FeatureDim: 80},
		ModelConfig: sherpa.OfflineModelConfig{
			Paraformer: sherpa.OfflineParaformerModelConfig{Model: model},
			Tokens:     tokens,
			NumThreads: 2,
			Provider:   "cpu",
		},
		DecodingMethod: "greedy_search",
	}
	rec := sherpa.NewOfflineRecognizer(&cfg)
	if rec == nil {
		return nil, fmt.Errorf("创建语音识别器失败，请检查 ASR 模型")
	}
	return rec, nil
}

func rms(samples []int16) float64 {
	if len(samples) == 0 {
		return 0
	}
	var sum float64
	for _, s := range samples {
		v := float64(s) / 32768.0
		sum += v * v
	}
	return math.Sqrt(sum / float64(len(samples)))
}

func toFloat32(in []int16) []float32 {
	out := make([]float32, len(in))
	for i, s := range in {
		out[i] = float32(s) / 32768.0
	}
	return out
}

func transcribe(rec *sherpa.OfflineRecognizer, samples []float32) string {
	if len(samples) == 0 {
		return ""
	}
	stream := sherpa.NewOfflineStream(rec)
	defer sherpa.DeleteOfflineStream(stream)
	stream.AcceptWaveform(sampleRate, samples)
	rec.Decode(stream)
	result := stream.GetResult()
	if result == nil {
		return ""
	}
	return result.Text
}

func drainFrames(frames <-chan []int16) {
	for {
		select {
		case <-frames:
		default:
			return
		}
	}
}

func playReadyPrompt(ctx context.Context, enabled bool, play func() error, frames <-chan []int16) error {
	if !enabled {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := play()
	timer := time.NewTimer(150 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		drainFrames(frames)
		return err
	}
}

type microphoneAudio struct {
	initialize func() error
	terminate  func() error
	open       func() (*portaudio.Stream, error)
}

func openMicrophone(ctx context.Context, retryDelay time.Duration, audio microphoneAudio, log func(string, string)) (*portaudio.Stream, error) {
	const maxAttempts = 5
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := audio.initialize(); err != nil {
			return nil, fmt.Errorf("初始化 PortAudio 失败: %w", err)
		}
		mic, err := audio.open()
		if err == nil {
			// 成功后由调用方关闭麦克风并终止 PortAudio。
			return mic, nil
		}
		// PortAudio 缓存设备列表，重试前必须终止并重新初始化。
		if cleanupErr := audio.terminate(); cleanupErr != nil {
			return nil, errors.Join(fmt.Errorf("打开麦克风失败: %w", err), fmt.Errorf("终止 PortAudio 失败: %w", cleanupErr))
		}
		if !errors.Is(err, portaudio.NoDefaultInputDevice) {
			return nil, fmt.Errorf("打开麦克风失败: %w", err)
		}
		if attempt == maxAttempts {
			return nil, fmt.Errorf("打开麦克风失败（已尝试 %d 次，请检查默认输入设备和麦克风权限）: %w", attempt, err)
		}
		log("info", fmt.Sprintf("未检测到默认麦克风（第 %d/%d 次尝试）: %v，将在 %s 后重新加载音频设备", attempt, maxAttempts, err, retryDelay))
		timer := time.NewTimer(retryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func runEngine(ctx context.Context, c Config, a *App) error {
	a.setStatus("loading")
	a.log("info", "正在加载唤醒模型和识别模型…")
	models := newModelManager(c, func(kind, text string) {
		a.log(kind, text)
		log.Printf("%s", text)
	})
	models.cleanupStale()
	a.log("info", "模型目录："+models.root)
	if models.mirror != "" {
		a.log("info", "模型下载代理："+models.mirror)
	} else {
		a.log("info", "模型下载：直连官方地址")
	}

	prompt, err := loadPrompt(c.PromptFile)
	if err != nil {
		return fmt.Errorf("读取提示音失败: %w", err)
	}

	spotter, kwStream, err := newSpotter(ctx, c, models)
	if err != nil {
		return err
	}
	defer sherpa.DeleteKeywordSpotter(spotter)
	defer sherpa.DeleteOnlineStream(kwStream)

	rec, err := newRecognizer(ctx, c, models)
	if err != nil {
		return err
	}
	defer sherpa.DeleteOfflineRecognizer(rec)

	var speakers *speakerRecognizer
	if c.SpeakerEnabled {
		speakers, err = newSpeakerRecognizer(ctx, a.cfgPath, speakerOptions{
			Model: c.SpeakerModel, MatchThreshold: c.SpeakerMatchThreshold,
			NewThreshold: c.SpeakerNewThreshold, Margin: c.SpeakerMargin,
			MinSpeechMS: c.SpeakerMinSpeechMS,
		}, models)
		if err != nil {
			return fmt.Errorf("加载声纹模型失败（可在设置中关闭声纹）: %w", err)
		}
		defer speakers.Close()
	}

	// 语音识别错别字纠错：仅在启用大模型意图时启用，失败时自动跳过。
	var corrector *llmClient
	if c.IntentUsesLLM() && strings.TrimSpace(c.LLMURL) != "" {
		corrector = newLLMClient(c)
	}
	frames := make(chan []int16, 256)
	// 用回调模式采集：主循环播放提示音或识别时也不会漏读，
	// 回调里只做拷贝和非阻塞入队，避免阻塞音频线程。
	mic, err := openMicrophone(ctx, time.Second, microphoneAudio{
		initialize: portaudio.Initialize,
		terminate:  portaudio.Terminate,
		open: func() (*portaudio.Stream, error) {
			return portaudio.OpenDefaultStream(1, 0, sampleRate, frameSize, func(buf []int16) {
				frame := make([]int16, len(buf))
				copy(frame, buf)
				select {
				case frames <- frame:
				default:
					// 队列满时丢弃最旧的压力交给主循环 drain，不阻塞音频线程。
				}
			})
		},
	}, a.log)
	if err != nil {
		return err
	}
	defer portaudio.Terminate()
	if err := mic.Start(); err != nil {
		mic.Close()
		return fmt.Errorf("启动麦克风失败: %w", err)
	}
	defer func() {
		mic.Abort()
		mic.Close()
	}()

	a.mu.Lock()
	voicePrompts := a.voicePrompts
	a.mu.Unlock()
	synth := newVoiceSynthesizer(c, a, models)
	defer synth.close()

	if err := playReadyPrompt(ctx, c.ReadyPrompt, func() error {
		return a.speakGreeting(ctx, c, true, synth, prompt)
	}, frames); err != nil && ctx.Err() == nil {
		if errors.Is(err, portaudio.OutputUnderflowed) {
			a.log("error", fmt.Sprintf("就绪提示音播放时输出缓冲不足: %v", err))
		} else {
			a.log("error", fmt.Sprintf("播放就绪提示音失败: %v", err))
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	a.setStatus("listening")
	a.log("info", fmt.Sprintf("正在监听「%s」", c.WakeWord))

	const (
		stateWake = iota
		statePrompt
		stateListen
	)
	state := stateWake
	var speech []float32
	var lastVoice, listenStart, voiceStart time.Time
	heard := false

	wait := time.Duration(c.WaitMS) * time.Millisecond
	silence := time.Duration(c.SilenceMS) * time.Millisecond
	maxSpeech := time.Duration(c.MaxSpeechMS) * time.Millisecond

	for ctx.Err() == nil {
		var pendingPrompts <-chan spokenMessage
		if state == stateWake {
			pendingPrompts = voicePrompts
		}
		select {
		case <-ctx.Done():
			break
		case message := <-pendingPrompts:
			a.setStatus("speaking")
			err := playSpokenMessage(ctx, message.text, synth.speak, frames)
			if err != nil {
				if ctx.Err() == nil {
					a.log("error", fmt.Sprintf("语音播报失败: %v。请查看文字提示", err))
					drainFrames(frames)
					spotter.Reset(kwStream)
					state = stateWake
					a.setStatus("listening")
				}
				continue
			}
			spotter.Reset(kwStream)
			if !message.waitForReply {
				state = stateWake
				a.setStatus("listening")
				continue
			}
			a.setStatus("waiting")
			a.log("info", "请直接回答…")
			speech = nil
			heard = false
			listenStart = time.Now()
			lastVoice = listenStart
			state = stateListen
		case frame := <-frames:
			switch state {
			case stateWake:
				kwStream.AcceptWaveform(sampleRate, toFloat32(frame))
				for spotter.IsReady(kwStream) {
					spotter.Decode(kwStream)
					result := spotter.GetResult(kwStream)
					if result == nil || result.Keyword == "" {
						continue
					}
					a.log("wake", fmt.Sprintf("检测到唤醒词：%s", result.Keyword))
					spotter.Reset(kwStream)
					state = statePrompt
					break
				}

			case statePrompt:
				a.setStatus("prompt")
				if err := handlePromptPlaybackError(a, a.speakGreeting(ctx, c, false, synth, prompt)); err != nil {
					return err
				}
				// 等输出缓冲里的尾音播完，再丢弃播放期间采集到的声音，
				// 避免把自己的提示音当成用户说话。
				timer := time.NewTimer(150 * time.Millisecond)
				select {
				case <-ctx.Done():
					timer.Stop()
					return nil
				case <-timer.C:
					drainFrames(frames)
				}
				a.setStatus("waiting")
				a.log("info", "请说…")
				speech = nil
				heard = false
				listenStart = time.Now()
				lastVoice = listenStart
				state = stateListen

			case stateListen:
				if rms(frame) > c.VoiceThreshold {
					if !heard {
						voiceStart = time.Now()
						a.setStatus("hearing")
					}
					heard = true
					lastVoice = time.Now()
				}
				speech = append(speech, toFloat32(frame)...)

				if !heard {
					// 还等用户开口：只保留最近 300ms 作为前置缓冲，
					// 避免把整段等待静音送进 ASR。
					if keep := sampleRate * 3 / 10; len(speech) > keep {
						speech = speech[len(speech)-keep:]
					}
					if time.Since(listenStart) > wait {
						a.log("info", "没听到说话，继续监听")
						a.setStatus("listening")
						speech = nil
						drainFrames(frames)
						state = stateWake
					}
					break
				}

				elapsed := time.Since(lastVoice)
				tooLong := time.Since(voiceStart) > maxSpeech
				if elapsed > silence || tooLong {
					a.setStatus("recognizing")
					identity := speakerIdentity{}
					text := transcribe(rec, speech)
					if text != "" {
						if speakers != nil {
							identity, err = speakers.Identify(speech)
							if err != nil {
								return fmt.Errorf("声纹识别失败: %w", err)
							}
						}
						if identity.Reliable {
							if name := speakerSelfName(text); name != "" {
								if err := newSpeakerStore(a.cfgPath).Rename(identity.ID, name); err != nil {
									return fmt.Errorf("更新说话人姓名失败: %w", err)
								}
								identity.Name = name
							}
						}
						if speakers != nil && speakerTrainingCommand(text) {
							// 声纹训练：训练期间独占音频帧，结束后由下方收尾逻辑回到唤醒监听。
							a.log("wake", "进入声纹训练")
							if err := runSpeakerTraining(ctx, c, a, synth, frames, speakers, rec, identity); err != nil {
								if ctx.Err() == nil {
									a.log("error", fmt.Sprintf("声纹训练失败：%v", err))
								}
							}
						} else {
							if corrector != nil {
								if corrected := a.correctSpeechText(ctx, corrector, text); corrected != text {
									a.log("info", fmt.Sprintf("语音纠错：%s → %s", clipText(text, 60), clipText(corrected, 60)))
									text = corrected
								}
							}
							request := newIntentRequest(text, identity)
							a.logFor(context.WithValue(ctx, speakerTurnKey{}, speakerTurn{Speaker: identity, RequestID: request.RequestID}), "speech", text)
							a.dispatchIntent(request)
						}
					} else {
						a.log("info", "没有识别到内容")
					}
					speech = nil
					heard = false
					// 识别期间积压的音频也丢掉，避免回到监听后立刻误触发。
					drainFrames(frames)
					state = stateWake
					a.log("info", "继续监听")
					a.setStatus("listening")
				}
			}
		}
	}

	return nil
}
