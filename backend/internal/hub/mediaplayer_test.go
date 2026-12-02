package hub

import (
	"context"
	"math"
	"testing"
	"time"

	"gitlab.com/tozd/go/errors"

	"github.com/sundbassen/alfred/internal/assistant"
	"github.com/sundbassen/alfred/internal/esphome"
	"github.com/sundbassen/alfred/internal/esphome/esphomepb"
	"github.com/sundbassen/alfred/internal/esphome/esphometest"
	"github.com/sundbassen/alfred/internal/platform/fault"
)

func wantVolume(t *testing.T, h *Hub, level float64, muted bool) {
	t.Helper()
	got, gotMuted, err := h.Volume(context.Background())
	if err != nil {
		t.Fatalf("Volume: %v", err)
	}
	if float32(got) != float32(level) || gotMuted != muted {
		t.Errorf("Volume = %v, muted %v; want %v, muted %v", got, gotMuted, level, muted)
	}
}

// wantCommand waits for the hub's next media player command.
func (h *harness) wantCommand() *esphomepb.MediaPlayerCommandRequest {
	h.t.Helper()
	for {
		if m, ok := h.next().(*esphomepb.MediaPlayerCommandRequest); ok {
			return m
		}
	}
}

func TestVolume(t *testing.T) {
	h := start(t)
	wantVolume(t, h.hub, 0.5, false) // the device's state

	if err := h.hub.SetVolume(context.Background(), 0.8); err != nil {
		t.Fatal(err)
	}
	if m := h.wantCommand(); m.Key != esphometest.MediaPlayerKey || !m.HasVolume || m.Volume != 0.8 || m.HasCommand {
		t.Errorf("command %+v, want volume 0.8", m)
	}
	wantVolume(t, h.hub, 0.8, false) // reported by the device before SetVolume returned
	if p := h.device.Player(); p.Volume != 0.8 {
		t.Errorf("device volume %v, want 0.8", p.Volume)
	}

	if err := h.hub.SetMute(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if m := h.wantCommand(); !m.HasCommand || m.Command != esphomepb.MediaPlayerCommand_MEDIA_PLAYER_COMMAND_MUTE {
		t.Errorf("command %+v, want mute", m)
	}
	wantVolume(t, h.hub, 0.8, true)
	if err := h.hub.SetMute(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if m := h.wantCommand(); m.Command != esphomepb.MediaPlayerCommand_MEDIA_PLAYER_COMMAND_UNMUTE {
		t.Errorf("command %+v, want unmute", m)
	}

	// Levels outside 0–1 are clamped.
	if err := h.hub.SetVolume(context.Background(), 1.4); err != nil {
		t.Fatal(err)
	}
	if m := h.wantCommand(); m.Volume != 1 {
		t.Errorf("volume %v sent for 1.4, want 1", m.Volume)
	}
}

func TestVolumeFromTheDevice(t *testing.T) {
	// Someone turns the dial: the hub follows the device's reports.
	h := start(t)
	wantVolume(t, h.hub, 0.5, false)
	if err := h.device.SetVolume(0.3); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if level, _, err := h.hub.Volume(context.Background()); err == nil && float32(level) == 0.3 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the hub didn't follow the device's volume")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestVolumeDeviceDoesntReport(t *testing.T) {
	// A device that takes the command but doesn't report it: after a
	// moment the hub takes it as done.
	h := start(t)
	wantVolume(t, h.hub, 0.5, false)
	began := time.Now()
	h.device.Mute() // from now on nothing it sends arrives
	if err := h.hub.SetMute(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took < commandWait/2 || took > 3*commandWait {
		t.Errorf("SetMute took %v, want about %v (waiting for a report)", took, commandWait)
	}
	wantVolume(t, h.hub, 0.5, true)
}

func TestVolumeWithoutMediaPlayer(t *testing.T) {
	d := esphometest.StartWith(t, esphometest.Options{Name: "kitchen", NoMediaPlayer: true})
	h := runHub(t, Config{Satellites: []esphome.Config{{Address: d.Addr()}}})
	wantSubscribed(t, d)
	began := time.Now()
	_, _, err := h.Volume(context.Background())
	var spoken *assistant.SpokenError
	if !errors.Is(err, fault.ErrNotFound) || !errors.As(err, &spoken) {
		t.Errorf("Volume: %v, want a spoken ErrNotFound", err)
	}
	if time.Since(began) > 2*time.Second {
		t.Error("Volume waited for a media player the satellite said it hasn't got")
	}
}

func TestVolumeWithoutSatellites(t *testing.T) {
	h := runHub(t, Config{})
	if err := h.SetVolume(context.Background(), 0.5); !errors.Is(err, fault.ErrServiceUnavailable) {
		t.Errorf("SetVolume: %v, want ErrServiceUnavailable", err)
	}
}

func TestVolumeGoesToTheSatelliteThatHeard(t *testing.T) {
	kitchen := esphometest.StartWith(t, esphometest.Options{Name: "kitchen", MAC: "02:00:00:00:00:0a"})
	bedroom := esphometest.StartWith(t, esphometest.Options{Name: "bedroom", MAC: "02:00:00:00:00:0b"})
	h := runHub(t, Config{Satellites: []esphome.Config{{Address: kitchen.Addr()}, {Address: bedroom.Addr()}}})
	wantSubscribed(t, kitchen)
	wantSubscribed(t, bedroom)
	if err := h.SetVolume(context.Background(), 0.9); !errors.Is(err, fault.ErrServiceUnavailable) {
		t.Errorf("SetVolume before any command, with two satellites: %v, want ErrServiceUnavailable", err)
	}

	// The bedroom hears a command (then stops it).
	if err := bedroom.Send(&esphomepb.VoiceAssistantRequest{Start: true, WakeWordPhrase: "hey alfred"}); err != nil {
		t.Fatal(err)
	}
	for {
		if _, ok := (<-bedroom.Received()).(*esphomepb.VoiceAssistantResponse); ok {
			break
		}
	}
	_ = bedroom.Send(&esphomepb.VoiceAssistantRequest{Start: false})

	if err := h.SetVolume(context.Background(), 0.9); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for bedroom.Player().Volume != 0.9 {
		if time.Now().After(deadline) {
			t.Fatal("the bedroom's volume didn't change")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if v := kitchen.Player().Volume; v != 0.5 {
		t.Errorf("kitchen volume %v, want it unchanged (0.5)", v)
	}
}

// louder does what the volume skill does for "louder" (or quieter, with a
// negative step): set the level a step from the current one, and unmute.
func louder(t *testing.T, h *Hub, step float64) {
	t.Helper()
	ctx := context.Background()
	level, muted, err := h.Volume(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.SetVolume(ctx, level+step); err != nil {
		t.Fatal(err)
	}
	if muted {
		if err := h.SetMute(ctx, false); err != nil {
			t.Fatal(err)
		}
	}
}

func TestVolumeWhileMutedOnLinuxVoiceAssistant(t *testing.T) {
	// linux-voice-assistant reports "muted, volume 0": the hub keeps the
	// volume from before, so louder and quieter while muted work from it.
	d := esphometest.StartWith(t, esphometest.Options{Name: "laptop", MuteZeroesVolume: true})
	h := runHub(t, Config{Satellites: []esphome.Config{{Address: d.Addr()}}})
	wantSubscribed(t, d)
	ctx := context.Background()
	if err := h.SetVolume(ctx, 0.8); err != nil {
		t.Fatal(err)
	}
	if err := h.SetMute(ctx, true); err != nil {
		t.Fatal(err)
	}
	if p := d.Player(); p.Volume != 0 || !p.Muted {
		t.Fatalf("device %+v, want muted at 0 (like linux-voice-assistant)", p)
	}
	wantVolume(t, h, 0.8, true)

	louder(t, h, 0.1)
	if p := d.Player(); math.Abs(float64(p.Volume)-0.9) > 1e-6 || p.Muted {
		t.Errorf("louder while muted: device %+v, want 0.9 unmuted", p)
	}

	if err := h.SetMute(ctx, true); err != nil {
		t.Fatal(err)
	}
	louder(t, h, -0.1)
	if p := d.Player(); math.Abs(float64(p.Volume)-0.8) > 1e-6 || p.Muted {
		t.Errorf("quieter while muted: device %+v, want 0.8 unmuted", p)
	}
}

func TestVolumeCommandSatelliteDisconnects(t *testing.T) {
	h := start(t)
	wantVolume(t, h.hub, 0.5, false)
	h.device.Mute() // its reports are lost, so the command waits
	done := make(chan error, 1)
	go func() { done <- h.hub.SetMute(context.Background(), true) }()
	h.wantCommand()
	h.device.Drop()
	select {
	case err := <-done:
		if !errors.Is(err, fault.ErrServiceUnavailable) {
			t.Errorf("SetMute: %v, want ErrServiceUnavailable", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SetMute didn't return when the satellite disconnected")
	}
}

func TestVolumeCommandCancelled(t *testing.T) {
	h := start(t)
	wantVolume(t, h.hub, 0.5, false)
	h.device.Mute()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := h.hub.SetMute(ctx, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("SetMute: %v, want its context's deadline", err)
	}
}

func TestVolumeTargetLeaves(t *testing.T) {
	// The satellite that last heard its wake word disconnects: the volume
	// goes to the one still connected.
	kitchen := esphometest.StartWith(t, esphometest.Options{Name: "kitchen", MAC: "02:00:00:00:00:0a"})
	bedroom := esphometest.StartWith(t, esphometest.Options{Name: "bedroom", MAC: "02:00:00:00:00:0b"})
	h := runHub(t, Config{Satellites: []esphome.Config{{Address: kitchen.Addr()}, {Address: bedroom.Addr()}}})
	wantSubscribed(t, kitchen)
	wantSubscribed(t, bedroom)
	if err := bedroom.Send(&esphomepb.VoiceAssistantRequest{Start: true, WakeWordPhrase: "hey alfred"}); err != nil {
		t.Fatal(err)
	}
	for {
		if _, ok := (<-bedroom.Received()).(*esphomepb.VoiceAssistantResponse); ok {
			break
		}
	}
	bedroom.Drop() // the hub reconnects after a second; act before that
	wantSatellites(t, h, 1)
	if err := h.SetVolume(context.Background(), 0.2); err != nil {
		t.Fatal(err)
	}
	if v := kitchen.Player().Volume; v != 0.2 {
		t.Errorf("kitchen volume %v, want 0.2", v)
	}
}

func TestVolumeZeroOnESPHome(t *testing.T) {
	// ESPHome mutes itself at volume 0: "set the volume to 0", then
	// louder, works from 0.
	h := start(t)
	ctx := context.Background()
	if err := h.hub.SetVolume(ctx, 0.7); err != nil {
		t.Fatal(err)
	}
	if err := h.hub.SetVolume(ctx, 0); err != nil {
		t.Fatal(err)
	}
	wantVolume(t, h.hub, 0, true)
	louder(t, h.hub, 0.1)
	if p := h.device.Player(); math.Abs(float64(p.Volume)-0.1) > 1e-6 || p.Muted {
		t.Errorf("louder from 0: device %+v, want 0.1 unmuted", p)
	}
	wantVolume(t, h.hub, 0.1, false)
}

func TestVolumeZeroWhileMutedOnLinuxVoiceAssistant(t *testing.T) {
	// "Set the volume to 0" while muted on linux-voice-assistant: the hub's
	// copy already shows it muted, so it's done without a wait, and the
	// volume is 0 from then on, also after unmuting.
	d := esphometest.StartWith(t, esphometest.Options{Name: "laptop", MuteZeroesVolume: true})
	h := runHub(t, Config{Satellites: []esphome.Config{{Address: d.Addr()}}})
	wantSubscribed(t, d)
	ctx := context.Background()
	if err := h.SetMute(ctx, true); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if err := h.SetVolume(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > commandWait/2 {
		t.Errorf("SetVolume(0) while muted took %v, want no wait for a report", took)
	}
	wantVolume(t, h, 0, true)
	if err := h.SetMute(ctx, false); err != nil {
		t.Fatal(err)
	}
	wantVolume(t, h, 0, false)
}
