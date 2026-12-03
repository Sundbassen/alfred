package hub

import (
	"context"
	"encoding/binary"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/sundbassen/alfred/internal/esphome/esphomepb"
)

// Music on satellites: the hub runs a Spotify Connect receiver for each
// satellite (Config.Receiver, librespot), paces what it plays in real time
// and streams it to the satellite's media player as a live WAV, telling
// the media player to play when the music starts and to stop when it
// pauses or stops.

// The receiver's PCM: 44.1 kHz, stereo, 16-bit.
const (
	musicRate     = 44100
	musicChannels = 2
	musicBytesPS  = musicRate * musicChannels * 2
)

const (
	// musicLead is how far ahead of real time the hub sends music: enough
	// to ride out network hiccups, little enough that a pause is heard soon.
	musicLead = 500 * time.Millisecond
	// musicCommandTimeout bounds telling a satellite to play or stop.
	musicCommandTimeout = 5 * time.Second
)

// Variables for the tests:
var (
	// musicJoinWait bounds how long the receiver is held at the start of
	// the music until the satellite listens, so its opening isn't lost.
	musicJoinWait = 5 * time.Second
	// musicIdle is how long the receiver writes nothing before the music
	// counts as paused or stopped (librespot writes nothing while paused).
	musicIdle = 1500 * time.Millisecond
)

// speaker is a satellite as a Spotify Connect speaker. It outlives the
// satellite's connections: the receiver keeps running while the satellite
// reconnects, and music that's playing resumes on it.
type speaker struct {
	hub    *Hub
	name   string // the receiver's Spotify Connect name
	logger *slog.Logger
	// spawn runs a goroutine for the hub's lifetime (Run's context and
	// WaitGroup), so play and watch end with the hub.
	spawn func(func(ctx context.Context))
	// done is closed when the hub stops: a held write gives up.
	done <-chan struct{}

	// commands orders the media player commands: a new stream's play
	// waits until the previous stream's STOP has gone out.
	commands sync.Mutex

	mu        sync.Mutex
	session   *session // the satellite's connection; nil while disconnected
	stream    *stream  // the music playing; nil while idle
	waiting   bool     // the stream waits for its listener (musicJoinWait)
	lastWrite time.Time
	start     time.Time // the pacing clock's origin: the n-th byte since start is due at start + n/musicBytesPS
	sent      int64     // bytes written since start
}

// Write takes the receiver's PCM: it starts a stream when music starts,
// holding the receiver until the satellite listens (at most musicJoinWait,
// so the opening isn't lost), hands it to the stream's listener and paces
// the receiver to real time (it blocks while more than musicLead ahead).
// It expects one writer (the receiver) at a time; once the hub stops, it
// no longer blocks.
func (sp *speaker) Write(p []byte) (int, error) {
	sp.mu.Lock()
	if sp.stream == nil {
		st := newStream()
		sp.stream, sp.waiting = st, true
		sp.hub.media.addStream(st)
		sp.logger.Info("🎵 Music started on satellite")
		s := sp.session
		sp.spawn(func(ctx context.Context) { sp.play(ctx, s, st) })
		sp.spawn(func(ctx context.Context) { sp.watch(ctx, st) })
	}
	st, waiting := sp.stream, sp.waiting
	sp.mu.Unlock()
	if waiting {
		join := time.NewTimer(musicJoinWait)
		select {
		case <-st.joined:
		case <-join.C:
		case <-sp.done:
		}
		join.Stop()
	}

	now := time.Now()
	sp.mu.Lock()
	if sp.stream == st && sp.waiting {
		sp.waiting = false
		sp.start, sp.sent = now, 0
	}
	// In whole seconds and the rest, so it doesn't overflow in long sessions.
	due := sp.start.Add(time.Duration(sp.sent/musicBytesPS)*time.Second +
		time.Duration(sp.sent%musicBytesPS)*time.Second/musicBytesPS)
	if due.Before(now) { // behind (a stall, a short pause): the clock starts over
		sp.start, sp.sent, due = now, 0, now
	}
	sp.sent += int64(len(p))
	sp.lastWrite = now
	sp.mu.Unlock()

	st.broadcast(p)
	if wait := time.Until(due) - musicLead; wait > 0 {
		pace := time.NewTimer(wait)
		select {
		case <-pace.C:
		case <-sp.done:
		}
		pace.Stop()
	}
	return len(p), nil
}

