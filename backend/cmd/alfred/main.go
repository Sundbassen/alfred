package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/sundbassen/alfred/cmd/internal/wiring"
	"github.com/sundbassen/alfred/internal/app"
	"github.com/sundbassen/alfred/internal/assistant"
	"github.com/sundbassen/alfred/internal/assistant/match"
	"github.com/sundbassen/alfred/internal/platform/fault"
	"github.com/sundbassen/alfred/internal/platform/logging"
	"github.com/sundbassen/alfred/internal/store"
	"github.com/sundbassen/alfred/internal/voice/mic"
	"github.com/sundbassen/alfred/internal/voice/sound"
	"github.com/sundbassen/alfred/internal/voice/tts"
	"gitlab.com/tozd/go/errors"
)

// options are cmd/alfred's flags.
type options struct {
	vad, tts      string
	save, verbose bool
	nearMiss      float64
}

func main() {
	var o options
	flag.StringVar(&o.vad, "vad", "rms", "silence detector: rms (adaptive RMS) or silero (Silero VAD)")
	flag.StringVar(&o.tts, "tts", "auto", "response voice: auto (Piper if installed, else espeak-ng), piper, espeak or none (log only)")
	flag.BoolVar(&o.save, "save", false,
		"save wake word clips, near misses and commands as wav files in .recordings (for training and debugging)")
	flag.Float64Var(&o.nearMiss, "near-miss", 0.005,
		"with -save, wake word score from which an undetected utterance is saved as a near miss")
	flag.BoolVar(&o.verbose, "v", false,
		"verbose: debug logs (audio level and wake word score stats every ~5 s) and whisper.cpp output")
	flag.Parse()

	logger := logging.New(o.verbose)
	// One exit, after run's deferred cleanups (child processes like Piper
	// and llama-server stop there).
	if err := run(o, logger); err != nil {
		logger.Error("Alfred failed", slog.Any("error", err))
		os.Exit(1)
	}
}

