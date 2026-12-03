package piper

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gitlab.com/tozd/go/errors"

	"github.com/sundbassen/alfred/internal/platform/fault"
)

func TestStartNeedsPythonAndVoice(t *testing.T) {
	dir := t.TempDir()
	voice := filepath.Join(dir, "voice.onnx")
	if err := os.WriteFile(voice, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, cfg := range map[string]Config{
		"no python":       {Python: filepath.Join(dir, "missing"), Voice: voice},
		"no voice":        {Python: "/bin/sh", Voice: filepath.Join(dir, "missing.onnx")},
		"no voice config": {Python: "/bin/sh", Voice: voice},
	} {
		if _, err := Start(context.Background(), cfg); !errors.Is(err, fault.ErrNotFound) {
			t.Errorf("%s: %v, want ErrNotFound", name, err)
		}
	}
}

// fakePiper writes a "python" running script and a voice next to it.
func fakePiper(t *testing.T, script string) Config {
	t.Helper()
	dir := t.TempDir()
	python := filepath.Join(dir, "python")
	if err := os.WriteFile(python, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	voice := filepath.Join(dir, "voice.onnx")
	for _, f := range []string{voice, voice + ".json"} {
		if err := os.WriteFile(f, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return Config{Python: python, Voice: voice}
}

func TestStartFailsWhileLoading(t *testing.T) {
	// It exits by itself: the error says why, with its last line.
	cfg := fakePiper(t, "echo 'loading' >&2\necho \"ModuleNotFoundError: No module named 'piper'\" >&2\nexit 1\n")
	_, err := Start(context.Background(), cfg)
	if !errors.Is(err, fault.ErrServiceUnavailable) || !strings.Contains(err.Error(), "No module named 'piper'") {
		t.Errorf("Start: %v, want ErrServiceUnavailable with Piper's last line", err)
	}
}

func TestStartTimesOut(t *testing.T) {
	cfg := fakePiper(t, "echo 'still loading' >&2\nexec sleep 30\n")
	cfg.StartupTimeout = 300 * time.Millisecond
	began := time.Now()
	_, err := Start(context.Background(), cfg)
	if !errors.Is(err, fault.ErrServiceUnavailable) || strings.Contains(err.Error(), "still loading") {
		t.Errorf("Start: %v, want ErrServiceUnavailable without the interrupted output", err)
	}
	if took := time.Since(began); took > 3*time.Second {
		t.Errorf("Start took %v: Close didn't stop the server", took)
	}
}

// fakeServer answers like Piper's HTTP server with answer and status.
func fakeServer(t *testing.T, status int, answer []byte) (*Server, *[]string) {
	t.Helper()
	var texts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Text string }
		if r.Method != http.MethodPost || r.URL.Path != "/synthesize" || json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Errorf("request %s %s", r.Method, r.URL)
		}
		texts = append(texts, req.Text)
		w.WriteHeader(status)
		_, _ = w.Write(answer)
	}))
	t.Cleanup(srv.Close)
	return &Server{baseURL: srv.URL, http: srv.Client()}, &texts
}

func TestSynthesize(t *testing.T) {
	s, texts := fakeServer(t, http.StatusOK, []byte("RIFF....WAVE"))
	wav, err := s.Synthesize(context.Background(), "It's 10 o'clock.")
	if err != nil || !bytes.HasPrefix(wav, []byte("RIFF")) {
		t.Fatalf("Synthesize = %q, %v", wav, err)
	}
	if len(*texts) != 1 || (*texts)[0] != "It's 10 o'clock." {
		t.Errorf("texts sent %q", *texts)
	}

	s, _ = fakeServer(t, http.StatusInternalServerError, []byte("boom"))
	if _, err := s.Synthesize(context.Background(), "Hi."); !errors.Is(err, fault.ErrServiceUnavailable) {
		t.Errorf("a failing server: %v, want ErrServiceUnavailable", err)
	}
	s, _ = fakeServer(t, http.StatusOK, []byte("not audio"))
	if _, err := s.Synthesize(context.Background(), "Hi."); !errors.Is(err, fault.ErrDecoding) {
		t.Errorf("not a WAV: %v, want ErrDecoding", err)
	}
}

// TestPiper runs the real Piper (make install-piper, ./download-model.sh
// --tts) with ALFRED_TEST_PIPER=1.
func TestPiper(t *testing.T) {
	if os.Getenv("ALFRED_TEST_PIPER") == "" {
		t.Skip("set ALFRED_TEST_PIPER=1 to run the real Piper")
	}
	python := os.Getenv("ALFRED_PIPER_PYTHON") // set by make
	voice, err := filepath.Abs("../../../../models/piper/en_US-joe-medium.onnx")
	if err != nil {
		t.Fatal(err)
	}
	s, err := Start(context.Background(), Config{Python: python, Voice: voice})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	wav, err := s.Synthesize(context.Background(), "Good evening. It's ten o'clock.")
	if err != nil {
		t.Fatal(err)
	}
	if len(wav) < 22050 { // at least half a second at 22 kHz, 16-bit
		t.Errorf("a %d-byte WAV, want speech", len(wav))
	}
	t.Logf("%d bytes of speech", len(wav))
}
