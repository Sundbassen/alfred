package wiring

import (
	"os"
	"path/filepath"
	"testing"

	"gitlab.com/tozd/go/errors"

	"github.com/sundbassen/alfred/internal/esphome"
	"github.com/sundbassen/alfred/internal/platform/fault"
)

func TestSatelliteKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "satellites.json")
	const byName, byMAC = "px7tsbK3C7bpXHr2OevEV2ZMg/FXNUw4ZJUmhRZhFHo=", "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
	data := `{"Home-Assistant-Voice-0a1b2c": "` + byName + `", "AA:BB:CC:DD:EE:FF": "` + byMAC + `"}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	key, n, err := SatelliteKeys(path)
	if err != nil || n != 2 {
		t.Fatalf("SatelliteKeys: %d keys, %v", n, err)
	}
	for _, tc := range []struct {
		s    esphome.Service
		want string
	}{
		{esphome.Service{Name: "home-assistant-voice-0a1b2c"}, byName},
		{esphome.Service{Name: "other", MAC: "aabbccddeeff"}, byMAC},
		{esphome.Service{Name: "home-assistant-voice-0a1b2c", MAC: "aabbccddeeff"}, byMAC},
		{esphome.Service{Name: "kitchen", MAC: "020000000001"}, ""},
	} {
		if got := key(tc.s); got != tc.want {
			t.Errorf("key(%+v) = %q, want %q", tc.s, got, tc.want)
		}
	}

	// Readable by others: refused.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SatelliteKeys(path); !errors.Is(err, fault.ErrInvalidValue) {
		t.Errorf("a 0644 keys file: %v, want ErrInvalidValue", err)
	}

	// A malformed key: refused at startup, not per device later.
	if err := os.WriteFile(path, []byte(`{"kitchen": "short"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SatelliteKeys(path); !errors.Is(err, fault.ErrInvalidValue) {
		t.Errorf("a malformed key: %v, want ErrInvalidValue", err)
	}

	// Two entries for one device with different keys: refused.
	if err := os.WriteFile(path, []byte(`{"kitchen": "`+byName+`", "Kitchen": "`+byMAC+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SatelliteKeys(path); !errors.Is(err, fault.ErrInvalidValue) {
		t.Errorf("two keys for one device: %v, want ErrInvalidValue", err)
	}

	// Not JSON.
	if err := os.WriteFile(path, []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := SatelliteKeys(path); !errors.Is(err, fault.ErrDecoding) {
		t.Errorf("a broken keys file: %v, want ErrDecoding", err)
	}

	// Missing: no keys.
	key, n, err = SatelliteKeys(filepath.Join(t.TempDir(), "missing.json"))
	if err != nil || n != 0 || key(esphome.Service{Name: "kitchen"}) != "" {
		t.Errorf("missing keys file: %v", err)
	}
}

func TestAllowed(t *testing.T) {
	s := esphome.Service{Name: "home-assistant-voice-0a1b2c", FriendlyName: "Kitchen"}
	for _, tc := range []struct {
		names []string
		want  bool
	}{
		{nil, true},
		{[]string{"kitchen"}, true},
		{[]string{"HOME-ASSISTANT-VOICE-0A1B2C"}, true},
		{[]string{"bedroom"}, false},
	} {
		if got := allowed(tc.names, s); got != tc.want {
			t.Errorf("allowed(%v) = %v, want %v", tc.names, got, tc.want)
		}
	}
}

func TestHubConfigFromEnv(t *testing.T) {
	t.Setenv("ALFRED_SATELLITE_DISCOVERY", "")
	t.Setenv("ALFRED_SATELLITE_NAMES", " kitchen , ,bedroom")
	cfg := ConfigFromEnv().Hub
	if !cfg.Discovery || len(cfg.Names) != 2 || cfg.Names[0] != "kitchen" || cfg.Names[1] != "bedroom" {
		t.Errorf("hub config = %+v", cfg)
	}
	if SatelliteDiscovery(cfg, nil) == nil {
		t.Error("discovery on, but no Discover")
	}
	for _, off := range []string{"off", "0", "false", "No"} {
		t.Setenv("ALFRED_SATELLITE_DISCOVERY", off)
		if cfg := ConfigFromEnv().Hub; cfg.Discovery || SatelliteDiscovery(cfg, nil) != nil {
			t.Errorf("ALFRED_SATELLITE_DISCOVERY=%s: discovery still on", off)
		}
	}
}
