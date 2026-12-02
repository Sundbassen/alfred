// Package esphometest is a fake ESPHome device for tests: it listens on a
// local port, answers hello and device info like a real device, has a
// media player (listing it, reporting its state, following its commands),
// and hands every message but hello, device info and pings to the test.
package esphometest

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/sundbassen/alfred/internal/esphome"
	"github.com/sundbassen/alfred/internal/esphome/esphomepb"
)

// Device is a fake ESPHome device.
type Device struct {
	Name string
	Key  string // empty: plaintext
	MAC  string
	// NotVoice leaves the voice assistant out of its device info, like a
	// smart plug.
	NotVoice bool
	// NoMediaPlayer leaves the media player out of its entities.
	NoMediaPlayer bool
	// MuteZeroesVolume makes it linux-voice-assistant (by its device info),
	// muting like it: the volume goes to 0 and comes back on unmute.
	// Otherwise it's ESPHome, which keeps the volume when muted, but mutes
	// itself at volume 0 and unmutes at any other.
	MuteZeroesVolume bool

	ln       net.Listener
	mu       sync.Mutex
	received chan proto.Message
	conns    chan *esphome.Conn
	current  *esphome.Conn
	muted    atomic.Bool
	player   Player  // the media player's state, under mu
	previous float32 // the volume before a MuteZeroesVolume mute, under mu
}

// MediaPlayerKey is the key of a device's media player entity.
const MediaPlayerKey = 42

// Player is the state of a device's media player.
type Player struct {
	State  esphomepb.MediaPlayerState
	Volume float32
	Muted  bool
	URL    string // the media URL it was last told to play
}

// Player returns the media player's state.
func (d *Device) Player() Player {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.player
}

// SetVolume changes the volume as if someone turned the device's dial,
// reporting it to the client.
func (d *Device) SetVolume(v float32) error {
	d.mu.Lock()
	d.player.Volume = v
	d.mu.Unlock()
	return d.Send(d.playerState())
}

func (d *Device) playerState() *esphomepb.MediaPlayerStateResponse {
	d.mu.Lock()
	defer d.mu.Unlock()
	return &esphomepb.MediaPlayerStateResponse{Key: MediaPlayerKey, State: d.player.State, Volume: d.player.Volume, Muted: d.player.Muted}
}

// mediaCommand applies a media player command like a device: it changes the
// state and reports it.
func (d *Device) mediaCommand(c *esphome.Conn, m *esphomepb.MediaPlayerCommandRequest) {
	if d.NoMediaPlayer || m.Key != MediaPlayerKey {
		return
	}
	d.mu.Lock()
	p := &d.player
	if m.HasVolume {
		p.Volume, d.previous = m.Volume, m.Volume
		if !d.MuteZeroesVolume {
			p.Muted = m.Volume < 0.001 // ESPHome's speaker media player
		}
	}
	if m.HasMediaUrl {
		p.URL, p.State = m.MediaUrl, esphomepb.MediaPlayerState_MEDIA_PLAYER_STATE_PLAYING
	}
	if m.HasCommand {
		switch m.Command {
		case esphomepb.MediaPlayerCommand_MEDIA_PLAYER_COMMAND_MUTE:
			if d.MuteZeroesVolume && !p.Muted {
				d.previous, p.Volume = p.Volume, 0
			}
			p.Muted = true
		case esphomepb.MediaPlayerCommand_MEDIA_PLAYER_COMMAND_UNMUTE:
			if d.MuteZeroesVolume && p.Muted {
				p.Volume = d.previous
			}
			p.Muted = false
		case esphomepb.MediaPlayerCommand_MEDIA_PLAYER_COMMAND_STOP:
			p.State = esphomepb.MediaPlayerState_MEDIA_PLAYER_STATE_IDLE
		case esphomepb.MediaPlayerCommand_MEDIA_PLAYER_COMMAND_PAUSE:
			p.State = esphomepb.MediaPlayerState_MEDIA_PLAYER_STATE_PAUSED
		case esphomepb.MediaPlayerCommand_MEDIA_PLAYER_COMMAND_PLAY:
			p.State = esphomepb.MediaPlayerState_MEDIA_PLAYER_STATE_PLAYING
		}
	}
	d.mu.Unlock()
	_ = c.Send(d.playerState())
}

// Mute makes the device go quiet without closing anything, as if it
// dropped off Wi-Fi: what it sends (ping replies included) is lost.
func (d *Device) Mute() { d.muted.Store(true) }

// mutable drops writes while the device is muted.
type mutable struct {
	net.Conn
	muted *atomic.Bool
}

func (m mutable) Write(b []byte) (int, error) {
	if m.muted.Load() {
		return len(b), nil
	}
	return m.Conn.Write(b)
}

// DefaultMAC is a device's MAC address unless Options.MAC sets one.
const DefaultMAC = "02:00:00:00:00:01"

