// Package hub is Alfred's hub side of satellites (#54): it connects to each
// satellite over ESPHome's native API (internal/esphome), runs the voice
// pipeline for what they hear (endpointing, speech-to-text, the assistant,
// text-to-speech), and serves the replies' audio for them to play. It also
// announces on them (ringing timers), controls their speakers (volume) and
// plays music on them (a Spotify Connect receiver each, see music.go).
package hub

import (
	"context"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"

	"gitlab.com/tozd/go/errors"

	"github.com/sundbassen/alfred/internal/app"
	"github.com/sundbassen/alfred/internal/esphome"
	"github.com/sundbassen/alfred/internal/esphome/esphomepb"
	"github.com/sundbassen/alfred/internal/platform/fault"
	"github.com/sundbassen/alfred/internal/voice"
	"github.com/sundbassen/alfred/internal/voice/sound"
	"github.com/sundbassen/alfred/internal/voice/tts"
)

// Config configures the hub.
type Config struct {
	// Satellites are the devices to connect to.
	Satellites []esphome.Config
	// Discover, if set, finds satellites on the network until ctx ends
	// (e.g. esphome.Browse). The hub connects to each device it reports, and
	// again when the device's address changes.
	Discover func(ctx context.Context, found func(esphome.Service))
	// Key returns a discovered device's API encryption key, "" for none.
	// An encrypted device without one is left out. nil: no keys.
	Key func(esphome.Service) string
	// Receiver, if set, makes each satellite a Spotify Connect speaker
	// (see music.go): the hub runs one receiver per satellite, named
	// "Alfred <the satellite's friendly name>", and streams what it plays
	// to the satellite's media player.
	Receiver Receiver
	// MediaAddr is where the hub serves reply audio and music streams
	// (default ":7301"). It must listen on the address satellites reach the
	// hub at: their URLs use the hub's address on each satellite
	// connection with this port.
	MediaAddr string
	// Synthesizer speaks replies and announcements as WAV.
	Synthesizer tts.Synthesizer
	// NewSilenceDetector makes the silence detector each satellite's
	// endpointing uses (they keep state, so one per satellite).
	NewSilenceDetector func() (voice.SilenceDetector, error)
	Logger             *slog.Logger
}

// Hub runs the satellites' voice pipelines.
type Hub struct {
	cfg    Config
	media  *media
	chime  string // media id of the chime
	logger *slog.Logger

	mu       sync.Mutex
	sessions map[*session]struct{}
	macs     map[string]bool // MAC addresses of the connected satellites
	// lastHeard is the connected satellite that last heard its wake word.
	lastHeard *session
	speakers  map[string]*speaker // by MAC (name without one), for good
}

