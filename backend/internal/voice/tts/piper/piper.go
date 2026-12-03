// Package piper speaks with Piper (github.com/OHF-Voice/piper1-gpl), a
// natural neural voice that runs locally. It runs Piper's HTTP server as a
// child process (python -m piper.http_server, from a virtualenv that make
// install-piper sets up) and asks it for each reply's audio. Piper is
// GPL-3.0 and runs as a separate program; it isn't part of Alfred's binary.
package piper

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"gitlab.com/tozd/go/errors"

	"github.com/sundbassen/alfred/internal/platform/fault"
	"github.com/sundbassen/alfred/internal/voice/tts"
)

// Config configures the Piper server.
type Config struct {
	// Python is the virtualenv's python, with piper-tts[http] installed.
	Python string
	// Voice is the voice model (.onnx, its .onnx.json next to it).
	Voice string
	// StartupTimeout bounds loading the voice (default 60 s).
	StartupTimeout time.Duration
	Logger         *slog.Logger
}

// Server is a running Piper HTTP server.
type Server struct {
	baseURL string
	http    *http.Client
	cmd     *exec.Cmd
	exited  chan struct{}
	ready   atomic.Bool // the voice loaded: an exit now silences Alfred
	closing atomic.Bool // Close was called: an exit is expected
	logger  *slog.Logger
}

var _ tts.Synthesizer = (*Server)(nil)

// Start launches Piper on a free loopback port and waits until the voice is
// loaded. A missing python or voice is fault.ErrNotFound; a server that
// exits or doesn't get ready is fault.ErrServiceUnavailable.
func Start(ctx context.Context, cfg Config) (*Server, error) {
	for _, f := range []struct{ what, path string }{{"Piper's python", cfg.Python}, {"Piper voice", cfg.Voice}, {"Piper voice config", cfg.Voice + ".json"}} {
		if _, err := os.Stat(f.path); err != nil {
			return nil, errors.Prefix(errors.WithMessagef(err, "%s %s", f.what, f.path), fault.ErrNotFound)
		}
	}
	if cfg.StartupTimeout == 0 {
		cfg.StartupTimeout = time.Minute
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	voiceDir := filepath.Dir(cfg.Voice)
	// -I: isolated from the working directory and PYTHONPATH (the venv's
	// packages still load). Downloads (its /download endpoint) go next to
	// the voice; the working directory stays among its data dirs (argparse
	// appends), which doesn't matter since --model is a path.
	cmd := exec.Command(cfg.Python, "-I", "-m", "piper.http_server",
		"--host", "127.0.0.1", "--port", strconv.Itoa(port), "--model", cfg.Voice,
		"--data-dir", voiceDir, "--download-dir", voiceDir)
	logs := &lineLogger{logger: logger}
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		return nil, errors.Prefix(errors.WithMessage(err, "start Piper"), fault.ErrServiceUnavailable)
	}
	s := &Server{
		baseURL: "http://127.0.0.1:" + strconv.Itoa(port),
		http:    &http.Client{Timeout: 30 * time.Second},
		cmd:     cmd,
		exited:  make(chan struct{}),
		logger:  logger,
	}
	go func() {
		err := cmd.Wait() // waits for the output too
		close(s.exited)
		// Expected: Close, a failed start (Start reports it), Ctrl-C (it
		// shares Alfred's process group; Piper exits 0) or SIGTERM (e.g.
		// systemd stopping Alfred). A crash: an error exit, or another
		// signal (a segfault, the OOM killer).
		var exit *exec.ExitError
		crashed := false
		if errors.As(err, &exit) {
			ws, _ := exit.Sys().(syscall.WaitStatus)
			crashed = exit.ExitCode() > 0 ||
				ws.Signaled() && ws.Signal() != syscall.SIGINT && ws.Signal() != syscall.SIGTERM
		}
		if s.closing.Load() || !s.ready.Load() || !crashed {
			logger.Debug("Piper exited", slog.Any("error", err))
			return
		}
		logger.Warn("Piper crashed: Alfred can't speak with it until Alfred restarts",
			slog.Any("error", err), slog.String("last_line", logs.lastLine()))
	}()
	logger.Info("Starting Piper", slog.String("voice", cfg.Voice))
	start := time.Now()
	if err := s.waitReady(ctx, cfg.StartupTimeout); err != nil {
		select {
		case <-s.exited: // it exited by itself: its last line says why
			if line := logs.lastLine(); line != "" {
				err = errors.WithMessagef(err, "Piper: %s", line)
			}
		default:
		}
		_ = s.Close()
		return nil, err
	}
	s.ready.Store(true)
	logger.Info("Piper voice ready", slog.String("voice", cfg.Voice), slog.Duration("load_time", time.Since(start)))
	return s, nil
}

// waitReady polls the server until it answers, it exits, or timeout.
func (s *Server) waitReady(ctx context.Context, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		select {
		case <-s.exited:
			return errors.WithMessage(fault.ErrServiceUnavailable, "Piper exited while loading")
		case <-ctx.Done():
			return errors.Prefix(errors.WithMessage(ctx.Err(), "Piper didn't get ready"), fault.ErrServiceUnavailable)
		case <-time.After(200 * time.Millisecond):
		}
		// /info: up as soon as the server is (after the voice loaded), and
		// unlike /voices it reads no voice files.
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+"/info", nil)
		if err != nil {
			return errors.WithStack(err)
		}
		resp, err := s.http.Do(req)
		if err != nil {
			continue
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return nil
		}
	}
}

// Synthesize returns text spoken as WAV.
func (s *Server) Synthesize(ctx context.Context, text string) ([]byte, error) {
	body, err := json.Marshal(map[string]string{"text": text})
	if err != nil {
		return nil, errors.WithStack(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.baseURL+"/synthesize", bytes.NewReader(body))
	if err != nil {
		return nil, errors.WithStack(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, errors.Prefix(errors.WithMessage(err, "Piper"), fault.ErrServiceUnavailable)
	}
	defer resp.Body.Close()
	wav, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, errors.Prefix(errors.WithMessage(err, "Piper"), fault.ErrServiceUnavailable)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, errors.WithMessagef(fault.ErrServiceUnavailable, "Piper: %s", resp.Status)
	}
	if !bytes.HasPrefix(wav, []byte("RIFF")) {
		return nil, errors.WithMessage(fault.ErrDecoding, "Piper's answer isn't a WAV")
	}
	return wav, nil
}

// Close stops the server: an interrupt, then a kill after 5 s.
func (s *Server) Close() error {
	s.closing.Store(true)
	select {
	case <-s.exited:
		return nil
	default:
	}
	_ = s.cmd.Process.Signal(os.Interrupt)
	select {
	case <-s.exited:
	case <-time.After(5 * time.Second):
		_ = s.cmd.Process.Kill()
		<-s.exited
	}
	return nil
}

// lineLogger takes Piper's output: each line goes to the debug log, and the
// last one is kept for an error.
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
			l.logger.Debug("piper", slog.String("line", line))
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

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, errors.WithMessage(err, "find a free port")
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}
