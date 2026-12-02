// Package piper speaks with Piper (github.com/OHF-Voice/piper1-gpl), a
// natural neural voice that runs locally. It runs Piper's HTTP server as a
// child process (python -m piper.http_server, from a virtualenv that make
// install-piper sets up) and asks it for each reply's audio. Piper is
// GPL-3.0 and runs as a separate program; it isn't part of Alfred's binary.
package piper

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"gitlab.com/tozd/go/errors"

	"github.com/sundbassen/alfred/internal/platform/fault"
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

// Server is a running Piper HTTP server. It implements tts.Synthesizer.
type Server struct {
	baseURL string
	http    *http.Client
	cmd     *exec.Cmd
	exited  chan struct{}
	logger  *slog.Logger
}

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
	cmd := exec.Command(cfg.Python, "-m", "piper.http_server",
		"--host", "127.0.0.1", "--port", strconv.Itoa(port), "--model", cfg.Voice)
	output, err := cmd.StdoutPipe()
	if err != nil {
		return nil, errors.WithStack(err)
	}
	cmd.Stderr = cmd.Stdout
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
	last := make(chan string, 1)
	go forwardLogs(output, logger, last)
	go func() {
		err := cmd.Wait()
		close(s.exited)
		logger.Debug("Piper exited", slog.Any("error", err))
	}()
	start := time.Now()
	if err := s.waitReady(ctx, cfg.StartupTimeout); err != nil {
		_ = s.Close()
		if line := <-last; line != "" {
			err = errors.WithMessagef(err, "Piper: %s", line)
		}
		return nil, err
	}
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
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+"/voices", nil)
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

// forwardLogs passes Piper's output to the debug log and its last line to
// last once it ends.
func forwardLogs(r io.Reader, logger *slog.Logger, last chan<- string) {
	var line string
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if text := strings.TrimSpace(sc.Text()); text != "" {
			line = text
			logger.Debug("piper", slog.String("line", text))
		}
	}
	last <- line
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, errors.WithMessage(err, "find a free port")
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}