// New starts listening for media requests (Run serves them). Announce on
// the returned hub (it implements clock.Announcer), change the volume with
// it (volume.Mixer), and name the Spotify device to play on
// (SpotifyDevice), once Run is running.
func New(cfg Config) (*Hub, error) {
	if cfg.MediaAddr == "" {
		cfg.MediaAddr = ":7301"
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	cfg.Satellites = slices.Clone(cfg.Satellites)
	for i := range cfg.Satellites {
		if cfg.Satellites[i].ClientInfo == "" {
			cfg.Satellites[i].ClientInfo = clientInfo
		}
	}
	m, err := newMedia(cfg.MediaAddr)
	if err != nil {
		return nil, err
	}
	h := &Hub{cfg: cfg, media: m, logger: cfg.Logger, sessions: make(map[*session]struct{}), macs: make(map[string]bool),
		speakers: make(map[string]*speaker)}
	h.chime = m.put(sound.Chime(), true)
	return h, nil
}

// pipeline is what answers the satellites: shared by all of them.
type pipeline struct {
	assistant   *app.Assistant
	transcriber voice.Transcriber
	// receive runs Config.Receiver for the hub's lifetime, nil without one.
	receive func(name string, w io.Writer)
	// spawn runs a goroutine for the hub's lifetime (Run's context and
	// WaitGroup).
	spawn func(func(ctx context.Context))
	// done is closed when the hub stops.
	done <-chan struct{}
}

// link is one satellite kept connected by esphome.Keep.
type link struct {
	address string
	stop    context.CancelFunc
	done    chan struct{}
}

// Run connects to every satellite, the configured ones and those Discover
// finds (reconnecting as needed), and runs their pipelines with assistant
// answering and transcriber (shared; the hub transcribes one command at a
// time) until ctx ends.
func (h *Hub) Run(ctx context.Context, assistant *app.Assistant, transcriber voice.Transcriber) error {
	p := pipeline{assistant: assistant, transcriber: &lockedTranscriber{t: transcriber}}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- h.media.serve() }()

	var wg sync.WaitGroup
	p.spawn = func(fn func(ctx context.Context)) { wg.Go(func() { fn(ctx) }) }
	p.done = ctx.Done()
	if h.cfg.Receiver != nil {
		p.receive = func(name string, w io.Writer) {
			wg.Go(func() { h.cfg.Receiver(ctx, name, w) })
		}
	}
	// keep keeps a satellite connected, once after (if set) is closed. Its
	// link's done closes only once after has too, so done means "this link
	// and every one before it have let go".
	keep := func(cfg esphome.Config, after <-chan struct{}) *link {
		ctx, stop := context.WithCancel(ctx)
		l := &link{address: cfg.Address, stop: stop, done: make(chan struct{})}
		wg.Go(func() {
			defer close(l.done)
			if after != nil {
				select {
				case <-after:
				case <-ctx.Done():
					<-after // after's link was stopped before this one was made: it ends soon
					return
				}
			}
			esphome.Keep(ctx, cfg, h.logger, func(ctx context.Context, c *esphome.Conn) error {
				return h.serve(ctx, c, p, stop)
			})
		})
		return l
	}
	for _, sat := range h.cfg.Satellites {
		keep(sat, nil)
	}
	if h.cfg.Discover != nil {
		found := make(chan esphome.Service)
		wg.Go(func() {
			h.cfg.Discover(ctx, func(s esphome.Service) {
				select {
				case found <- s:
				case <-ctx.Done():
				}
			})
		})
		wg.Go(func() { h.discovered(ctx, found, keep) })
	}
	h.logger.Info("Hub running", slog.Int("satellites", len(h.cfg.Satellites)),
		slog.Bool("discovery", h.cfg.Discover != nil), slog.String("media", h.media.ln.Addr().String()))

	var err error
	select {
	case <-ctx.Done():
	case err = <-errc: // the media server failed
	}
	cancel() // Keep closes the connections, so the sessions end
	_ = h.media.close()
	wg.Wait()
	return err
}

// discovered connects to each device Discover finds: when it's first seen,
// and again at its new address when that changes. A device left alone
// (not a voice satellite, already connected, a configuration error) stays
// alone until its address changes. (Known gap: a satellite left alone as
// already connected stays alone when that other connection then fails,
// e.g. one configured in ALFRED_SATELLITES that moved; a proper way for
// the hub and satellites to find each other is #65.)
func (h *Hub) discovered(ctx context.Context, found <-chan esphome.Service, keep func(esphome.Config, <-chan struct{}) *link) {
	links := make(map[string]*link)           // by MAC, or name without one
	letGo := make(map[string]<-chan struct{}) // links stopped without a successor yet: their done
	skipped := make(map[string]string)        // devices without a key: id → address
	for {
		var s esphome.Service
		select {
		case <-ctx.Done():
			return
		case s = <-found:
		}
		id := s.MAC
		if id == "" {
			id = s.Name
		}
		l := links[id]
		if l != nil && s.Has(l.address) {
			continue
		}
		var key string
		if h.cfg.Key != nil {
			key = h.cfg.Key(s)
		}
		if s.Encrypted && key == "" {
			if l != nil { // moved, and now it can't be connected to
				l.stop()
				delete(links, id)
				letGo[id] = l.done
			}
			if !s.Has(skipped[id]) {
				skipped[id] = s.Address
				// It may be a smart plug: the hub can't tell before
				// connecting.
				h.logger.Info("ESPHome device left out: it uses an API encryption key and none is configured (add it to the satellite keys if it's a satellite)",
					slog.String("name", s.Name), slog.String("address", s.Address))
			}
			continue
		}
		delete(skipped, id)
		after := letGo[id]
		delete(letGo, id)
		if l != nil {
			// Moved: the new link waits for the old one (and its MAC) to
			// let go, without holding up this loop.
			l.stop()
			after = l.done
		}
		h.logger.Info("Found ESPHome device", slog.String("name", s.Name), slog.String("address", s.Address))
		links[id] = keep(esphome.Config{Address: s.Address, Key: key, ClientInfo: clientInfo}, after)
	}
}

// clientInfo is how the hub introduces itself to satellites.
const clientInfo = "Alfred hub"

