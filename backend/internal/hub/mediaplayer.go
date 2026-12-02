package hub

import (
	"context"
	"math"
	"sync"
	"time"

	"gitlab.com/tozd/go/errors"

	"github.com/sundbassen/alfred/internal/esphome/esphomepb"
	"github.com/sundbassen/alfred/internal/platform/fault"
)

const (
	// playerWait bounds how long a request waits for a newly connected
	// satellite to list its entities and report its media player's state.
	playerWait = 3 * time.Second
	// commandWait bounds how long a media player command waits for the
	// device to report the state it asked for.
	commandWait = time.Second
)

// mediaPlayer is a satellite's media player entity (its speaker: volume,
// mute, and later music), as the device reports it.
type mediaPlayer struct {
	key     uint32
	formats []*esphomepb.MediaPlayerSupportedFormat
	state   esphomepb.MediaPlayerState
	volume  float32 // 0–1
	muted   bool
}

// entities tracks what a satellite told the hub about its entities: its
// media player (the first one it lists), once it has listed them and
// reported the player's state.
type entities struct {
	mu     sync.Mutex
	player *mediaPlayer

	listed     chan struct{} // closed on ListEntitiesDoneResponse
	listedOnce sync.Once
	stated     chan struct{} // closed once the player's state is known
	statedOnce sync.Once
	reported   chan struct{} // closed and replaced on each state report, under mu
}

func newEntities() *entities {
	return &entities{listed: make(chan struct{}), stated: make(chan struct{}), reported: make(chan struct{})}
}

// handle takes the entity messages the satellite sends, from the session's
// loop.
func (e *entities) handle(msg any) {
	switch m := msg.(type) {
	case *esphomepb.ListEntitiesMediaPlayerResponse:
		e.mu.Lock()
		if e.player == nil {
			e.player = &mediaPlayer{key: m.Key, formats: m.SupportedFormats}
		}
		e.mu.Unlock()
	case *esphomepb.ListEntitiesDoneResponse:
		e.listedOnce.Do(func() { close(e.listed) })
	case *esphomepb.MediaPlayerStateResponse:
		e.mu.Lock()
		p := e.player
		if p != nil && p.key == m.Key {
			p.state, p.volume, p.muted = m.State, m.Volume, m.Muted
			close(e.reported)
			e.reported = make(chan struct{})
		}
		e.mu.Unlock()
		if p != nil && p.key == m.Key {
			e.statedOnce.Do(func() { close(e.stated) })
		}
	}
}

// mediaPlayer returns a copy of the satellite's media player once its
// state is known, waiting for that at most playerWait after connecting.
// It's fault.ErrNotFound for a satellite without one.
func (s *session) mediaPlayer(ctx context.Context) (mediaPlayer, error) {
	wait := time.NewTimer(playerWait)
	defer wait.Stop()
	for _, ready := range []chan struct{}{s.entities.listed, s.entities.stated} {
		select {
		case <-ready:
		case <-s.done:
			return mediaPlayer{}, errors.WithMessage(fault.ErrServiceUnavailable, "the satellite disconnected")
		case <-ctx.Done():
			return mediaPlayer{}, errors.WithStack(ctx.Err())
		case <-wait.C:
			return mediaPlayer{}, errors.WithMessage(fault.ErrTimeout, "the satellite didn't report its media player")
		}
		s.entities.mu.Lock()
		p := s.entities.player
		s.entities.mu.Unlock()
		if p == nil {
			return mediaPlayer{}, errors.WithMessage(fault.ErrNotFound, "the satellite has no media player")
		}
	}
	s.entities.mu.Lock()
	defer s.entities.mu.Unlock()
	return *s.entities.player, nil
}

// command sends a media player command and waits until the device reports
// the state it asked for (done reports whether a state shows it), at most
// commandWait. Reports come in order, so once command returns, no older
// one overwrites the change, and a request right after (louder, then
// "what's the volume") sees it. A device that doesn't report it in time
// is taken to have done it: apply applies the change to the hub's copy.
func (s *session) command(ctx context.Context, req *esphomepb.MediaPlayerCommandRequest,
	done func(mediaPlayer) bool, apply func(*mediaPlayer),
) error {
	p, err := s.mediaPlayer(ctx)
	if err != nil {
		return err
	}
	req.Key = p.key
	if err := s.conn.Send(req); err != nil {
		return err
	}
	wait := time.NewTimer(commandWait)
	defer wait.Stop()
	for {
		s.entities.mu.Lock()
		p, reported := *s.entities.player, s.entities.reported
		s.entities.mu.Unlock()
		if done(p) {
			return nil
		}
		select {
		case <-reported:
		case <-wait.C:
			s.logger.Debug("The satellite didn't report the media player command's result")
			s.entities.mu.Lock()
			apply(s.entities.player)
			s.entities.mu.Unlock()
			return nil
		case <-s.done:
			return errors.WithMessage(fault.ErrServiceUnavailable, "the satellite disconnected")
		case <-ctx.Done():
			return errors.WithStack(ctx.Err())
		}
	}
}

// Volume, SetVolume and SetMute control the volume of a satellite's
// speaker: the one that heard the latest command (with one satellite,
// that one). The hub is the volume skill's Mixer in cmd/hub. (Per-room
// targets through the request's context come with #64.)
func (h *Hub) Volume(ctx context.Context) (level float64, muted bool, err error) {
	s, err := h.target()
	if err != nil {
		return 0, false, err
	}
	p, err := s.mediaPlayer(ctx)
	if err != nil {
		return 0, false, err
	}
	return float64(p.volume), p.muted, nil
}

// SetVolume sets the volume, a level from 0 to 1.
func (h *Hub) SetVolume(ctx context.Context, level float64) error {
	s, err := h.target()
	if err != nil {
		return err
	}
	v := float32(min(max(level, 0), 1))
	return s.command(ctx, &esphomepb.MediaPlayerCommandRequest{HasVolume: true, Volume: v},
		func(p mediaPlayer) bool { return math.Abs(float64(p.volume-v)) < 0.01 },
		func(p *mediaPlayer) { p.volume = v })
}

// SetMute mutes or unmutes the speaker.
func (h *Hub) SetMute(ctx context.Context, muted bool) error {
	s, err := h.target()
	if err != nil {
		return err
	}
	cmd := esphomepb.MediaPlayerCommand_MEDIA_PLAYER_COMMAND_UNMUTE
	if muted {
		cmd = esphomepb.MediaPlayerCommand_MEDIA_PLAYER_COMMAND_MUTE
	}
	return s.command(ctx, &esphomepb.MediaPlayerCommandRequest{HasCommand: true, Command: cmd},
		func(p mediaPlayer) bool { return p.muted == muted },
		func(p *mediaPlayer) { p.muted = muted })
}

// target is the satellite a request without one of its own is for: the
// one that heard the latest command, or the only one connected.
func (h *Hub) target() (*session, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lastHeard != nil {
		return h.lastHeard, nil
	}
	switch len(h.sessions) {
	case 0:
		return nil, errors.WithMessage(fault.ErrServiceUnavailable, "no satellite connected")
	case 1:
		for s := range h.sessions {
			return s, nil
		}
	}
	return nil, errors.WithMessage(fault.ErrServiceUnavailable, "no satellite has heard a command yet")
}
