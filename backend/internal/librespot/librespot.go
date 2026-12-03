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
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"gitlab.com/tozd/go/errors"

	"github.com/sundbassen/alfred/internal/platform/fault"
)

// Config configures a receiver.
type Config struct {
	// Binary is the librespot executable.
	Binary string
	// CacheDir holds the login's cached credentials (credentials.json).
	// Each receiver runs with its own copy (in CacheDir/receivers), since
	// librespot rewrites the file and receivers run side by side.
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
	f, err := os.Open(filepath.Join(cfg.CacheDir, "credentials.json"))
	if err != nil {
		return errors.Prefix(errors.WithMessagef(err, "no Spotify login in %s (run make librespot-login)", cfg.CacheDir), fault.ErrUnauthorized)
	}
	return errors.WithStack(f.Close())
}

// args are librespot's arguments for a receiver named name, with its own
// cache in dir.
func args(name, dir string) []string {
	return []string{
		"--name", name,
		"--device-type", "speaker",
		"--backend", "pipe", // PCM on stdout
		"--format", "S16",
		"--bitrate", "320",
		"--system-cache", dir, // its copy of the login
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
// pace playback: librespot then plays no faster than w takes it. Writes
// come from one goroutine at a time.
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
	dir, err := receiverCache(cfg.CacheDir, name)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, cfg.Binary, args(name, dir)...)
	cmd.Stdout = w
	logs := &lineLogger{logger: logger}
	cmd.Stderr = logs
	// Stop it politely (librespot shuts down gracefully on an interrupt,
	// leaving Spotify cleanly); killed after WaitDelay. w may hold a write
	// for a few seconds (the hub waits for its satellite to listen).
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	// Its own process group: a Ctrl-C in the hub's terminal doesn't reach it
	// as well, which would make its graceful shutdown give up (a second
	// interrupt). Linux, like the rest of Alfred. (A hub killed with SIGKILL
	// leaves it running, as it would without its own group.)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 8 * time.Second
	if err := cmd.Run(); err != nil {
		if line := logs.lastLine(); line != "" {
			return errors.WithMessagef(errors.WithStack(err), "librespot: %s", line)
		}
		return errors.WithStack(err)
	}
	return nil
}

// receiverCache is the cache directory of the receiver named name: its own,
// with a fresh copy of the login (written atomically).
func receiverCache(cacheDir, name string) (string, error) {
	dir := filepath.Join(cacheDir, "receivers", sanitize(name))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", errors.WithStack(err)
	}
	creds, err := os.ReadFile(filepath.Join(cacheDir, "credentials.json"))
	if err != nil {
		return "", errors.Prefix(errors.WithMessage(err, "no Spotify login (run make librespot-login)"), fault.ErrUnauthorized)
	}
	tmp := filepath.Join(dir, "credentials.json.tmp")
	if err := os.WriteFile(tmp, creds, 0o600); err != nil {
		return "", errors.WithStack(err)
	}
	return dir, errors.WithStack(os.Rename(tmp, filepath.Join(dir, "credentials.json")))
}

// sanitize makes a receiver name a directory name.
func sanitize(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '_'
		}
	}, name)
}

// lineLogger is librespot's stderr: each line goes to the debug log, and
// the last one is kept for the error when it exits.
type lineLogger struct {
	logger *slog.Logger
	mu     sync.Mutex
	buf    []byte
	last   string
}

func (l *lineLogger) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf = append(l.buf, p...)
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			break
		}
		if line := strings.TrimSpace(string(l.buf[:i])); line != "" {
			l.last = line
			l.logger.Debug("librespot", slog.String("line", line))
		}
		l.buf = l.buf[i+1:]
	}
	return len(p), nil
}

func (l *lineLogger) lastLine() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if line := strings.TrimSpace(string(l.buf)); line != "" {
		return line
	}
	return l.last
}

func errString(err error) string {
	if err == nil {
		return "exited"
	}
	return err.Error()
}
