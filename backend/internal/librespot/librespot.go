// Package librespot runs librespot (MIT, github.com/librespot-org/librespot),
// an open-source Spotify Connect receiver, as a child process. It appears
// as a speaker in the Spotify apps and writes what it plays as raw PCM,
// which the hub streams to a satellite: ESP32 satellites can't be Spotify
// Connect receivers themselves.
//
// librespot is unofficial and needs Spotify Premium. It logs in with the
// credentials cached by a one-time login (make librespot-login).
package librespot

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"gitlab.com/tozd/go/errors"

	"github.com/sundbassen/alfred/internal/platform/fault"
)

// The PCM librespot writes: 44.1 kHz, stereo, signed 16-bit little endian.
const (
	SampleRate = 44100
	Channels   = 2
)

// Config configures a receiver.
type Config struct {
	// Binary is the librespot executable.
	Binary string
	// CacheDir holds the login's cached credentials (credentials.json),
	// shared by all receivers.
	CacheDir string
	// Logger gets librespot's own log lines at debug level.
	Logger *slog.Logger
}

// DefaultCacheDir is ~/.config/alfred/librespot.
func DefaultCacheDir() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = "."
	}
	return filepath.Join(dir, "alfred", "librespot")
}

// Check reports whether receivers can run: fault.ErrNotFound if the binary
// is missing, fault.ErrUnauthorized if nobody has logged in yet.
func Check(cfg Config) error {
	if _, err := exec.LookPath(cfg.Binary); err != nil {
		return errors.Prefix(errors.WithMessagef(err, "librespot %s", cfg.Binary), fault.ErrNotFound)
	}
	if _, err := os.Stat(filepath.Join(cfg.CacheDir, "credentials.json")); err != nil {
		return errors.Prefix(errors.WithMessagef(err, "no Spotify login in %s (run make librespot-login)", cfg.CacheDir), fault.ErrUnauthorized)
	}
	return nil
}

// args are librespot's arguments for a receiver named name.
func args(cfg Config, name string) []string {
	return []string{
		"--name", name,
		"--device-type", "speaker",
		"--backend", "pipe", // PCM on stdout
		"--format", "S16",
		"--bitrate", "320",
		"--system-cache", cfg.CacheDir, // the login, shared
		"--disable-audio-cache",
		"--disable-discovery",    // only the household login, not whoever is on the network
		"--volume-ctrl", "fixed", // the satellite's own volume applies
		"--initial-volume", "100",
	}
}

const (
	// restartMin and restartMax bound the backoff between restarts.
	restartMin = time.Second
	restartMax = 5 * time.Minute
	// healthyAfter is how long a run must last to reset the backoff.
	healthyAfter = time.Minute
)

// Run runs a receiver named name until ctx ends, writing the PCM it plays
// to w, and restarts it with backoff when it exits. librespot writes only
// while playing, so a pause shows as no writes. w's Write may block to
// pace playback: librespot then plays no faster than w takes it.
func Run(ctx context.Context, cfg Config, name string, w io.Writer) {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	logger = logger.With(slog.String("receiver", name))
	backoff := restartMin
	for ctx.Err() == nil {
		started := time.Now()
		err := runOnce(ctx, cfg, name, w, logger)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > healthyAfter {
			backoff = restartMin
		}
		logger.Warn("Spotify receiver stopped, restarting", slog.Duration("in", backoff), slog.String("error", errString(err)))
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, restartMax)
	}
}

func runOnce(ctx context.Context, cfg Config, name string, w io.Writer, logger *slog.Logger) error {
	cmd := exec.CommandContext(ctx, cfg.Binary, args(cfg, name)...)
	cmd.Stdout = w
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return errors.WithStack(err)
	}
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return errors.WithMessagef(err, "start %s", cfg.Binary)
	}
	last := forwardLogs(stderr, logger)
	err = cmd.Wait()
	if line := <-last; line != "" {
		return errors.WithMessagef(errors.WithStack(err), "librespot: %s", line)
	}
	return errors.WithStack(err)
}

// forwardLogs logs librespot's stderr at debug level and delivers its last
// line once it ends, for the error when it exits.
func forwardLogs(r io.Reader, logger *slog.Logger) <-chan string {
	last := make(chan string, 1)
	go func() {
		var line string
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			if text := strings.TrimSpace(sc.Text()); text != "" {
				line = text
				logger.Debug("librespot", slog.String("line", text))
			}
		}
		last <- line
	}()
	return last
}

func errString(err error) string {
	if err == nil {
		return "exited"
	}
	return err.Error()
}
