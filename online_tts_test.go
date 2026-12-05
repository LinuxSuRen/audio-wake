package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testSpeechWAV() []byte {
	raw := make([]byte, 48)
	copy(raw, "RIFF")
	binary.LittleEndian.PutUint32(raw[4:], uint32(len(raw)-8))
	copy(raw[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(raw[16:], 16)
	binary.LittleEndian.PutUint16(raw[20:], 1)
	binary.LittleEndian.PutUint16(raw[22:], 1)
	binary.LittleEndian.PutUint32(raw[24:], 24000)
	binary.LittleEndian.PutUint32(raw[28:], 48000)
	binary.LittleEndian.PutUint16(raw[32:], 2)
	binary.LittleEndian.PutUint16(raw[34:], 16)
	copy(raw[36:], "data")
	binary.LittleEndian.PutUint32(raw[40:], 4)
	binary.LittleEndian.PutUint16(raw[44:], 1234)
	binary.LittleEndian.PutUint16(raw[46:], 65535)
	return raw
}

func TestOnlineSpeechRequestAndWAV(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/speech" || r.Method != http.MethodPost {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Error("missing authorization")
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		for key, want := range map[string]string{
			"model": "voice-model", "voice": "voice-model:anna", "input": "你好", "response_format": "wav",
		} {
			if body[key] != want {
				t.Errorf("%s = %v, want %s", key, body[key], want)
			}
		}
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(testSpeechWAV())
	}))
	defer server.Close()
	audio, err := onlineSpeech(context.Background(), server.URL+"/v1", "voice-model", "voice-model:anna", "test-key", "你好")
	if err != nil {
		t.Fatal(err)
	}
	if audio.rate != 24000 || len(audio.samples) != 2 || audio.samples[0] != 1234 || audio.samples[1] != -1 {
		t.Fatalf("decoded audio = %+v", audio)
	}
}

func TestOnlineSpeechRejectsErrorsAndMalformedAudio(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		body   []byte
	}{
		{"unauthorized", http.StatusUnauthorized, []byte("test-key")},
		{"json response", http.StatusOK, []byte(`{"error":"failed"}`)},
		{"truncated wav", http.StatusOK, testSpeechWAV()[:46]},
		{"oversized", http.StatusOK, make([]byte, maxOnlineAudioBytes+1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = w.Write(tt.body)
			}))
			defer server.Close()
			_, err := onlineSpeech(context.Background(), server.URL, "model", "voice", "test-key", "你好")
			if err == nil || strings.Contains(err.Error(), "test-key") {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

func TestDecodeSpeechWAVRejectsUnsupportedAudio(t *testing.T) {
	raw := testSpeechWAV()
	binary.LittleEndian.PutUint16(raw[22:], 2)
	if _, err := decodeSpeechWAV(raw); err == nil {
		t.Fatal("stereo audio was accepted")
	}
}
