package wiring

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"gitlab.com/tozd/go/errors"

	"github.com/sundbassen/alfred/internal/platform/fault"
	"github.com/sundbassen/alfred/internal/voice/tts/espeak"
	"github.com/sundbassen/alfred/internal/voice/tts/piper"
)

func TestStartVoice(t *testing.T) {
	ctx, logger := context.Background(), slog.New(slog.DiscardHandler)
	missing := Config{Piper: piper.Config{Python: filepath.Join(t.TempDir(), "python"), Voice: "missing.onnx"}}
	if _, _, err := StartVoice(ctx, missing, "piper", logger); !errors.Is(err, fault.ErrNotFound) {
		t.Errorf("piper without Piper: %v, want ErrNotFound", err)
	}
	if _, _, err := StartVoice(ctx, missing, "festival", logger); !errors.Is(err, fault.ErrInvalidValue) {
		t.Errorf("an unknown voice: %v, want ErrInvalidValue", err)
	}
	// Stopping (Ctrl-C while Piper loads): no fallback to espeak-ng.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	failing := Config{Piper: piper.Config{Python: "/bin/false", Voice: voiceFiles(t)}}
	if synth, _, err := StartVoice(cancelled, failing, "auto", logger); err == nil || synth != nil {
		t.Errorf("auto while stopping: %v, %v; want an error and no voice", synth, err)
	}
	if _, err := exec.LookPath("espeak-ng"); err != nil {
		t.Skip("espeak-ng not installed")
	}
	synth, closeVoice, err := StartVoice(ctx, missing, "auto", logger)
	if err != nil {
		t.Fatal(err)
	}
	defer closeVoice()
	if _, ok := synth.(*espeak.Espeak); !ok {
		t.Errorf("auto without Piper: %T, want espeak-ng", synth)
	}
}

// voiceFiles writes an (empty) voice and its config, returning the voice.
func voiceFiles(t *testing.T) string {
	t.Helper()
	voice := filepath.Join(t.TempDir(), "voice.onnx")
	for _, f := range []string{voice, voice + ".json"} {
		if err := os.WriteFile(f, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return voice
}
