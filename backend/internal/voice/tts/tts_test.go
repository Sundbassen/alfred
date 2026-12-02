package tts

import (
	"context"
	"testing"
)

type fakeSynth struct{ texts []string }

func (f *fakeSynth) Synthesize(_ context.Context, text string) ([]byte, error) {
	f.texts = append(f.texts, text)
	return []byte("RIFF " + text), nil
}

type fakePlayer struct{ played []string }

func (f *fakePlayer) Play(_ context.Context, wav []byte) error {
	f.played = append(f.played, string(wav))
	return nil
}

func TestSynthSpeaker(t *testing.T) {
	synth, player := &fakeSynth{}, &fakePlayer{}
	s := SynthSpeaker{Synth: synth, Player: player}
	for _, text := range []string{"Hello.", "  "} {
		if err := s.Speak(context.Background(), text); err != nil {
			t.Fatal(err)
		}
	}
	if len(synth.texts) != 1 || len(player.played) != 1 || player.played[0] != "RIFF Hello." {
		t.Errorf("synthesized %q, played %q; want Hello. once (blank text skipped)", synth.texts, player.played)
	}
}
