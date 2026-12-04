package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/gordonklaus/portaudio"
)

func TestHandlePromptPlaybackError(t *testing.T) {
	app := newApp(defaultConfig(), "")
	if err := handlePromptPlaybackError(app, fmt.Errorf("write: %w", portaudio.OutputUnderflowed)); err != nil {
		t.Fatalf("underflow should not stop listening: %v", err)
	}

	if len(app.logs) != 1 || !strings.Contains(app.logs[0].Text, "继续监听") {
		t.Fatalf("underflow should be reported: %+v", app.logs)
	}

	failure := errors.New("device unavailable")
	if err := handlePromptPlaybackError(app, failure); !errors.Is(err, failure) {
		t.Fatalf("unexpected playback error: %v", err)
	}
	if err := handlePromptPlaybackError(app, nil); err != nil {
		t.Fatalf("successful playback: %v", err)
	}
}

func TestPlayReadyPrompt(t *testing.T) {
	frames := make(chan []int16, 1)
	frames <- []int16{1}
	calls := 0
	play := func() error {
		calls++
		return nil
	}
	if err := playReadyPrompt(context.Background(), false, play, frames); err != nil || calls != 0 || len(frames) != 1 {
		t.Fatalf("disabled: err = %v, calls = %d, frames = %d", err, calls, len(frames))
	}
	if err := playReadyPrompt(context.Background(), true, play, frames); err != nil || calls != 1 || len(frames) != 0 {
		t.Fatalf("enabled: err = %v, calls = %d, frames = %d", err, calls, len(frames))
	}
}

func TestPlayReadyPromptFailureAndCancellation(t *testing.T) {
	frames := make(chan []int16, 1)
	frames <- []int16{1}
	want := errors.New("playback failed")
	err := playReadyPrompt(context.Background(), true, func() error { return want }, frames)
	if !errors.Is(err, want) || len(frames) != 0 {
		t.Fatalf("playback error = %v, remaining frames = %d", err, len(frames))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = playReadyPrompt(ctx, true, func() error {
		t.Error("played after cancellation")
		return nil
	}, frames)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation error = %v", err)
	}
}

func TestWritePCMContinuesAfterUnderflow(t *testing.T) {
	out := make([]int16, 2)
	var writes [][]int16
	err := writePCM(context.Background(), []int16{1, 2, 3, 4, 5}, out, func() error {
		writes = append(writes, append([]int16(nil), out...))
		if len(writes) == 1 {
			return portaudio.OutputUnderflowed
		}
		return nil
	})
	if !errors.Is(err, portaudio.OutputUnderflowed) {
		t.Fatalf("underflow error = %v", err)
	}
	if len(writes) != 3 || writes[1][0] != 3 || writes[2][0] != 5 || writes[2][1] != 0 {
		t.Fatalf("writes = %v", writes)
	}
}

func TestWritePCMStopsOnOtherError(t *testing.T) {
	want := errors.New("device failure")
	calls := 0
	err := writePCM(context.Background(), []int16{1, 2, 3}, make([]int16, 1), func() error {
		calls++
		return want
	})
	if !errors.Is(err, want) || calls != 1 {
		t.Fatalf("error = %v, writes = %d", err, calls)
	}
}
