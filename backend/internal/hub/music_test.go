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

// wantNoPlay checks the hub doesn't tell d to play for a while.
func wantNoPlay(t *testing.T, d *esphometest.Device, why string) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case m := <-d.Received():
			if c, ok := m.(*esphomepb.MediaPlayerCommandRequest); ok && c.HasMediaUrl {
				t.Fatalf("the hub started music: %s", why)
			}
		case <-deadline:
			return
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

func wantReceiver(t *testing.T, rx fakeReceiver) receiverRun {
	t.Helper()
	select {
	case run := <-rx:
		return run
	case <-time.After(5 * time.Second):
		t.Fatal("the hub didn't start a receiver")
		return receiverRun{}
	}
}

func startMusic(t *testing.T) (*Hub, *esphometest.Device, fakeReceiver, receiverRun) {
	t.Helper()
	d := esphometest.StartWith(t, esphometest.Options{Name: "kitchen"})
	rx := make(fakeReceiver, 4)
	h := runHub(t, Config{Satellites: []esphome.Config{{Address: d.Addr()}}, Receiver: rx.run})
	run := wantReceiver(t, rx)
	if run.name != "Alfred kitchen" {
		t.Errorf("receiver %q, want Alfred kitchen", run.name)
	}
	wantSubscribed(t, d)
	return h, d, rx, run
}

func get(t *testing.T, method, url string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func TestMusicPlaysOnTheSatellite(t *testing.T) {
	h, d, _, run := startMusic(t)
	if got := h.SpotifyDevice(); got != "Alfred kitchen" {
		t.Errorf("SpotifyDevice = %q, want Alfred kitchen", got)
	}

	// The receiver is held until the satellite listens: nothing is lost.
	go play(run.w, 300*time.Millisecond)
	url := wantPlay(t, d)
	if head := get(t, http.MethodHead, url); head.StatusCode != http.StatusOK || head.Header.Get("Content-Type") != "audio/wav" {
		t.Errorf("HEAD: %s, %q", head.Status, head.Header.Get("Content-Type"))
	}
	time.Sleep(200 * time.Millisecond) // a HEAD doesn't count as listening
	resp := get(t, http.MethodGet, url)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "audio/wav" {
		t.Fatalf("stream: %s, %q", resp.Status, resp.Header.Get("Content-Type"))
	}
	header := make([]byte, 44)
	if _, err := io.ReadFull(resp.Body, header); err != nil || !bytes.Equal(header, streamingWAVHeader()) {
		t.Fatalf("stream header %x, %v", header, err)
	}
	want := pcm(300 * time.Millisecond)
	got := make([]byte, len(want))
	if _, err := io.ReadFull(resp.Body, got); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("stream audio: %d bytes (%v), want the whole %d from the start", len(got), err, len(want))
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
	if ended := get(t, http.MethodGet, url); ended.StatusCode != http.StatusNotFound {
		t.Errorf("an ended stream: %s, want 404", ended.Status)
	}
}

func TestMusicNobodyListens(t *testing.T) {
	// A satellite that never fetches the stream holds the receiver only
	// for a while.
	musicJoinWait = 300 * time.Millisecond
	t.Cleanup(func() { musicJoinWait = 5 * time.Second })
	_, d, _, run := startMusic(t)
	done := make(chan struct{})
	go func() { play(run.w, 100*time.Millisecond); close(done) }()
	wantPlay(t, d)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the receiver was held although nobody listens")
	}
}

func TestMusicIsPacedToRealTime(t *testing.T) {
	_, d, _, run := startMusic(t)
	took := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		play(run.w, 1500*time.Millisecond)
		took <- time.Since(start)
	}()
	resp := get(t, http.MethodGet, wantPlay(t, d))
	go func() { _, _ = io.Copy(io.Discard, resp.Body) }()
	if d := <-took; d < 1500*time.Millisecond-musicLead-100*time.Millisecond {
		t.Errorf("1.5 s of music taken in %v, want about real time", d)
	}
}

func TestMusicResumesAfterReconnect(t *testing.T) {
	musicJoinWait = 300 * time.Millisecond
	t.Cleanup(func() { musicJoinWait = 5 * time.Second })
	_, d, rx, run := startMusic(t)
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
	select {
	case again := <-rx:
		t.Errorf("a second receiver %q for the same satellite", again.name)
	case <-time.After(500 * time.Millisecond):
	}
}

func TestMusicStoppedWhileAway(t *testing.T) {
	// The music stops while the satellite is disconnected: it doesn't start
	// again when the satellite comes back.
	musicJoinWait, musicIdle = 200*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { musicJoinWait, musicIdle = 5*time.Second, 1500*time.Millisecond })
	_, d, _, run := startMusic(t)
	go play(run.w, 100*time.Millisecond)
	wantPlay(t, d)
	d.Drop() // back after Keep's 1 s backoff, by when the music stopped
	wantSubscribed(t, d)
	wantNoPlay(t, d, "the music had stopped while it was away")
}

func TestNoMusicWithoutMediaPlayer(t *testing.T) {
	d := esphometest.StartWith(t, esphometest.Options{Name: "kitchen", NoMediaPlayer: true})
	rx := make(fakeReceiver, 1)
	h := runHub(t, Config{Satellites: []esphome.Config{{Address: d.Addr()}}, Receiver: rx.run})
	wantSubscribed(t, d)
	select {
	case run := <-rx:
		t.Errorf("receiver %q for a satellite without a media player", run.name)
	case <-time.After(1500 * time.Millisecond):
	}
	if got := h.SpotifyDevice(); got != "" {
		t.Errorf("SpotifyDevice = %q, want \"\"", got)
	}
}