// watch ends st once the receiver stops writing (not counting the wait
// for the satellite to listen): it stops the satellite's media player and
// closes the stream. It ends with the hub.
func (sp *speaker) watch(ctx context.Context, st *stream) {
	t := time.NewTicker(musicIdle / 4)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			st.close()
			sp.hub.media.removeStream(st)
			return
		case <-t.C:
		}
		switch over, idle := sp.idle(st); {
		case over:
			return
		case !idle:
			continue
		}
		// Idle: take the command order first (a play in flight may hold it
		// for seconds, so not under sp.mu, which playback needs), then
		// check again.
		sp.commands.Lock()
		sp.mu.Lock()
		if sp.stream != st || sp.waiting || time.Since(sp.lastWrite) < musicIdle {
			sp.mu.Unlock()
			sp.commands.Unlock()
			continue
		}
		sp.stream = nil
		s := sp.session
		sp.mu.Unlock()
		// A Write from now on starts a new stream, whose play waits for this
		// STOP (it takes sp.commands).
		sp.logger.Info("🎵 Music stopped on satellite")
		st.close()
		sp.hub.media.removeStream(st)
		sp.stop(ctx, s)
		sp.commands.Unlock()
		return
	}
}

// idle reports whether st is still the speaker's stream (over if not) and
// whether the receiver has stopped writing to it (not counting the hold).
func (sp *speaker) idle(st *stream) (over, idle bool) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if sp.stream != st {
		return true, false
	}
	return false, !sp.waiting && time.Since(sp.lastWrite) >= musicIdle
}

// attach makes s the speaker's connection; music already playing starts on
// it.
func (sp *speaker) attach(s *session) {
	sp.mu.Lock()
	sp.session = s
	st := sp.stream
	sp.mu.Unlock()
	if st != nil {
		sp.spawn(func(ctx context.Context) { sp.play(ctx, s, st) })
	}
}

// detach forgets s when its connection ends.
func (sp *speaker) detach(s *session) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if sp.session == s {
		sp.session = nil
	}
}

// play tells the satellite's media player to play st.
func (sp *speaker) play(ctx context.Context, s *session, st *stream) {
	if s == nil {
		return
	}
	sp.commands.Lock()
	defer sp.commands.Unlock()
	// It may have waited behind a STOP: play only the stream that's current
	// on the connection that's current (a stale play would switch the
	// satellite to an ended stream).
	sp.mu.Lock()
	current := sp.stream == st && sp.session == s
	sp.mu.Unlock()
	if !current {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, musicCommandTimeout)
	defer cancel()
	playing := esphomepb.MediaPlayerState_MEDIA_PLAYER_STATE_PLAYING
	err := s.command(ctx, &esphomepb.MediaPlayerCommandRequest{HasMediaUrl: true, MediaUrl: s.hub.media.streamURL(s.host, st.token)},
		func(p mediaPlayer) bool { return p.state == playing },
		func(p *mediaPlayer) { p.state = playing })
	if err != nil {
		sp.logger.Warn("Couldn't start the music on the satellite", slog.String("error", err.Error()))
	}
}

// stop tells the satellite's media player to stop; the caller holds
// sp.commands.
func (sp *speaker) stop(ctx context.Context, s *session) {
	if s == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, musicCommandTimeout)
	defer cancel()
	playing := esphomepb.MediaPlayerState_MEDIA_PLAYER_STATE_PLAYING
	idle := esphomepb.MediaPlayerState_MEDIA_PLAYER_STATE_IDLE
	err := s.command(ctx, &esphomepb.MediaPlayerCommandRequest{HasCommand: true, Command: esphomepb.MediaPlayerCommand_MEDIA_PLAYER_COMMAND_STOP},
		func(p mediaPlayer) bool { return p.state != playing },
		func(p *mediaPlayer) { p.state = idle })
	if err != nil {
		sp.logger.Debug("Couldn't stop the music on the satellite", slog.String("error", err.Error()))
	}
}

