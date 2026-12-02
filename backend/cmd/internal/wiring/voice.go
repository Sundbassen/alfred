package wiring

import (
	"context"
	"log/slog"

	"gitlab.com/tozd/go/errors"

	"github.com/sundbassen/alfred/internal/platform/fault"
	"github.com/sundbassen/alfred/internal/voice/tts"
	"github.com/sundbassen/alfred/internal/voice/tts/espeak"
	"github.com/sundbassen/alfred/internal/voice/tts/piper"
)

// StartVoice starts Alfred's voice for engine: "piper" (the natural Piper
// voice), "espeak" (espeak-ng, robotic), or "auto" (Piper if it's
// installed, else espeak-ng, with a log line). close stops it.
func StartVoice(ctx context.Context, cfg Config, engine string, logger *slog.Logger) (synth tts.Synthesizer, close func(), err error) {
	noop := func() {}
	switch engine {
	case "espeak":
		s, err := espeak.New(espeak.Config{Logger: logger})
		return s, noop, err
	case "piper", "auto", "":
	default:
		return nil, nil, errors.WithMessagef(fault.ErrInvalidValue, "unknown voice %q (want auto, piper or espeak)", engine)
	}
	pcfg := cfg.Piper
	pcfg.Logger = logger
	p, err := piper.Start(ctx, pcfg)
	if err == nil {
		return p, func() { _ = p.Close() }, nil
	}
	if engine == "piper" {
		return nil, nil, err
	}
	if errors.Is(err, fault.ErrNotFound) {
		logger.Info("Piper voice not installed, speaking with espeak-ng (make install-piper && ./download-model.sh --tts)", slog.String("error", err.Error()))
	} else {
		logger.Warn("Piper voice failed, speaking with espeak-ng", slog.String("error", err.Error()))
	}
	s, err := espeak.New(espeak.Config{Logger: logger})
	return s, noop, err
}
