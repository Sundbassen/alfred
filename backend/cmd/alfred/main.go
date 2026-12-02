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

func main() {
	vad := flag.String("vad", "rms", "silence detector: rms (adaptive RMS) or silero (Silero VAD)")
	ttsEngine := flag.String("tts", "auto", "response voice: auto (Piper if installed, else espeak-ng), piper, espeak or none (log only)")
	save := flag.Bool("save", false,
		"save wake word clips, near misses and commands as wav files in .recordings (for training and debugging)")
	nearMiss := flag.Float64("near-miss", 0.005,
		"with -save, wake word score from which an undetected utterance is saved as a near miss")
	verbose := flag.Bool("v", false,
		"verbose: debug logs (audio level and wake word score stats every ~5 s) and whisper.cpp output")
	flag.Parse()

	// Create logger
	logger := logging.New(*verbose)

	cfg := wiring.ConfigFromEnv()
	player, err := sound.New()
	if err != nil {
		logger.Warn("No chime for timers (install paplay)", slog.String("error", err.Error()))
	}
	speaker, closeVoice, err := newSpeaker(*ttsEngine, cfg, player, logger)
	if err != nil {
		logger.Error("Failed to create speaker", slog.Any("error", err))
		os.Exit(1)
	}
	defer closeVoice()
	// Replies and timers share one output, so they never talk over each other.
	out := app.NewOutput(speaker, player)

	// Create microphone service with default config
	config := mic.DefaultConfig()
	micService, err := mic.NewMicService(config, logger)
	if err != nil {
		logger.Error("Failed to create microphone service", slog.Any("error", err))
		os.Exit(1)
	}

	// Create the speech pipeline: streaming wake word detection followed by
	// command endpointing and transcription
	router := assistant.NewRouter()
	db, err := store.Open(context.Background(), cfg.DB)
	if err != nil {
		logger.Error("Failed to open the database", slog.String("path", cfg.DB), slog.Any("error", err))
		os.Exit(1)
	}
	defer db.Close()
	// The local model (nil if not installed) serves the intent tier and
	// the answer skill; it loads in the background.
	model, err := wiring.StartModel(cfg, logger)
	if err != nil {
		logger.Error("Failed to start the local model", slog.Any("error", err))
		os.Exit(1)
	}
	defer model.Close()
	if err := wiring.RegisterSkills(context.Background(), router, cfg, wiring.Deps{Output: out, DB: db, Model: model}, logger); err != nil {
		logger.Error("Failed to set up skills", slog.Any("error", err))
		os.Exit(1)
	}
	asst, err := wiring.NewAssistant(router, cfg, model, logger)
	if err != nil {
		logger.Error("Failed to set up recognition", slog.Any("error", err))
		os.Exit(1)
	}
	sttService, cleanup, err := app.New(
		app.Options{
			VAD:               *vad,
			Prompt:            asst.Prompt,
			Verbose:           *verbose,
			SaveDir:           saveDir(*save),
			NearMissThreshold: float32(*nearMiss),
		}, logger)
	if err != nil {
		logger.Error("Failed to create speech pipeline", slog.Any("error", err))
		os.Exit(1)
	}
	defer cleanup()
	defer sttService.Stop()

	// Create context that will be cancelled on interrupt
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Set up signal handling
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	// Start the microphone service
	if err := micService.Start(ctx); err != nil {
		logger.Error("Failed to start microphone service", slog.Any("error", err))
		os.Exit(1)
	}

	logger.Info("Microphone service started successfully")

	// Start the speech-to-text service
	if err := sttService.Start(ctx); err != nil {
		logger.Error("Failed to start speech-to-text service", slog.Any("error", err))
		os.Exit(1)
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

	// Wait for termination signal
	<-sigChan

	// Cancel context to stop the services
	cancel()

	// Stop the speech-to-text service
	if err := sttService.Stop(); err != nil {
		// Silent shutdown
	}

	// Stop the microphone service
	if err := micService.Stop(); err != nil {
		// Silent shutdown
	}
}

// newSpeaker returns the voice for engine (auto, piper, espeak or none).
// Piper only synthesizes, so its audio plays through player (paplay).
func newSpeaker(engine string, cfg wiring.Config, player *sound.Player, logger *slog.Logger) (tts.Speaker, func(), error) {
	if engine == "none" {
		return tts.NewLogSpeaker(logger), func() {}, nil
	}
	if engine == "piper" && player == nil {
		return nil, nil, errors.WithMessage(fault.ErrNotFound, "-tts piper plays through paplay, which isn't installed")
	}
	if engine == "auto" && player == nil {
		engine = "espeak" // Piper's audio would have nothing to play it
	}
	synth, closeVoice, err := wiring.StartVoice(context.Background(), cfg, engine, logger)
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
