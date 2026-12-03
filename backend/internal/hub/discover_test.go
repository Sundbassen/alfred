package hub

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sundbassen/alfred/internal/esphome"
	"github.com/sundbassen/alfred/internal/esphome/esphomepb"
	"github.com/sundbassen/alfred/internal/esphome/esphometest"
	"github.com/sundbassen/alfred/internal/voice"
)

const testKey = "px7tsbK3C7bpXHr2OevEV2ZMg/FXNUw4ZJUmhRZhFHo="

// fakeDiscovery reports the services the test sends on it.
type fakeDiscovery chan esphome.Service

func (f fakeDiscovery) discover(ctx context.Context, found func(esphome.Service)) {
	for {
		select {
		case <-ctx.Done():
			return
		case s := <-f:
			found(s)
		}
	}
}

// runHub runs a hub with cfg (filled with test defaults) until the test
// ends.
func runHub(t *testing.T, cfg Config) *Hub {
	t.Helper()
	h, _ := runHubCancel(t, cfg)
	return h
}

// runHubCancel runs a hub like runHub, and returns a func that stops it
// and waits for Run to return.
func runHubCancel(t *testing.T, cfg Config) (*Hub, func()) {
	t.Helper()
	cfg.MediaAddr = "127.0.0.1:0"
	cfg.Synthesizer = fakeSynth{}
	cfg.NewSilenceDetector = func() (voice.SilenceDetector, error) { return zeroSilence{}, nil }
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Run(ctx, newAssistant(), &fakeTranscriber{}) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("Run didn't return after cancel")
			}
		})
	}
	t.Cleanup(stop)
	return h, stop
}

func found(d *esphometest.Device) esphome.Service {
	return esphome.Service{Name: d.Name, MAC: esphome.NormalizeMAC(d.MAC), Address: d.Addr(), Encrypted: d.Key != ""}
}

// wantConnected waits for the hub to connect to d.
func wantConnected(t *testing.T, d *esphometest.Device) {
	t.Helper()
	select {
	case <-d.Connected():
	case <-time.After(5 * time.Second):
		t.Fatalf("the hub didn't connect to %s", d.Name)
	}
}

