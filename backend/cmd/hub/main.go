// Command hub is Alfred's hub for satellites (#54): it finds the satellites
// on the local network over mDNS (and connects to those in
// ALFRED_SATELLITES), talks to them over ESPHome's native API, answers what
// they hear with the same skills and recognizers as cmd/alfred, and serves
// the spoken replies for them to play. It has no microphone of its own.
//
//	make hub-run
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"gitlab.com/tozd/go/errors"

	"github.com/sundbassen/alfred/cmd/internal/wiring"
	"github.com/sundbassen/alfred/internal/app"
	"github.com/sundbassen/alfred/internal/assistant"
	"github.com/sundbassen/alfred/internal/esphome"
	"github.com/sundbassen/alfred/internal/hub"
	"github.com/sundbassen/alfred/internal/platform/logging"
	"github.com/sundbassen/alfred/internal/store"
	"github.com/sundbassen/alfred/internal/voice"
)

func main() {
	vad := flag.String("vad", "rms", "silence detector for endpointing: rms or silero")
	ttsEngine := flag.String("tts", "auto", "voice: auto (Piper if installed, else espeak-ng), piper or espeak")
	verbose := flag.Bool("v", false, "verbose: debug logs and whisper.cpp output")
	flag.Parse()
	logger := logging.New(*verbose)

	if err := run(*vad, *ttsEngine, *verbose, logger); err != nil {
		logger.Error("Hub failed", slog.String("error", err.Error()))
		if errors.Is(err, errNoSatellites) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

// errNoSatellites is a usage error: exit code 2.
var errNoSatellites = errors.Base("no satellites: discovery is off (ALFRED_SATELLITE_DISCOVERY) and ALFRED_SATELLITES is empty (see satellite/README.md)")

func run(vad, ttsEngine string, verbose bool, logger *slog.Logger) error {
	// SIGHUP too (a closed terminal, a dropped ssh): the receivers run in
	// their own process groups and only stop when the hub stops them.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	cfg := wiring.ConfigFromEnv()
	if len(cfg.Hub.Satellites) == 0 && !cfg.Hub.Discovery {
		return errors.WithStack(errNoSatellites)
	}
	// Keys for discovered satellites (configured ones carry their own).
	var keys func(esphome.Service) string
	if cfg.Hub.Discovery {
		var n int
		var err error
		if keys, n, err = wiring.SatelliteKeys(cfg.Hub.KeysFile); err != nil {
			return err
		}
		logger.Info("Satellite keys", slog.String("file", cfg.Hub.KeysFile), slog.Int("keys", n))
	}

	synth, closeVoice, err := wiring.StartVoice(ctx, cfg, ttsEngine, logger)
	if ctx.Err() != nil { // interrupted while starting up: not a failure
		if closeVoice != nil {
			closeVoice()
		}
		return nil
	}
	if err != nil {
		return err
	}
	defer closeVoice()
	h, err := hub.New(hub.Config{
		Satellites:  cfg.Hub.Satellites,
		Discover:    wiring.SatelliteDiscovery(cfg.Hub, logger),
		Receiver:    wiring.SatelliteMusic(cfg.Hub, logger),
		Key:         keys,
		MediaAddr:   cfg.Hub.MediaAddr,
		Synthesizer: synth,
		NewSilenceDetector: func() (voice.SilenceDetector, error) {
			return app.NewSilenceDetector(vad, logger)
		},
		Logger: logger,
	})
	if err != nil {
		return err
	}

	db, err := store.Open(ctx, cfg.DB)
	if err != nil {
		return err
	}
	defer db.Close()
	model, err := wiring.StartModel(cfg, logger)
	if err != nil {
		return err
	}
	defer model.Close()

	// "Play …" starts music on the receiver of the satellite that heard it;
	// ALFRED_SPOTIFY_DEVICE applies when there's none (no receivers, or no
	// satellite to target). Pause, next and the rest go to whatever plays.
	cfg.Spotify.CurrentDevice = h.SpotifyDevice

	// Timers ring on the satellites (the hub is the clock's announcer), and
	// the volume is theirs (the hub is the volume skill's mixer).
	router := assistant.NewRouter()
	if err := wiring.RegisterSkills(ctx, router, cfg, wiring.Deps{Output: h, Mixer: h, DB: db, Model: model}, logger); err != nil {
		return err
	}
	asst, err := wiring.NewAssistant(router, cfg, model, logger)
	if err != nil {
		return err
	}
	transcriber, cleanup, err := app.NewTranscriber(app.Options{Prompt: asst.Prompt, Verbose: verbose}, logger)
	if err != nil {
		return err
	}
	defer cleanup()

	return h.Run(ctx, asst.Assistant, transcriber)
}
