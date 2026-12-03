package librespot

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gitlab.com/tozd/go/errors"

	"github.com/sundbassen/alfred/internal/platform/fault"
)

// fakeLibrespot writes a script that records its arguments, writes "pcm" to
// stdout and exits.
func fakeLibrespot(t *testing.T) (binary, argsFile string) {
	t.Helper()
	dir := t.TempDir()
	argsFile = filepath.Join(dir, "args")
	binary = filepath.Join(dir, "librespot")
	script := "#!/bin/sh\necho \"$@\" >> " + argsFile + "\nprintf pcm\necho 'Authenticated as test' >&2\n"
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binary, argsFile
}

func TestCheck(t *testing.T) {
	binary, _ := fakeLibrespot(t)
	cache := t.TempDir()
	if err := Check(Config{Binary: filepath.Join(t.TempDir(), "missing"), CacheDir: cache}); !errors.Is(err, fault.ErrNotFound) {
		t.Errorf("missing binary: %v, want ErrNotFound", err)
	}
	if err := Check(Config{Binary: binary, CacheDir: cache}); !errors.Is(err, fault.ErrUnauthorized) {
		t.Errorf("no login: %v, want ErrUnauthorized", err)
	}
	if err := os.WriteFile(filepath.Join(cache, "credentials.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Check(Config{Binary: binary, CacheDir: cache}); err != nil {
		t.Errorf("logged in: %v", err)
	}
}

// syncBuffer is a bytes.Buffer safe for the writer and the test.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestRunWritesAndRestarts(t *testing.T) {
	binary, argsFile := fakeLibrespot(t)
	cache := t.TempDir()
	if err := os.WriteFile(filepath.Join(cache, "credentials.json"), []byte(`{"login":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var out syncBuffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, Config{Binary: binary, CacheDir: cache}, "Alfred Kitchen", &out)
	}()
	// It exits at once, so Run restarts it after a second.
	deadline := time.Now().Add(5 * time.Second)
	for out.String() != "pcmpcm" {
		if time.Now().After(deadline) {
			t.Fatalf("output %q, want the PCM of two runs", out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run didn't return when its context ended")
	}

	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	first := strings.SplitN(string(args), "\n", 2)[0]
	// Its own copy of the login.
	if creds, err := os.ReadFile(filepath.Join(cache, "receivers", "Alfred_Kitchen", "credentials.json")); err != nil || string(creds) != `{"login":1}` {
		t.Errorf("receiver's login copy %q, %v", creds, err)
	}
	own := filepath.Join(cache, "receivers", "Alfred_Kitchen")
	for _, want := range []string{"--name Alfred Kitchen", "--backend pipe", "--system-cache " + own, "--disable-discovery", "--volume-ctrl fixed"} {
		if !strings.Contains(first, want) {
			t.Errorf("args %q lack %q", first, want)
		}
	}
}

func TestRunErrorKeepsLastLine(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "librespot")
	script := "#!/bin/sh\necho 'starting' >&2\necho 'Credentials are required' >&2\nexit 1\n"
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cache := t.TempDir()
	if err := os.WriteFile(filepath.Join(cache, "credentials.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := runOnce(context.Background(), Config{Binary: binary, CacheDir: cache}, "x", io.Discard, slog.New(slog.DiscardHandler))
	if err == nil || !strings.Contains(err.Error(), "Credentials are required") {
		t.Errorf("error %v, want librespot's last line", err)
	}
}

func TestRunInterruptsOnCancel(t *testing.T) {
	// When its context ends, librespot gets an interrupt (its graceful
	// shutdown), not a kill.
	dir := t.TempDir()
	marker := filepath.Join(dir, "interrupted")
	binary := filepath.Join(dir, "librespot")
	script := "#!/bin/sh\ntrap 'touch " + marker + "; exit 0' INT\nwhile :; do sleep 0.1; done\n"
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cache := t.TempDir()
	if err := os.WriteFile(filepath.Join(cache, "credentials.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, Config{Binary: binary, CacheDir: cache}, "Alfred Kitchen", io.Discard)
	}()
	time.Sleep(300 * time.Millisecond) // running
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run didn't return when its context ended")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Error("librespot wasn't interrupted")
	}
}
