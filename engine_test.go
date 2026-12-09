package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gordonklaus/portaudio"
)

func TestOpenMicrophone(t *testing.T) {
	failure := errors.New("device failure")
	tests := []struct {
		name        string
		openErrors  []error
		initError   error
		stopError   error
		wantError   error
		wantEvents  string
		wantRetries int
	}{
		{name: "ready", wantEvents: "init open"},
		{
			name: "device appears after refresh",
			openErrors: []error{
				portaudio.NoDefaultInputDevice,
				fmt.Errorf("default input: %w", portaudio.NoDefaultInputDevice),
			},
			wantEvents: "init open stop init open stop init open", wantRetries: 2,
		},
		{
			name: "retry limit", openErrors: []error{
				portaudio.NoDefaultInputDevice, portaudio.NoDefaultInputDevice,
				portaudio.NoDefaultInputDevice, portaudio.NoDefaultInputDevice,
				portaudio.NoDefaultInputDevice,
			},
			wantError:  portaudio.NoDefaultInputDevice,
			wantEvents: "init open stop init open stop init open stop init open stop init open stop", wantRetries: 4,
		},
		{
			name: "other error", openErrors: []error{failure},
			wantError: failure, wantEvents: "init open stop",
		},
		{
			name: "initialization failure", initError: failure,
			wantError: failure, wantEvents: "init",
		},
		{
			name: "cleanup failure", openErrors: []error{portaudio.NoDefaultInputDevice}, stopError: failure,
			wantError: failure, wantEvents: "init open stop",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var events []string
			opens, retries := 0, 0
			wantMic := &portaudio.Stream{}
			mic, err := openMicrophone(context.Background(), 0, microphoneAudio{
				initialize: func() error {
					events = append(events, "init")
					return tt.initError
				},
				terminate: func() error {
					events = append(events, "stop")
					return tt.stopError
				},
				open: func() (*portaudio.Stream, error) {
					events = append(events, "open")
					opens++
					if opens <= len(tt.openErrors) {
						return nil, tt.openErrors[opens-1]
					}
					return wantMic, nil
				},
			}, func(kind, text string) {
				retries++
				if kind != "info" || !strings.Contains(text, "重新加载音频设备") {
					t.Errorf("retry log = %q, %q", kind, text)
				}
			})
			if !errors.Is(err, tt.wantError) {
				t.Fatalf("error = %v, want %v", err, tt.wantError)
			}
			if tt.wantError == nil && mic != wantMic {
				t.Fatalf("microphone = %p, want %p", mic, wantMic)
			}
			if tt.wantError != nil && mic != nil {
				t.Fatal("returned microphone on failure")
			}
			if got := strings.Join(events, " "); got != tt.wantEvents {
				t.Errorf("events = %q, want %q", got, tt.wantEvents)
			}
			if retries != tt.wantRetries {
				t.Errorf("retry logs = %d, want %d", retries, tt.wantRetries)
			}
		})
	}
}

func TestOpenMicrophoneCancellation(t *testing.T) {
	for _, before := range []bool{true, false} {
		t.Run(fmt.Sprintf("before=%t", before), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if before {
				cancel()
			}
			initializes, terminates := 0, 0
			mic, err := openMicrophone(ctx, time.Hour, microphoneAudio{
				initialize: func() error {
					initializes++
					return nil
				},
				terminate: func() error {
					terminates++
					return nil
				},
				open: func() (*portaudio.Stream, error) {
					return nil, portaudio.NoDefaultInputDevice
				},
			}, func(string, string) { cancel() })
			if !errors.Is(err, context.Canceled) || mic != nil {
				t.Fatalf("microphone = %p, error = %v", mic, err)
			}
			wantCalls := 1
			if before {
				wantCalls = 0
			}
			if initializes != wantCalls || terminates != wantCalls {
				t.Fatalf("initializes = %d, terminates = %d, want %d each", initializes, terminates, wantCalls)
			}
		})
	}
}

func TestOpenMicrophoneWaitsBeforeRetry(t *testing.T) {
	const delay = 20 * time.Millisecond
	var failedAt time.Time
	_, err := openMicrophone(context.Background(), delay, microphoneAudio{
		initialize: func() error { return nil },
		terminate:  func() error { return nil },
		open: func() (*portaudio.Stream, error) {
			if failedAt.IsZero() {
				failedAt = time.Now()
				return nil, portaudio.NoDefaultInputDevice
			}
			if elapsed := time.Since(failedAt); elapsed < delay {
				t.Errorf("retried after %s, want at least %s", elapsed, delay)
			}
			return &portaudio.Stream{}, nil
		},
	}, func(string, string) {})
	if err != nil {
		t.Fatal(err)
	}
}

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
