package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const maxOnlineAudioBytes = 16 << 20

type synthesizedAudio struct {
	samples []int16
	rate    int
}

func onlineSpeech(ctx context.Context, baseURL, model, voice, apiKey, text string) (synthesizedAudio, error) {
	base := strings.TrimRight(baseURL, "/")
	if !strings.HasSuffix(base, "/audio/speech") {
		if !strings.HasSuffix(base, "/v1") {
			base += "/v1"
		}
		base += "/audio/speech"
	}
	body, err := json.Marshal(map[string]any{
		"model": model, "voice": voice, "input": text, "response_format": "wav",
	})
	if err != nil {
		return synthesizedAudio{}, fmt.Errorf("编码在线语音请求失败: %w", err)
	}
	requestCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, base, bytes.NewReader(body))
	if err != nil {
		return synthesizedAudio{}, fmt.Errorf("创建在线语音请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return synthesizedAudio{}, fmt.Errorf("连接在线语音服务失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return synthesizedAudio{}, fmt.Errorf("在线语音服务返回 HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxOnlineAudioBytes+1))
	if err != nil {
		return synthesizedAudio{}, fmt.Errorf("读取在线语音失败: %w", err)
	}
	if len(raw) > maxOnlineAudioBytes {
		return synthesizedAudio{}, fmt.Errorf("在线语音响应过大")
	}
	return decodeSpeechWAV(raw)
}

func decodeSpeechWAV(raw []byte) (synthesizedAudio, error) {
	if len(raw) < 12 || string(raw[:4]) != "RIFF" || string(raw[8:12]) != "WAVE" ||
		uint64(binary.LittleEndian.Uint32(raw[4:8]))+8 != uint64(len(raw)) {
		return synthesizedAudio{}, fmt.Errorf("在线语音响应不是有效的 WAV 音频")
	}
	var rate int
	var samples []int16
	for pos := 12; pos < len(raw); {
		if len(raw)-pos < 8 {
			return synthesizedAudio{}, fmt.Errorf("WAV 数据块不完整")
		}
		name := string(raw[pos : pos+4])
		size := uint64(binary.LittleEndian.Uint32(raw[pos+4 : pos+8]))
		pos += 8
		if size > uint64(len(raw)-pos) {
			return synthesizedAudio{}, fmt.Errorf("WAV 数据块长度无效")
		}
		chunk := raw[pos : pos+int(size)]
		switch name {
		case "fmt ":
			if len(chunk) < 16 || binary.LittleEndian.Uint16(chunk[0:2]) != 1 ||
				binary.LittleEndian.Uint16(chunk[2:4]) != 1 || binary.LittleEndian.Uint16(chunk[14:16]) != 16 ||
				binary.LittleEndian.Uint16(chunk[12:14]) != 2 {
				return synthesizedAudio{}, fmt.Errorf("在线语音需要单声道 16 位 PCM WAV")
			}
			rate = int(binary.LittleEndian.Uint32(chunk[4:8]))
			if rate < 8000 || rate > 192000 {
				return synthesizedAudio{}, fmt.Errorf("在线语音采样率无效")
			}
		case "data":
			if len(samples) != 0 || len(chunk) == 0 || len(chunk)%2 != 0 {
				return synthesizedAudio{}, fmt.Errorf("在线语音采样数据无效")
			}
			samples = make([]int16, len(chunk)/2)
			for i := range samples {
				samples[i] = int16(binary.LittleEndian.Uint16(chunk[i*2:]))
			}
		}
		pos += int(size)
		if size%2 != 0 {
			if pos >= len(raw) {
				return synthesizedAudio{}, fmt.Errorf("WAV 数据块缺少填充")
			}
			pos++
		}
	}
	if rate == 0 || len(samples) == 0 {
		return synthesizedAudio{}, fmt.Errorf("在线语音缺少格式或采样数据")
	}
	return synthesizedAudio{samples: samples, rate: rate}, nil
}