// stream is one stretch of music, from start to pause or stop, fanned out
// to the HTTP responses playing it (usually one, the satellite's).
type stream struct {
	token  string
	joined chan struct{} // closed when the first listener joins

	mu       sync.Mutex
	children map[chan []byte]struct{}
	closed   bool
	joinOnce sync.Once
}

// streamBuffer is how many writes a listener may fall behind before it
// misses some.
const streamBuffer = 256

func newStream() *stream {
	return &stream{token: newID(), joined: make(chan struct{}), children: make(map[chan []byte]struct{})}
}

// listen returns a channel of the stream's PCM from now on, closed when
// the stream ends; ok is false if it has ended already.
func (st *stream) listen() (ch chan []byte, ok bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return nil, false
	}
	ch = make(chan []byte, streamBuffer)
	st.children[ch] = struct{}{}
	st.joinOnce.Do(func() { close(st.joined) })
	return ch, true
}

func (st *stream) unlisten(ch chan []byte) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if _, ok := st.children[ch]; ok {
		delete(st.children, ch)
		close(ch)
	}
}

// broadcast hands p to every listener; one that's too far behind misses it.
func (st *stream) broadcast(p []byte) {
	b := append([]byte(nil), p...)
	st.mu.Lock()
	defer st.mu.Unlock()
	for ch := range st.children {
		select {
		case ch <- b:
		default:
		}
	}
}

func (st *stream) close() {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.closed = true
	for ch := range st.children {
		delete(st.children, ch)
		close(ch)
	}
}

// serve writes the stream to an HTTP response as a WAV of unknown length,
// until the stream ends or the client goes away.
func (st *stream) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodHead { // asks, doesn't listen
		st.mu.Lock()
		closed := st.closed
		st.mu.Unlock()
		if closed {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("Cache-Control", "no-store")
		return
	}
	ch, ok := st.listen()
	if !ok {
		http.NotFound(w, r)
		return
	}
	defer st.unlisten(ch)
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Cache-Control", "no-store")
	flusher, _ := w.(http.Flusher)
	if _, err := w.Write(streamingWAVHeader()); err != nil {
		return
	}
	if flusher != nil {
		flusher.Flush() // the response starts now, not with the first music
	}
	for {
		select {
		case <-r.Context().Done():
			return
		case p, ok := <-ch:
			if !ok {
				return
			}
			if _, err := w.Write(p); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

// streamingWAVHeader is a WAV header for 44.1 kHz stereo 16-bit PCM of
// unknown length: the sizes are all ones, which players read as "until the
// end of the stream".
func streamingWAVHeader() []byte {
	h := make([]byte, 44)
	copy(h[0:], "RIFF")
	binary.LittleEndian.PutUint32(h[4:], 0xFFFFFFFF)
	copy(h[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(h[16:], 16) // fmt chunk size
	binary.LittleEndian.PutUint16(h[20:], 1)  // PCM
	binary.LittleEndian.PutUint16(h[22:], musicChannels)
	binary.LittleEndian.PutUint32(h[24:], musicRate)
	binary.LittleEndian.PutUint32(h[28:], musicBytesPS)
	binary.LittleEndian.PutUint16(h[32:], musicChannels*2) // block align
	binary.LittleEndian.PutUint16(h[34:], 16)              // bits per sample
	copy(h[36:], "data")
	binary.LittleEndian.PutUint32(h[40:], 0xFFFFFFFF)
	return h
}

// Receiver runs a Spotify Connect receiver named name until ctx ends,
// writing what it plays (44.1 kHz stereo 16-bit PCM) to w: librespot.Run.
type Receiver func(ctx context.Context, name string, w io.Writer)

// SpotifyDevice is the Spotify Connect name of the satellite a request
// without one of its own is for (see Volume), "" if there's none: the
// music skill plays there.
func (h *Hub) SpotifyDevice() string {
	s, err := h.target()
	if err != nil {
		return ""
	}
	if sp := s.speakerOf(); sp != nil {
		return sp.name
	}
	return ""
}
