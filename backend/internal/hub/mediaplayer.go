package hub

import (
	"context"
	"math"
	"strings"
	"sync"
	"time"

	"gitlab.com/tozd/go/errors"

	"github.com/sundbassen/alfred/internal/assistant"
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
// and whether it's playing music), as the device reports it.
type mediaPlayer struct {
	key    uint32
	state  esphomepb.MediaPlayerState
	volume float32 // 0–1
	muted  bool
}

// entities tracks what a satellite told the hub about its entities: its
// media player (the first one it lists), once it has listed them and
// reported the player's state.
type entities struct {
	// muteZeroesVolume: the device mutes by turning the volume to 0 and
	// restores it on unmute (linux-voice-assistant). ESPHome keeps the
	// volume when muted (it mutes itself at volume 0, though).
	muteZeroesVolume bool

	mu     sync.Mutex
	player *mediaPlayer

	listed     chan struct{} // closed on ListEntitiesDoneResponse
	listedOnce sync.Once
	stated     chan struct{} // closed once the player's state is known
	statedOnce sync.Once
	reported   chan struct{} // closed and replaced on each state report, under mu
}

func newEntities(info *esphomepb.DeviceInfoResponse) *entities {
	return &entities{muteZeroesVolume: mutesByZeroingVolume(info),
		listed: make(chan struct{}), stated: make(chan struct{}), reported: make(chan struct{})}
}

// mutesByZeroingVolume reports a device that mutes by turning its volume to
// 0: linux-voice-assistant, by its device info.
func mutesByZeroingVolume(info *esphomepb.DeviceInfoResponse) bool {
	return info.GetModel() == "Linux Voice Assistant" || strings.HasSuffix(info.GetProjectName(), "Linux Voice Assistant")
}

// handle takes the entity messages the satellite sends, from the session's
// loop.
func (e *entities) handle(msg any) {
	switch m := msg.(type) {
	case *esphomepb.ListEntitiesMediaPlayerResponse:
		e.mu.Lock()
		if e.player == nil {
			e.player = &mediaPlayer{key: m.Key}
		}
		e.mu.Unlock()
	case *esphomepb.ListEntitiesDoneResponse:
		e.listedOnce.Do(func() { close(e.listed) })
	case *esphomepb.MediaPlayerStateResponse:
		e.mu.Lock()
		p := e.player
		if p != nil && p.key == m.Key {
			p.state, p.muted = m.State, m.Muted
			// Muted at 0 on a device that mutes by zeroing the volume: the
			// volume is still the one before, which unmuting restores.
			if !e.muteZeroesVolume || !m.Muted || m.Volume != 0 {
				p.volume = m.Volume
			}
			close(e.reported)
			e.reported = make(chan struct{})
		}
		e.mu.Unlock()
		if p != nil && p.key == m.Key {
			e.statedOnce.Do(func() { close(e.stated) })
		}
	}
}

// player returns a copy of the satellite's media player once its state is
// known, waiting for that at most playerWait per call (a newly connected
// satellite lists and reports it within moments). A satellite without one
// is an assistant.SpokenError (fault.ErrNotFound).
func (s *session) player(ctx context.Context) (mediaPlayer, error) {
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
			return mediaPlayer{}, &assistant.SpokenError{
				Text: "Sorry, this speaker has no volume I can change.",
				Err:  errors.WithMessage(fault.ErrNotFound, "the satellite has no media player"),
			}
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
// "what's the volume") sees it. A device that reports nothing in time is
// taken to have done it: apply applies the change to the hub's copy. One
// that reported something else (e.g. its dial turned meanwhile) is
// believed.
func (s *session) command(ctx context.Context, req *esphomepb.MediaPlayerCommandRequest,
	done func(mediaPlayer) bool, apply func(*mediaPlayer),
) error {
	p, err := s.player(ctx)
	if err != nil {
		return err
	}
	req.Key = p.key
	s.entities.mu.Lock()
	sent := s.entities.reported // closed once any report arrives after the command
	s.entities.mu.Unlock()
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
			select {
			case <-sent:
				s.logger.Debug("The satellite reported another state than the media player command asked for")
			default:
				s.logger.Debug("The satellite didn't report the media player command's result")
				s.entities.mu.Lock()
				apply(s.entities.player)
				s.entities.mu.Unlock()
			}
			return nil
		case <-s.done:
			return errors.WithMessage(fault.ErrServiceUnavailable, "the satellite disconnected")
		case <-ctx.Done():
			return errors.WithStack(ctx.Err())
		}
	}
}

// Volume, SetVolume and SetMute control the volume of a satellite's
// speaker: the one that last heard its wake word (with one satellite,
// that one). The hub is the volume skill's Mixer in cmd/hub. (Per-room
// targets through the request's context come with #64.)
func (h *Hub) Volume(ctx context.Context) (level float64, muted bool, err error) {
	s, err := h.target()
	if err != nil {
		return 0, false, err
	}
	p, err := s.player(ctx)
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
	// Volume 0 on a device that mutes by zeroing the volume: while muted it
	// reports "muted, 0" as before, so the hub's copy, already muted, counts
	// as done; afterwards the volume (the one it restores on unmute) is 0.
	zeroWhileMuted := s.entities.muteZeroesVolume && v < 0.001
	err = s.command(ctx, &esphomepb.MediaPlayerCommandRequest{HasVolume: true, Volume: v},
		func(p mediaPlayer) bool {
			return (zeroWhileMuted && p.muted) || math.Abs(float64(p.volume-v)) < 0.01
		},
		func(p *mediaPlayer) { p.volume = v })
	if err == nil && zeroWhileMuted {
		s.entities.mu.Lock()
		s.entities.player.volume = 0
		s.entities.mu.Unlock()
	}
	return err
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
// one that last heard its wake word, or the only one connected.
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