// Options configures a fake device.
type Options struct {
	Name     string
	Key      string // empty: plaintext
	MAC      string // empty: DefaultMAC
	NotVoice bool   // no voice assistant in its device info
	// NoMediaPlayer leaves the media player out of its entities.
	NoMediaPlayer bool
	// MuteZeroesVolume makes it linux-voice-assistant (by its device info),
	// muting like it: the volume goes to 0 and comes back on unmute.
	// Otherwise it's ESPHome, which keeps the volume when muted, but mutes
	// itself at volume 0 and unmutes at any other.
	MuteZeroesVolume bool
}

// Start listens on a free local port. The device is closed when the test
// ends.
func Start(t testing.TB, name, key string) *Device {
	t.Helper()
	return StartWith(t, Options{Name: name, Key: key})
}

// StartWith starts a device configured by opts.
func StartWith(t testing.TB, opts Options) *Device {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if opts.MAC == "" {
		opts.MAC = DefaultMAC
	}
	d := &Device{Name: opts.Name, Key: opts.Key, MAC: opts.MAC, NotVoice: opts.NotVoice, NoMediaPlayer: opts.NoMediaPlayer,
		MuteZeroesVolume: opts.MuteZeroesVolume,
		ln:               ln, received: make(chan proto.Message, 256), conns: make(chan *esphome.Conn, 4),
		player: Player{State: esphomepb.MediaPlayerState_MEDIA_PLAYER_STATE_IDLE, Volume: 0.5}}
	go d.serve()
	t.Cleanup(func() { ln.Close() })
	return d
}

// Addr is the address to dial.
func (d *Device) Addr() string { return d.ln.Addr().String() }

// Received delivers every message the client sent besides hello, device
// info and pings.
func (d *Device) Received() <-chan proto.Message { return d.received }

// Connected delivers each connection once the client finished hello and
// device info.
func (d *Device) Connected() <-chan *esphome.Conn { return d.conns }

// Send sends a message to the connected client, as the device.
func (d *Device) Send(msg proto.Message) error {
	d.mu.Lock()
	c := d.current
	d.mu.Unlock()
	if c == nil {
		return net.ErrClosed
	}
	return c.Send(msg)
}

// Drop closes the current connection politely (a DisconnectRequest), as a
// device shutting down does.
func (d *Device) Drop() {
	d.mu.Lock()
	c := d.current
	d.mu.Unlock()
	if c != nil {
		c.Close()
	}
}

func (d *Device) serve() {
	for {
		nc, err := d.ln.Accept()
		if err != nil {
			return
		}
		go d.handle(nc)
	}
}

func (d *Device) handle(nc net.Conn) {
	c, err := esphome.Accept(mutable{Conn: nc, muted: &d.muted}, esphome.AcceptConfig{Key: d.Key, Name: d.Name, MAC: d.MAC})
	if err != nil {
		nc.Close()
		return
	}
	defer c.Close()
	for {
		msg, err := c.Recv()
		if err != nil {
			return
		}
		switch m := msg.(type) {
		case *esphomepb.HelloRequest:
			_ = c.Send(&esphomepb.HelloResponse{ApiVersionMajor: 1, ApiVersionMinor: m.ApiVersionMinor, ServerInfo: "fake", Name: d.Name})
		case *esphomepb.DeviceInfoRequest:
			// Current before replying: the client may Send right after Dial.
			d.mu.Lock()
			d.current = c
			d.mu.Unlock()
			var voice uint32 = 0b111
			if d.NotVoice {
				voice = 0
			}
			info := &esphomepb.DeviceInfoResponse{Name: d.Name, FriendlyName: d.Name, MacAddress: d.MAC,
				EsphomeVersion: "fake", VoiceAssistantFeatureFlags: voice}
			if d.MuteZeroesVolume {
				info.Model, info.ProjectName = "Linux Voice Assistant", "Open Home Foundation.Linux Voice Assistant"
			}
			_ = c.Send(info)
			select {
			case d.conns <- c:
			default: // nobody is watching Connected; don't stall the device
			}
		case *esphomepb.ListEntitiesRequest:
			if !d.NoMediaPlayer {
				_ = c.Send(&esphomepb.ListEntitiesMediaPlayerResponse{ObjectId: "speaker", Key: MediaPlayerKey, Name: "Speaker", SupportsPause: true})
			}
			_ = c.Send(&esphomepb.ListEntitiesDoneResponse{})
			d.received <- msg
		case *esphomepb.SubscribeStatesRequest:
			if !d.NoMediaPlayer {
				_ = c.Send(d.playerState())
			}
			d.received <- msg
		case *esphomepb.MediaPlayerCommandRequest:
			d.mediaCommand(c, m)
			d.received <- msg
		default:
			d.received <- msg
		}
	}
}