// wantSubscribed waits for the hub to subscribe to d's voice assistant.
func wantSubscribed(t *testing.T, d *esphometest.Device) {
	t.Helper()
	for {
		select {
		case m := <-d.Received():
			if _, ok := m.(*esphomepb.SubscribeVoiceAssistantRequest); ok {
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("the hub didn't subscribe to %s", d.Name)
		}
	}
}

// wantQuiet checks the hub doesn't connect to d for longer than Keep's
// first backoff.
func wantQuiet(t *testing.T, d *esphometest.Device, why string) {
	t.Helper()
	select {
	case <-d.Connected():
		t.Fatalf("the hub connected to %s: %s", d.Name, why)
	case <-time.After(1500 * time.Millisecond):
	}
}

func wantSatellites(t *testing.T, h *Hub, n int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for len(h.connected()) != n {
		if time.Now().After(deadline) {
			t.Fatalf("%d satellites connected, want %d", len(h.connected()), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDiscoveredSatellite(t *testing.T) {
	d := esphometest.StartWith(t, esphometest.Options{Name: "kitchen"})
	disc := make(fakeDiscovery)
	h := runHub(t, Config{Discover: disc.discover})
	disc <- found(d)
	wantConnected(t, d)
	wantSubscribed(t, d)
	wantSatellites(t, h, 1)

	// Reported again at the same address (every browse does): nothing
	// changes.
	disc <- found(d)
	wantQuiet(t, d, "it was reported again at the same address")
	wantSatellites(t, h, 1)
}

func TestNotAVoiceSatellite(t *testing.T) {
	plug := esphometest.StartWith(t, esphometest.Options{Name: "plug", MAC: "02:00:00:00:00:02", NotVoice: true})
	disc := make(fakeDiscovery)
	h := runHub(t, Config{Discover: disc.discover})
	disc <- found(plug)
	wantConnected(t, plug)
	wantQuiet(t, plug, "it isn't a voice satellite")
	disc <- found(plug)
	wantQuiet(t, plug, "it isn't a voice satellite, reported again")
	if n := len(h.connected()); n != 0 {
		t.Errorf("%d satellites connected, want 0", n)
	}
	select {
	case m := <-plug.Received():
		t.Errorf("the hub sent %T to a device without a voice assistant", m)
	default:
	}
}

func TestConfiguredAndDiscoveredOnce(t *testing.T) {
	// The same satellite (same MAC) configured by address and discovered
	// at another one is connected once.
	configured := esphometest.StartWith(t, esphometest.Options{Name: "kitchen"})
	twin := esphometest.StartWith(t, esphometest.Options{Name: "kitchen"})
	disc := make(fakeDiscovery)
	h := runHub(t, Config{Satellites: []esphome.Config{{Address: configured.Addr()}}, Discover: disc.discover})
	wantConnected(t, configured)
	wantSubscribed(t, configured)

	disc <- found(twin)
	wantConnected(t, twin)
	wantQuiet(t, twin, "the satellite is connected already")
	wantSatellites(t, h, 1)
	select {
	case m := <-twin.Received():
		t.Errorf("the hub sent %T to the second address of a connected satellite", m)
	default:
	}
}

func TestDiscoveredSatelliteMoves(t *testing.T) {
	before := esphometest.StartWith(t, esphometest.Options{Name: "kitchen"})
	after := esphometest.StartWith(t, esphometest.Options{Name: "kitchen"})
	disc := make(fakeDiscovery)
	h := runHub(t, Config{Discover: disc.discover})
	disc <- found(before)
	wantConnected(t, before)
	wantSubscribed(t, before)

	// A new address for the same MAC: the hub moves over.
	disc <- found(after)
	wantConnected(t, after)
	wantSubscribed(t, after)
	wantSatellites(t, h, 1)
	wantQuiet(t, before, "it moved away")
}

func TestDiscoveredSatelliteNeedsItsKey(t *testing.T) {
	d := esphometest.StartWith(t, esphometest.Options{Name: "kitchen", Key: testKey})
	disc := make(fakeDiscovery)
	runHub(t, Config{Discover: disc.discover})
	disc <- found(d)
	wantQuiet(t, d, "no key is configured for it")

	disc2 := make(fakeDiscovery)
	runHub(t, Config{Discover: disc2.discover, Key: func(s esphome.Service) string {
		if s.Name == "kitchen" {
			return testKey
		}
		return ""
	}})
	disc2 <- found(d)
	wantConnected(t, d)
	wantSubscribed(t, d)
}

// logs collects log messages.
type logs struct {
	mu   sync.Mutex
	msgs []string
}

func (l *logs) Enabled(context.Context, slog.Level) bool { return true }
func (l *logs) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.msgs = append(l.msgs, r.Message)
	return nil
}
func (l *logs) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *logs) WithGroup(string) slog.Handler      { return l }

// count is how many messages start with prefix.
func (l *logs) count(prefix string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, m := range l.msgs {
		if strings.HasPrefix(m, prefix) {
			n++
		}
	}
	return n
}

func TestMissingKeyWarnedOncePerAddress(t *testing.T) {
	d := esphometest.StartWith(t, esphometest.Options{Name: "kitchen", Key: testKey})
	var l logs
	disc := make(fakeDiscovery)
	runHub(t, Config{Discover: disc.discover, Logger: slog.New(&l)})
	for range 3 {
		disc <- found(d)
	}
	moved := found(d)
	moved.Address, moved.Addresses = "127.0.0.1:1", nil
	disc <- moved
	disc <- found(d) // back at the first address: warned again
	// Announced with a second address first: the same device, not warned.
	two := found(d)
	two.Address, two.Addresses = "127.0.0.1:2", []string{"127.0.0.1:2", d.Addr()}
	disc <- two
	const warning = "ESPHome device left out: it uses an API encryption key"
	deadline := time.Now().Add(3 * time.Second)
	for l.count(warning) < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	if n := l.count(warning); n != 3 {
		t.Errorf("%d warnings for 6 reports, 3 of them at a new address, want 3", n)
	}
}

func TestWrongKeyIsNotRetried(t *testing.T) {
	d := esphometest.StartWith(t, esphometest.Options{Name: "kitchen", Key: testKey})
	var l logs
	disc := make(fakeDiscovery)
	runHub(t, Config{Discover: disc.discover, Logger: slog.New(&l),
		Key: func(esphome.Service) string { return "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=" }})
	disc <- found(d)
	deadline := time.Now().Add(3 * time.Second)
	for l.count("Satellite left out: its configuration is wrong") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the wrong key wasn't reported")
		}
		time.Sleep(10 * time.Millisecond)
	}
	disc <- found(d) // the same address again: left alone
	time.Sleep(1500 * time.Millisecond)
	if n := l.count("Satellite left out: its configuration is wrong"); n != 1 {
		t.Errorf("%d tries with the wrong key, want 1", n)
	}
}

func TestMovedToAnAddressWithoutKey(t *testing.T) {
	// A satellite moves, and at its new address it wants a key the hub
	// hasn't got: the link to the old address is let go, not retried.
	d := esphometest.StartWith(t, esphometest.Options{Name: "kitchen"})
	var l logs
	disc := make(fakeDiscovery)
	h := runHub(t, Config{Discover: disc.discover, Logger: slog.New(&l)})
	disc <- found(d)
	wantSubscribed(t, d)
	moved := found(d)
	moved.Address, moved.Addresses, moved.Encrypted = "127.0.0.1:1", nil, true
	disc <- moved
	wantSatellites(t, h, 0)

	// Back at an address it can be reached at: connected again, after the
	// link let go.
	disc <- found(d)
	wantSubscribed(t, d)
	wantSatellites(t, h, 1)
}

func TestQuickMoves(t *testing.T) {
	// Three addresses in quick succession for one satellite: the last one
	// ends up connected, once.
	before := esphometest.StartWith(t, esphometest.Options{Name: "kitchen"})
	after := esphometest.StartWith(t, esphometest.Options{Name: "kitchen"})
	disc := make(fakeDiscovery)
	h := runHub(t, Config{Discover: disc.discover})
	disc <- found(before)
	wantSubscribed(t, before)
	dead := found(before)
	dead.Address, dead.Addresses = "127.0.0.1:1", nil
	disc <- dead
	disc <- found(after)
	wantSubscribed(t, after)
	wantSatellites(t, h, 1)
}
