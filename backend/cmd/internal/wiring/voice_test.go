package wiring

import (
	"context"
	"log/slog"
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
