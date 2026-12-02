package wiring

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gitlab.com/tozd/go/errors"

	"github.com/sundbassen/alfred/internal/esphome"
	"github.com/sundbassen/alfred/internal/hub"
	"github.com/sundbassen/alfred/internal/librespot"
	"github.com/sundbassen/alfred/internal/platform/fault"
)

// HubConfig configures cmd/hub.
type HubConfig struct {
	// Satellites are the devices in ALFRED_SATELLITES, connected to as
	// configured.
	Satellites []esphome.Config
	// MediaAddr is where satellites fetch reply audio from.
	MediaAddr string
	// Discovery finds satellites on the local network over mDNS.
	Discovery bool
	// Names, if set, limits discovery to devices with one of these names
	// or friendly names (case-insensitive).
	Names []string
	// KeysFile holds the API encryption keys of discovered devices (see
	// SatelliteKeys).
	KeysFile string
	// Librespot makes the satellites Spotify Connect speakers.
	Librespot librespot.Config
}

// SatelliteMusic returns the hub's Receiver: librespot, one per satellite.
// It's nil, with a log line, when librespot isn't installed or nobody has
// logged in yet (make librespot-login): the hub then plays no music.
func SatelliteMusic(cfg HubConfig, logger *slog.Logger) hub.Receiver {
	if err := librespot.Check(cfg.Librespot); err != nil {
		logger.Info("Music on satellites disabled: install librespot and run make librespot-login", slog.String("error", err.Error()))
		return nil
	}
	lcfg := cfg.Librespot
	lcfg.Logger = logger
	return func(ctx context.Context, name string, w io.Writer) { librespot.Run(ctx, lcfg, name, w) }
}

// DefaultSatelliteKeysFile is ~/.config/alfred/satellites.json.
func DefaultSatelliteKeysFile() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		dir = "."
	}
	return filepath.Join(dir, "alfred", "satellites.json")
}

// SatelliteDiscovery returns the hub's Discover: esphome.Browse, limited to
// cfg.Names if set. It's nil with discovery off.
func SatelliteDiscovery(cfg HubConfig, logger *slog.Logger) func(context.Context, func(esphome.Service)) {
	if !cfg.Discovery {
		return nil
	}
	return func(ctx context.Context, found func(esphome.Service)) {
		esphome.Browse(ctx, logger, func(s esphome.Service) {
			if allowed(cfg.Names, s) {
				found(s)
			}
		})
	}
}

func allowed(names []string, s esphome.Service) bool {
	if len(names) == 0 {
		return true
	}
	return slices.ContainsFunc(names, func(n string) bool {
		return strings.EqualFold(n, s.Name) || (s.FriendlyName != "" && strings.EqualFold(n, s.FriendlyName))
	})
}

// SatelliteKeys reads the API encryption keys of discovered satellites
// from path and returns the hub's Key, which looks a device up by MAC
// address (any notation) or name. The file is a JSON object of keys
// (base64, as in the device's ESPHome configuration) by MAC address or
// device name:
//
//	{"home-assistant-voice-0a1b2c": "px7tsbK3C7bp…", "aa:bb:cc:dd:ee:ff": "…"}
//
// It must not be readable by others (mode 0600): fault.ErrInvalidValue
// otherwise. A missing file means no keys. n is how many keys it holds.
func SatelliteKeys(path string) (key func(esphome.Service) string, n int, err error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return func(esphome.Service) string { return "" }, 0, nil
	}
	if err != nil {
		return nil, 0, errors.WithMessagef(err, "satellite keys %s", path)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, 0, errors.WithMessagef(err, "satellite keys %s", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, 0, errors.WithMessagef(fault.ErrInvalidValue, "satellite keys %s can be read by others: chmod 600 it", path)
	}
	var raw map[string]string
	if err := json.NewDecoder(f).Decode(&raw); err != nil {
		return nil, 0, errors.WithMessagef(errors.Prefix(err, fault.ErrDecoding), "satellite keys %s", path)
	}
	keys := make(map[string]string, len(raw))
	for id, key := range raw {
		if err := esphome.CheckKey(key); err != nil {
			return nil, 0, errors.WithMessagef(err, "satellite keys %s: %s", path, id)
		}
		norm := normalizeID(id)
		if other, ok := keys[norm]; ok && other != key {
			return nil, 0, errors.WithMessagef(fault.ErrInvalidValue, "satellite keys %s: %s and another entry name the same device with different keys", path, id)
		}
		keys[norm] = key
	}
	return func(s esphome.Service) string {
		if s.MAC != "" {
			if key, ok := keys[s.MAC]; ok {
				return key
			}
		}
		return keys[strings.ToLower(s.Name)]
	}, len(keys), nil
}

// normalizeID writes a MAC address like esphome.NormalizeMAC and a device
// name in lowercase.
func normalizeID(id string) string {
	if isMAC(id) {
		return esphome.NormalizeMAC(id)
	}
	return strings.ToLower(id)
}

// isMAC reports whether id is written as a MAC address: 12 hex digits,
// optionally separated by ":" or "-".
func isMAC(id string) bool {
	digits := 0
	for _, r := range id {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f', r >= 'A' && r <= 'F':
			digits++
		case r == ':' || r == '-':
		default:
			return false
		}
	}
	return digits == 12
}
