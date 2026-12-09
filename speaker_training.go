package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	sherpa "github.com/k2-fsa/sherpa-onnx-go/sherpa_onnx"
)

// 声纹训练：通过朗读多段文字主动补充说话人模板，提升匹配命中率。
// 触发方式：对设备说「声纹训练」。训练期间暂停意图解析，
// 说「取消」可以随时退出。

// 训练文本覆盖长句、短句、数字和日常指令，尽量贴近真实使用时的语调。
var speakerTrainingSentences = []string{
	"今天天气真不错，我们出去走走吧",
	"小派，帮我打开客厅的灯",
	"一二三四五六七八九十",
	"我的声音就是最好的密码",
	"请在明天上午八点提醒我开会",
	"关闭所有摄像头",
}

// speakerTrainingCommand 判断一句话是否请求进入声纹训练。
func speakerTrainingCommand(text string) bool {
	normalized := normalizeIntentText(text)
	if normalized == "" {
		return false
	}
	if strings.Contains(normalized, "声纹训练") {
		return true
	}
	// 兼容「帮我训练一下声纹」「录入声纹」等说法。
	if strings.Contains(normalized, "声纹") {
		for _, verb := range []string{"训练", "录入", "学习"} {
			if strings.Contains(normalized, verb) {
				return true
			}
		}
	}
	return false
}

func speakerTrainingCancelled(text string) bool {
	normalized := normalizeIntentText(text)
	return strings.Contains(normalized, "取消")
}

func speakerTrainingWantsNewProfile(text string) bool {
	normalized := normalizeIntentText(text)
	return strings.Contains(normalized, "新建") || strings.Contains(normalized, "新档案") ||
		strings.Contains(normalized, "创建") || strings.Contains(normalized, "新的")
}

// runSpeakerTraining 执行一次完整的声纹训练会话：
// 确定目标档案（可靠识别直接用；否则语音询问档案名或新建）→
// 逐句引导朗读 → 质量门 + 嵌入提取 → 追加模板并汇报结果。
// 调用发生在引擎主循环内部，此期间训练函数独占 frames 通道。
func runSpeakerTraining(ctx context.Context, c Config, a *App, synth *voiceSynthesizer,
	frames <-chan []int16, speakers *speakerRecognizer, rec *sherpa.OfflineRecognizer,
	identity speakerIdentity) error {

	speak := func(text string) {
		a.setStatus("speaking")
		a.log("intent", text)
		if err := playSpokenMessage(ctx, text, synth.speak, frames); err != nil && ctx.Err() == nil {
			a.log("error", fmt.Sprintf("语音播报失败：%v。请查看文字提示", err))
		}
	}
	listen := func() (string, []float32, bool) {
		samples, heard := recordTrainingUtterance(ctx, a, c, frames)
		if !heard {
			return "", nil, false
		}
		return transcribe(rec, samples), samples, true
	}

	profileID := ""
	newProfileName := ""
	displayName := "新档案"
	if identity.Reliable && identity.ID != "" {
		profileID = identity.ID
		displayName = identity.Name
	} else {
		speak("请说出要训练的档案名称，或说新建档案。")
		text, _, heard := listen()
		if !heard {
			speak("没有听到回答，声纹训练结束。")
			return nil
		}
		if speakerTrainingCancelled(text) {
			speak("已取消声纹训练。")
			return nil
		}
		if speakerTrainingWantsNewProfile(text) {
			speak("请说出新档案的名字。")
			name, _, heard := listen()
			if !heard {
				speak("没有听到回答，声纹训练结束。")
				return nil
			}
			if speakerTrainingCancelled(name) {
				speak("已取消声纹训练。")
				return nil
			}
			name = strings.TrimSpace(name)
			if !validSpeakerName(name) {
				speak("这个名字不能用作档案名，声纹训练结束。")
				return nil
			}
			newProfileName = name
			displayName = name
		} else {
			profile, found, err := newSpeakerStore(a.cfgPath).ProfileByName(text)
			if err != nil {
				return err
			}
			if !found {
				speak(fmt.Sprintf("没有找到叫%s的档案，声纹训练结束。可以在设置的声纹与身份里查看已有档案。", clipText(text, 30)))
				return nil
			}
			profileID = profile.ID
			displayName = profile.Name
		}
	}

	speak(fmt.Sprintf("开始为%s训练声纹，一共%d句话，请跟我读。", displayName, len(speakerTrainingSentences)))
	var embeddings [][]float32
	for i, sentence := range speakerTrainingSentences {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		speak(fmt.Sprintf("第%d句，请跟我读：%s", i+1, sentence))
		text, samples, heard := listen()
		if !heard {
			speak("没有听到，跳过这句。")
			continue
		}
		if speakerTrainingCancelled(text) {
			speak("已取消声纹训练。")
			return nil
		}
		embedding, err := speakers.ExtractEmbedding(samples)
		if err != nil {
			// 质量不足时给一次重读机会。
			speak("这段太短或太吵，请再读一遍这句。")
			if text, samples, heard = listen(); heard && !speakerTrainingCancelled(text) {
				embedding, err = speakers.ExtractEmbedding(samples)
			}
		}
		if err != nil {
			speak("这句没有录入，继续下一句。")
			a.log("info", fmt.Sprintf("声纹训练：第 %d 句未通过质量门：%v", i+1, err))
			continue
		}
		embeddings = append(embeddings, embedding)
		a.log("info", fmt.Sprintf("声纹训练：已录入第 %d/%d 句", i+1, len(speakerTrainingSentences)))
	}

	if len(embeddings) == 0 {
		speak("没有录入任何一段，声纹训练失败。")
		return nil
	}
	store := newSpeakerStore(a.cfgPath)
	if profileID != "" {
		if _, err := store.AppendTemplates(profileID, embeddings); err != nil {
			return err
		}
	} else if _, err := store.CreateProfile(newProfileName, embeddings); err != nil {
		return err
	}
	speak(fmt.Sprintf("声纹训练完成，为%s成功录入%d段声音，可以正常使用了。", displayName, len(embeddings)))
	a.log("info", fmt.Sprintf("声纹训练完成：%s 新增 %d 段模板%s", displayName, len(embeddings), trainingSimilarityReport(embeddings)))
	return nil
}