func run(o options, logger *slog.Logger) error {
	// Cancelled on interrupt, also while starting up (Piper's load), so the
	// deferred cleanups always run.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg := wiring.ConfigFromEnv()
	player, err := sound.New()
	if err != nil {
		logger.Warn("No chime for timers (install paplay)", slog.String("error", err.Error()))
	}
	speaker, closeVoice, err := newSpeaker(ctx, o.tts, cfg, player, logger)
	if ctx.Err() != nil { // interrupted while starting up: not a failure
		if closeVoice != nil {
			closeVoice()
		}
		return nil
	}
	if err != nil {
		return errors.WithMessage(err, "create speaker")
	}
	defer closeVoice()
	// Replies and timers share one output, so they never talk over each other.
	out := app.NewOutput(speaker, player)

	micService, err := mic.NewMicService(mic.DefaultConfig(), logger)
	if err != nil {
		return errors.WithMessage(err, "create microphone service")
	}

	// The speech pipeline: streaming wake word detection followed by
	// command endpointing and transcription.
	router := assistant.NewRouter()
	db, err := store.Open(context.Background(), cfg.DB)
	if err != nil {
		return errors.WithMessagef(err, "open the database %s", cfg.DB)
	}
	defer db.Close()
	// The local model (nil if not installed) serves the intent tier and
	// the answer skill; it loads in the background.
	model, err := wiring.StartModel(cfg, logger)
	if err != nil {
		return errors.WithMessage(err, "start the local model")
	}
	defer model.Close()
	if err := wiring.RegisterSkills(context.Background(), router, cfg, wiring.Deps{Output: out, DB: db, Model: model}, logger); err != nil {
		return errors.WithMessage(err, "set up skills")
	}
	asst, err := wiring.NewAssistant(router, cfg, model, logger)
	if err != nil {
		return errors.WithMessage(err, "set up recognition")
	}
	sttService, cleanup, err := app.New(
		app.Options{
			VAD:               o.vad,
			Prompt:            asst.Prompt,
			Verbose:           o.verbose,
			SaveDir:           saveDir(o.save),
			NearMissThreshold: float32(o.nearMiss),
		}, logger)
	if err != nil {
		return errors.WithMessage(err, "create speech pipeline")
	}
	defer cleanup()
	defer sttService.Stop()

	if err := micService.Start(ctx); err != nil {
		return errors.WithMessage(err, "start microphone service")
	}
	defer micService.Stop()
	logger.Info("Microphone service started successfully")

	if err := sttService.Start(ctx); err != nil {
		return errors.WithMessage(err, "start speech-to-text service")
	}
	logger.Info("Speech-to-text service started successfully")

	// Connect mic output to STT input
	go func() {
		for audioData := range micService.AudioChannel() {
			if err := sttService.ProcessAudio(audioData); err != nil {
				logger.Debug("Failed to process audio", slog.Any("error", err))
			}
		}
		logger.Info("Audio channel closed")
	}()

	// Interpret transcriptions as commands and speak the response
	go func() {
		for transcript := range sttService.TranscriptChannel() {
			if transcript.Text == "" {
				continue
			}
			logger.Info("📝 TRANSCRIPTION",
				slog.String("text", transcript.Text),
				slog.Float64("confidence", transcript.Confidence))

			reply, err := asst.Respond(ctx, transcript.Text)
			var noMatch *match.NoMatchError
			switch {
			case errors.As(err, &noMatch):
				// TODO: fall back to the cloud LLM (#2)
				logger.Info("No command matched", slog.String("text", transcript.Text),
					slog.String("best_intent", noMatch.Best.Intent),
					slog.Float64("best_score", noMatch.Best.Score))
				say(ctx, out, logger, app.NoMatchText)
			case err != nil:
				logger.Error("Command failed", slog.Any("error", err))
				say(ctx, out, logger, assistant.SpokenText(err))
			default:
				logger.Info("🗣️ RESPONSE",
					slog.String("intent", reply.Recognition.Intent),
					slog.String("by", reply.Recognition.By),
					slog.String("phrase", reply.Recognition.Phrase),
					slog.Float64("score", reply.Recognition.Score),
					slog.String("text", reply.Text))
				say(ctx, out, logger, reply.Text)
				if reply.Listen {
					// Alfred asked something: take the answer without the
					// wake word (speaking has finished, so it won't hear
					// itself), with the full time to answer.
					asst.Listening()
					sttService.Listen()
				}
			}
		}
		logger.Info("Transcript channel closed")
	}()

	<-ctx.Done() // until interrupted; the deferred calls stop the services
	return nil
}

// newSpeaker returns the voice for engine (auto, piper, espeak or none).
// Piper only synthesizes, so its audio plays through player (paplay).
func newSpeaker(ctx context.Context, engine string, cfg wiring.Config, player *sound.Player, logger *slog.Logger) (tts.Speaker, func(), error) {
	switch engine {
	case "none":
		return tts.NewLogSpeaker(logger), func() {}, nil
	case "auto", "piper", "espeak":
	default:
		return nil, nil, errors.WithMessagef(fault.ErrInvalidValue, "-tts %q: want auto, piper, espeak or none", engine)
	}
	if engine == "piper" && player == nil {
		return nil, nil, errors.WithMessage(fault.ErrNotFound, "-tts piper plays through paplay, which isn't installed")
	}
	if engine == "auto" && player == nil {
		logger.Info("Piper plays through paplay, which isn't installed: speaking with espeak-ng")
		engine = "espeak"
	}
	synth, closeVoice, err := wiring.StartVoice(ctx, cfg, engine, logger)
	if err != nil {
		return nil, nil, err
	}
	if s, ok := synth.(tts.Speaker); ok { // espeak-ng plays by itself
		return s, closeVoice, nil
	}
	return tts.SynthSpeaker{Synth: synth, Player: player}, closeVoice, nil
}

func say(ctx context.Context, out *app.Output, logger *slog.Logger, text string) {
	if err := out.Speak(ctx, text); err != nil && ctx.Err() == nil {
		logger.Error("Failed to speak response", slog.Any("error", err))
	}
}

func saveDir(save bool) string {
	if save {
		return ".recordings"
	}
	return ""
}
