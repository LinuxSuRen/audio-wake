package main

import (
	"strings"
	"testing"
	"time"
)

func TestSpeakerTrainingCommandPhrases(t *testing.T) {
	for text, want := range map[string]bool{
		"声纹训练":     true,
		"开始声纹训练。":  true,
		"帮我训练一下声纹": true,
		"录入声纹":     true,
		"打开摄像头":    false,
		"声纹":       false,
		"":         false,
	} {
		if got := speakerTrainingCommand(text); got != want {
			t.Errorf("speakerTrainingCommand(%q) = %v, want %v", text, got, want)
		}
	}
	if !speakerTrainingCancelled("取消训练") || speakerTrainingCancelled("继续") {
		t.Error("cancellation detection is wrong")
	}
	if !speakerTrainingWantsNewProfile("新建档案") || !speakerTrainingWantsNewProfile("创建一个新的") || speakerTrainingWantsNewProfile("Rick") {
		t.Error("new-profile detection is wrong")
	}
}

func TestSpeakerStoreProfileByName(t *testing.T) {
	store := newTestSpeakerStore(t)
	data := freshSpeakerStoreData()
	data.ModelFingerprint = "model-hash"
	data.Dimension = 2
	data.Speakers = []speakerRecord{{ID: "speaker-a", Name: "Rick", Templates: [][]float32{{1, 0}}}}
	if err := store.save(data); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Rick", "rick", " Rick。"} {
		profile, found, err := store.ProfileByName(name)
		if err != nil || !found || profile.ID != "speaker-a" {
			t.Fatalf("ProfileByName(%q) = %+v, %v, %v", name, profile, found, err)
		}
	}
	if _, found, err := store.ProfileByName("不存在的名字"); err != nil || found {
		t.Fatalf("ProfileByName(missing) found = %v, err = %v", found, err)
	}
}

func TestSpeakerStoreAppendTemplatesIsBounded(t *testing.T) {
	store := newTestSpeakerStore(t)
	data := freshSpeakerStoreData()
	data.ModelFingerprint = "model-hash"
	data.Dimension = 2
	data.Speakers = []speakerRecord{{ID: "speaker-a", Name: "Rick", Templates: [][]float32{{1, 0}}}}
	if err := store.save(data); err != nil {
		t.Fatal(err)
	}
	extra := make([][]float32, maxSpeakerTemplates)
	for i := range extra {
		extra[i] = []float32{0, 1}
	}
	count, err := store.AppendTemplates("speaker-a", extra)
	if err != nil {
		t.Fatal(err)
	}
	if count != maxSpeakerTemplates {
		t.Fatalf("template count = %d, want capped at %d", count, maxSpeakerTemplates)
	}
	if _, err := store.AppendTemplates("missing", [][]float32{{1, 0}}); err == nil {
		t.Fatal("appending to a missing profile unexpectedly succeeded")
	}
}

func TestSpeakerStoreCreateProfile(t *testing.T) {
	store := newTestSpeakerStore(t)
	if err := store.bindModel("model-hash", 2); err != nil {
		t.Fatal(err)
	}
	id, err := store.CreateProfile("张三", [][]float32{{1, 0}, {0, 1}})
	if err != nil {
		t.Fatal(err)
	}
	profile, found, err := store.ProfileByName("张三")
	if err != nil || !found || profile.ID != id || len(profile.Templates) != 2 {
		t.Fatalf("created profile = %+v, found = %v, err = %v", profile, found, err)
	}
	if _, err := store.CreateProfile("", [][]float32{{1, 0}}); err == nil {
		t.Fatal("empty name was accepted")
	}
	if _, err := store.CreateProfile("李四", nil); err == nil {
		t.Fatal("profile without templates was accepted")
	}
}

func TestTrainingSimilarityReport(t *testing.T) {
	same := [][]float32{{1, 0}, {0.99, 0.02}}
	if got := trainingSimilarityReport(same); !strings.Contains(got, "相似度") {
		t.Fatalf("report = %q, want similarity range", got)
	}
	if got := trainingSimilarityReport([][]float32{{1, 0}}); got != "" {
		t.Fatalf("single embedding report = %q, want empty", got)
	}
}

func TestRecordTrainingUtteranceStopsAfterSilence(t *testing.T) {
	app := newApp(defaultConfig(), "")
	cfg := defaultConfig()
	cfg.WaitMS = 2000
	cfg.SilenceMS = 80
	cfg.VoiceThreshold = 0.01
	frames := make(chan []int16, 512)
	go func() {
		loud := make([]int16, frameSize)
		for i := range loud {
			loud[i] = 12000
		}
		silent := make([]int16, frameSize)
		for i := 0; i < 6; i++ {
			select {
			case frames <- loud:
			case <-time.After(time.Second):
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		for i := 0; i < 8; i++ {
			select {
			case frames <- silent:
			case <-time.After(time.Second):
				return
			}
			time.Sleep(30 * time.Millisecond)
		}
	}()
	done := make(chan struct{})
	var samples []float32
	var heard bool
	go func() {
		samples, heard = recordTrainingUtterance(t.Context(), app, cfg, frames)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("recording did not finish")
	}
	if !heard || len(samples) == 0 {
		t.Fatalf("recorded = heard:%v len:%d", heard, len(samples))
	}
}
