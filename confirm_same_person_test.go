package main

import (
	"context"
	"testing"
)

// Default configuration must not require same-person confirmation: any speaker
// may confirm, matching the historical behaviour.
func TestConfirmationOwnerKnownDefaultsToAnySpeaker(t *testing.T) {
	cfg := Config{SpeakerEnabled: true, ConfirmSamePerson: false}
	ctx := context.WithValue(context.Background(), speakerTurnKey{}, speakerTurn{})
	if !confirmationOwnerKnown(ctx, cfg) {
		t.Fatal("default config must accept confirmations without a known owner")
	}
}

// With ConfirmSamePerson enabled an unreliable/unknown speaker must be rejected.
func TestConfirmationOwnerKnownStrictMode(t *testing.T) {
	cfg := Config{SpeakerEnabled: true, ConfirmSamePerson: true}
	ctx := context.WithValue(context.Background(), speakerTurnKey{}, speakerTurn{})
	if confirmationOwnerKnown(ctx, cfg) {
		t.Fatal("strict mode must reject an unknown confirmation owner")
	}
	ctx = context.WithValue(context.Background(), speakerTurnKey{}, speakerTurn{Speaker: speakerIdentity{ID: "spk-1", Reliable: true}})
	if !confirmationOwnerKnown(ctx, cfg) {
		t.Fatal("strict mode must accept a reliable owner")
	}
}

// Disabling the speaker engine always accepts confirmations.
func TestConfirmationOwnerKnownSpeakerDisabled(t *testing.T) {
	cfg := Config{SpeakerEnabled: false, ConfirmSamePerson: true}
	if !confirmationOwnerKnown(context.Background(), cfg) {
		t.Fatal("speaker engine disabled must accept confirmations")
	}
}