// trainingSimilarityReport 汇报训练模板之间的相似度范围，帮助校准匹配阈值。
func trainingSimilarityReport(embeddings [][]float32) string {
	if len(embeddings) < 2 {
		return ""
	}
	minScore, maxScore := 2.0, -2.0
	for i := range embeddings {
		for j := i + 1; j < len(embeddings); j++ {
			score, err := cosineSimilarity(embeddings[i], embeddings[j])
			if err != nil {
				return ""
			}
			minScore = min(minScore, score)
			maxScore = max(maxScore, score)
		}
	}
	return fmt.Sprintf("（同批模板相似度 %.2f～%.2f，匹配阈值可略低于下限）", minScore, maxScore)
}

// recordTrainingUtterance 从麦克风帧中录一句话：
// 等待开口不超过 WaitMS，静音 SilenceMS 或超过 MaxSpeechMS 结束。
func recordTrainingUtterance(ctx context.Context, a *App, c Config, frames <-chan []int16) ([]float32, bool) {
	wait := time.Duration(c.WaitMS) * time.Millisecond
	silence := time.Duration(c.SilenceMS) * time.Millisecond
	maxSpeech := time.Duration(c.MaxSpeechMS) * time.Millisecond

	a.setStatus("waiting")
	var speech []float32
	heard := false
	listenStart := time.Now()
	lastVoice := listenStart
	var voiceStart time.Time

	for ctx.Err() == nil {
		var frame []int16
		select {
		case <-ctx.Done():
			return nil, false
		case frame = <-frames:
		}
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
			// 还没开口：只保留最近 300ms 前置缓冲，不把等待静音送进嵌入模型。
			if keep := sampleRate * 3 / 10; len(speech) > keep {
				speech = speech[len(speech)-keep:]
			}
			if time.Since(listenStart) > wait {
				return nil, false
			}
			continue
		}
		if time.Since(lastVoice) > silence || time.Since(voiceStart) > maxSpeech {
			return speech, true
		}
	}
	return nil, false
}
