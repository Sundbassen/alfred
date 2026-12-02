package hub

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/sundbassen/alfred/internal/esphome"
	"github.com/sundbassen/alfred/internal/esphome/esphomepb"
	"github.com/sundbassen/alfred/internal/esphome/esphometest"
)

// fakeReceiver hands the test each receiver the hub starts.
type fakeReceiver chan receiverRun

type receiverRun struct {
	name string
	w    io.Writer
}

func (f fakeReceiver) run(ctx context.Context, name string, w io.Writer) {
	select {
	case f <- receiverRun{name, w}:
	case <-ctx.Done():
	}
	<-ctx.Done()
}

// pcm is d of music: a recognizable byte pattern.
func pcm(d time.Duration) []byte {
	return bytes.Repeat([]byte{1, 2, 3, 4}, int(d*musicBytesPS/time.Second)/4)
}

// play writes d of music to w in 20 ms writes, like librespot.
func play(w io.Writer, d time.Duration) {
	chunk := pcm(20 * time.Millisecond)
	for range int(d / (20 * time.Millisecond)) {
		_, _ = w.Write(chunk)
	}
}

// wantPlay waits for the hub to tell d's media player to play a URL.
func wantPlay(t *testing.T, d *esphometest.Device) string {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case m := <-d.Received():
			if c, ok := m.(*esphomepb.MediaPlayerCommandRequest); ok && c.HasMediaUrl {
				if c.Key != esphometest.MediaPlayerKey || c.HasAnnouncement && c.Announcement {
					t.Errorf("play command %+v, want music on the media player", c)
				}
				return c.MediaUrl
			}
		case <-deadline:
			t.Fatal("the hub didn't start the music on the satellite")
		}
	}
}

// wantStop waits for the hub to tell d's media player to stop.
func wantStop(t *testing.T, d *esphometest.Device) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case m := <-d.Received():
			if c, ok := m.(*esphomepb.MediaPlayerCommandRequest); ok && c.HasCommand &&
				c.Command == esphomepb.MediaPlayerCommand_MEDIA_PLAYER_COMMAND_STOP {
				return
			}
		case <-deadline:
			t.Fatal("the hub didn't stop the music on the satellite")
		}
	}
}

func startMusic(t *testing.T) (*Hub, *esphometest.Device, receiverRun) {
	t.Helper()
	d := esphometest.StartWith(t, esphometest.Options{Name: "kitchen"})
	rx := make(fakeReceiver, 1)
	h := runHub(t, Config{Satellites: []esphome.Config{{Address: d.Addr()}}, Receiver: rx.run})
	var run receiverRun
	select {
	case run = <-rx:
	case <-time.After(5 * time.Second):
		t.Fatal("the hub didn't start a receiver")
	}
	if run.name != "Alfred kitchen" {
		t.Errorf("receiver %q, want Alfred kitchen", run.name)
	}
	wantSubscribed(t, d)
	return h, d, run
}

func TestMusicPlaysOnTheSatellite(t *testing.T) {
	h, d, run := startMusic(t)
	if got := h.SpotifyDevice(); got != "Alfred kitchen" {
		t.Errorf("SpotifyDevice = %q, want Alfred kitchen", got)
	}

	go play(run.w, 300*time.Millisecond)
	url := wantPlay(t, d)
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "audio/wav" {
		t.Fatalf("stream: %s, %q", resp.Status, resp.Header.Get("Content-Type"))
	}
	header := make([]byte, 44)
	if _, err := io.ReadFull(resp.Body, header); err != nil || !bytes.Equal(header, streamingWAVHeader()) {
		t.Fatalf("stream header %x, %v", header, err)
	}
	go play(run.w, 300*time.Millisecond) // music written while listening arrives
	got := make([]byte, 4096)
	if _, err := io.ReadFull(resp.Body, got); err != nil || !bytes.Equal(got, pcm(time.Second)[:4096]) {
		t.Fatalf("stream audio %x…, %v", got[:8], err)
	}

	// The music pauses: the hub stops the satellite, and the stream ends.
	wantStop(t, d)
	done := make(chan error, 1)
	go func() { _, err := io.Copy(io.Discard, resp.Body); done <- err }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the stream didn't end when the music stopped")
	}
	if _, err := http.Get(url); err == nil {
		if r, _ := http.Get(url); r != nil && r.StatusCode != http.StatusNotFound {
			t.Errorf("an ended stream: %s, want 404", r.Status)
		}
	}
}

func TestMusicIsPacedToRealTime(t *testing.T) {
	_, d, run := startMusic(t)
	start := time.Now()
	play(run.w, 1500*time.Millisecond)
	if took := time.Since(start); took < 1500*time.Millisecond-musicLead-100*time.Millisecond {
		t.Errorf("1.5 s of music taken in %v, want about real time", took)
	}
	wantPlay(t, d)
}

func TestMusicResumesAfterReconnect(t *testing.T) {
	_, d, run := startMusic(t)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				play(run.w, 100*time.Millisecond)
			}
		}
	}()
	wantPlay(t, d)
	d.Drop() // the satellite restarts; the receiver keeps playing
	wantSubscribed(t, d)
	wantPlay(t, d)
}

func TestNoSpotifyDeviceWithoutMusic(t *testing.T) {
	h := start(t)
	if got := h.hub.SpotifyDevice(); got != "" {
		t.Errorf("SpotifyDevice without a receiver = %q, want \"\"", got)
	}
}