// serve runs one satellite connection until it fails. A device that isn't
// a voice satellite, or one already connected at another address, is left
// alone: serve calls leave, which ends its esphome.Keep.
func (h *Hub) serve(ctx context.Context, c *esphome.Conn, p pipeline, leave func()) error {
	logger := h.logger.With(slog.String("satellite", c.Name))
	if c.Info.GetVoiceAssistantFeatureFlags() == 0 {
		logger.Info("Not a voice satellite (no voice assistant), leaving it alone")
		leave()
		return nil
	}
	mac := esphome.NormalizeMAC(c.Info.GetMacAddress())
	if !h.claim(mac) {
		logger.Info("Already connected to this satellite at another address, leaving this one")
		leave()
		return nil
	}
	defer h.release(mac)

	detector, err := h.cfg.NewSilenceDetector()
	if err != nil {
		return err
	}
	host := "127.0.0.1"
	if addr, ok := c.LocalAddr().(*net.TCPAddr); ok {
		host = addr.IP.String()
	}
	s := &session{
		hub: h, conn: c, host: host, assistant: p.assistant, transcriber: p.transcriber, detector: detector,
		logger: logger, entities: newEntities(c.Info), announced: make(chan bool, 1), done: make(chan struct{}),
	}

	// Connected before subscribing: once the satellite sees the
	// subscription, announcements reach it.
	h.mu.Lock()
	h.sessions[s] = struct{}{}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.sessions, s)
		if h.lastHeard == s {
			h.lastHeard = nil
		}
		h.mu.Unlock()
		close(s.done)
		s.leaveSpeaker()
		s.stopRun()
	}()
	if err := c.Send(&esphomepb.SubscribeVoiceAssistantRequest{
		Subscribe: true,
		Flags:     uint32(esphomepb.VoiceAssistantSubscribeFlag_VOICE_ASSISTANT_SUBSCRIBE_API_AUDIO),
	}); err != nil {
		return err
	}
	// Its entities and their states, for its media player (volume).
	if err := c.Send(&esphomepb.ListEntitiesRequest{}); err != nil {
		return err
	}
	if err := c.Send(&esphomepb.SubscribeStatesRequest{}); err != nil {
		return err
	}
	if p.receive != nil {
		// A Spotify Connect speaker once it has a media player to play on.
		p.spawn(func(context.Context) {
			for {
				_, err := s.player(ctx)
				switch {
				case err == nil:
					s.becomeSpeaker(h.speaker(c, mac, p, logger))
					return
				case errors.Is(err, fault.ErrTimeout): // slow to report it: keep waiting
					logger.Debug("Satellite hasn't reported its media player yet")
					continue
				case errors.Is(err, fault.ErrNotFound):
					logger.Info("No music on this satellite: it has no media player")
				default:
					logger.Debug("No music on this satellite", slog.String("error", err.Error()))
				}
				return
			}
		})
	}
	return s.loop(ctx)
}

// speaker returns the satellite's Spotify Connect speaker, starting its
// receiver the first time the satellite connects.
func (h *Hub) speaker(c *esphome.Conn, mac string, p pipeline, logger *slog.Logger) *speaker {
	id := mac
	if id == "" {
		id = c.Name
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if sp := h.speakers[id]; sp != nil {
		return sp
	}
	name := c.Info.GetFriendlyName()
	if name == "" {
		name = c.Name
	}
	name = "Alfred " + name
	for _, other := range h.speakers {
		if strings.EqualFold(other.name, name) { // two satellites of the same name
			name += " " + id[max(0, len(id)-4):]
			break
		}
	}
	sp := &speaker{hub: h, name: name, spawn: p.spawn, done: p.done, logger: logger.With(slog.String("spotify_device", name))}
	h.speakers[id] = sp
	p.receive(sp.name, sp)
	sp.logger.Info("Satellite is a Spotify Connect speaker")
	return sp
}

// heard makes s the satellite requests without one of their own go to.
func (h *Hub) heard(s *session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.sessions[s]; ok {
		h.lastHeard = s
	}
}

// claim marks a satellite's MAC address connected; false if it already
// is. An unknown (empty) MAC is never a duplicate.
func (h *Hub) claim(mac string) bool {
	if mac == "" {
		return true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.macs[mac] {
		return false
	}
	h.macs[mac] = true
	return true
}

func (h *Hub) release(mac string) {
	if mac == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.macs, mac)
}

func (h *Hub) connected() []*session {
	h.mu.Lock()
	defer h.mu.Unlock()
	sessions := make([]*session, 0, len(h.sessions))
	for s := range h.sessions {
		sessions = append(sessions, s)
	}
	return sessions
}

// lockedTranscriber transcribes one command at a time (whisper on the
// hub's CPU or GPU is the bottleneck anyway).
type lockedTranscriber struct {
	mu sync.Mutex
	t  voice.Transcriber
}

func (l *lockedTranscriber) Transcribe(ctx context.Context, pcm []byte) (voice.Transcript, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	t, err := l.t.Transcribe(ctx, pcm)
	return t, errors.WithStack(err)
}