func TestMusicNamesDontCollide(t *testing.T) {
	a := esphometest.StartWith(t, esphometest.Options{Name: "kitchen", MAC: "02:00:00:00:00:0a"})
	b := esphometest.StartWith(t, esphometest.Options{Name: "kitchen", MAC: "02:00:00:00:00:0b"})
	rx := make(fakeReceiver, 2)
	runHub(t, Config{Satellites: []esphome.Config{{Address: a.Addr()}, {Address: b.Addr()}}, Receiver: rx.run})
	first, second := wantReceiver(t, rx), wantReceiver(t, rx)
	if first.name == second.name {
		t.Errorf("both receivers are named %q", first.name)
	}
}

func TestNoSpotifyDeviceWithoutMusic(t *testing.T) {
	h := start(t)
	if got := h.hub.SpotifyDevice(); got != "" {
		t.Errorf("SpotifyDevice without a receiver = %q, want \"\"", got)
	}
}

func TestMusicHoldIsNotAPause(t *testing.T) {
	// The satellite takes longer to listen than musicIdle: the hold doesn't
	// count as the music stopping, and nothing is lost.
	musicIdle = 200 * time.Millisecond
	t.Cleanup(func() { musicIdle = 1500 * time.Millisecond })
	_, d, _, run := startMusic(t)
	go play(run.w, 200*time.Millisecond)
	url := wantPlay(t, d)
	time.Sleep(600 * time.Millisecond)
	resp := get(t, http.MethodGet, url)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream after the hold: %s (stopped during the hold?)", resp.Status)
	}
	want := pcm(200 * time.Millisecond)
	got := make([]byte, 44+len(want))
	if _, err := io.ReadFull(resp.Body, got); err != nil || !bytes.Equal(got[44:], want) {
		t.Fatalf("stream audio after the hold: %v", err)
	}
}

func TestMusicPacingStartsOverAfterAStall(t *testing.T) {
	// A gap shorter than musicIdle: the clock starts over, so the receiver
	// doesn't burst ahead to make up for it.
	_, d, _, run := startMusic(t)
	go play(run.w, 100*time.Millisecond)
	resp := get(t, http.MethodGet, wantPlay(t, d))
	go func() { _, _ = io.Copy(io.Discard, resp.Body) }()
	time.Sleep(900 * time.Millisecond) // the stall
	start := time.Now()
	play(run.w, time.Second)
	if took := time.Since(start); took < time.Second-musicLead-100*time.Millisecond {
		t.Errorf("1 s of music after a stall taken in %v, want about real time", took)
	}
}

func TestMusicHeldWriteEndsWithTheHub(t *testing.T) {
	// The satellite never listens; the hub stops while a write is held.
	d := esphometest.StartWith(t, esphometest.Options{Name: "kitchen"})
	rx := make(fakeReceiver, 1)
	_, stop := runHubCancel(t, Config{Satellites: []esphome.Config{{Address: d.Addr()}}, Receiver: rx.run})
	run := wantReceiver(t, rx)
	wrote := make(chan struct{})
	go func() { _, _ = run.w.Write(pcm(20 * time.Millisecond)); close(wrote) }()
	wantPlay(t, d)
	began := time.Now()
	stop()
	select {
	case <-wrote:
	case <-time.After(3 * time.Second):
		t.Fatal("the held write didn't return when the hub stopped")
	}
	if took := time.Since(began); took > musicJoinWait/2 {
		t.Errorf("the held write took %v after the hub stopped", took)
	}
}

func TestMusicPlayAfterStop(t *testing.T) {
	// Music stops and starts again: the new stream's play comes after the
	// old one's STOP.
	musicJoinWait, musicIdle = 100*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { musicJoinWait, musicIdle = 5*time.Second, 1500*time.Millisecond })
	_, d, _, run := startMusic(t)
	go play(run.w, 40*time.Millisecond)
	first := wantPlay(t, d)
	wantStop(t, d)
	go play(run.w, 40*time.Millisecond)
	if second := wantPlay(t, d); second == first {
		t.Errorf("the new music plays the old stream %s", second)
	}
}

func TestMusicPlayWaitsForCommandsInFlight(t *testing.T) {
	// A media player command in flight (e.g. the previous stream's STOP)
	// holds the new stream's play until it's done.
	musicJoinWait = 100 * time.Millisecond
	t.Cleanup(func() { musicJoinWait = 5 * time.Second })
	h, d, _, run := startMusic(t)
	var sp *speaker
	deadline := time.Now().Add(3 * time.Second)
	for sp == nil {
		h.mu.Lock()
		for _, s := range h.speakers {
			sp = s
		}
		h.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("no speaker")
		}
	}
	sp.commands.Lock() // a command in flight
	go play(run.w, 40*time.Millisecond)
	wantNoPlay(t, d, "a command was in flight")
	sp.commands.Unlock()
	wantPlay(t, d)
}

func TestMusicStalePlayIsDropped(t *testing.T) {
	// A play that waited behind the STOP of its own stream isn't sent: the
	// satellite isn't switched to an ended stream.
	musicJoinWait, musicIdle = 100*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { musicJoinWait, musicIdle = 5*time.Second, 1500*time.Millisecond })
	h, d, _, run := startMusic(t)
	go play(run.w, 40*time.Millisecond)
	wantPlay(t, d)
	var sp *speaker
	h.mu.Lock()
	for _, s := range h.speakers {
		sp = s
	}
	h.mu.Unlock()
	sp.mu.Lock()
	st, s := sp.stream, sp.session
	sp.mu.Unlock()
	wantStop(t, d) // the stream ended
	sp.play(context.Background(), s, st)
	wantNoPlay(t, d, "its stream had ended")
}
