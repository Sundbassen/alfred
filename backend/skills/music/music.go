// Package music is the music skill: play, pause, resume, skip, a mix of
// artists, what's playing, shuffle, and a sleep timer. It defines the
// Player interface it needs; providers (e.g. Spotify) implement it in
// music/musicservice and are passed to Register by cmd/internal/wiring.
// Register returns the skill, whose Stop the stop skill uses.
package music

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"gitlab.com/tozd/go/errors"

	"github.com/sundbassen/alfred/internal/assistant"
	"github.com/sundbassen/alfred/internal/assistant/match"
	"github.com/sundbassen/alfred/internal/platform/fault"
	"github.com/sundbassen/alfred/internal/spoken"
)

// Play is "play daft punk": search for something and play it.
type Play struct {
	Query string `slot:"query"`
}

func (Play) IntentName() string { return "music_play" }

// Mix is "play a radio with daft punk and justice": a shuffled mix of the
// named artists only (Spotify offers no recommendations to new apps).
type Mix struct {
	Artists string `slot:"artists"`
}

func (Mix) IntentName() string { return "music_mix" }

// Pause stops playback.
type Pause struct{}

func (Pause) IntentName() string { return "music_pause" }

// Resume continues playback.
type Resume struct{}

func (Resume) IntentName() string { return "music_resume" }

// Next skips to the next track.
type Next struct{}

func (Next) IntentName() string { return "music_next" }

// Previous goes back to the previous track.
type Previous struct{}

func (Previous) IntentName() string { return "music_previous" }

// NowPlaying is "what's playing".
type NowPlaying struct{}

func (NowPlaying) IntentName() string { return "music_now" }

// Shuffle is "shuffle" / "shuffle on".
type Shuffle struct{}

func (Shuffle) IntentName() string { return "music_shuffle" }

// NoShuffle is "shuffle off".
type NoShuffle struct{}

func (NoShuffle) IntentName() string { return "music_no_shuffle" }

// Sleep is "stop the music in 30 minutes": a sleep timer.
type Sleep struct {
	When string `slot:"when"`
}

func (Sleep) IntentName() string { return "music_sleep" }

// CancelSleep is "cancel the sleep timer".
type CancelSleep struct{}

func (CancelSleep) IntentName() string { return "music_sleep_cancel" }

// Target says where to play. The zero value means this speaker. Later,
// with several Alfred speakers in a home, Speaker names another one
// ("kitchen"), resolved through the home registry.
type Target struct {
	Speaker string
}

// Item is what started playing.
type Item struct {
	Title  string
	Artist string // empty for e.g. a playlist
}

// Player is what the music skill needs from a provider. Errors are fault
// categories; fault.ErrNotFound from Play or PlayMix means the query or an
// artist was not found.
type Player interface {
	// Play searches for query and starts the best match.
	Play(ctx context.Context, t Target, query string) (Item, error)
	// PlayMix plays a shuffled mix of the artists' tracks and returns the
	// artist names as the provider resolved them.
	PlayMix(ctx context.Context, t Target, artists []string) ([]string, error)
	Pause(ctx context.Context, t Target) error
	Resume(ctx context.Context, t Target) error
	Next(ctx context.Context, t Target) error
	Previous(ctx context.Context, t Target) error
	// NowPlaying returns what is playing; fault.ErrNotFound if nothing.
	NowPlaying(ctx context.Context, t Target) (Item, error)
	SetShuffle(ctx context.Context, t Target, on bool) error
}

// maxMixArtists bounds a mix; more names are likely a misrecognition.
const maxMixArtists = 5

// Register adds the music intents to r, played by p. logger reports what
// happens in the background (the sleep timer). It returns the skill, whose
// Stop the stop skill uses.
func Register(r *assistant.Router, p Player, logger *slog.Logger) *Music {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	m := &Music{player: p, logger: logger, now: time.Now}

	assistant.Handle(r, assistant.Spec{
		Description: "Search for music and play it",
		Help:        "play music on Spotify",
		Phrases:     []string{"play {query}", "put on {query}", "play some {query}"},
	}, m.play)
	assistant.Handle(r, assistant.Spec{
		Description: "Play a shuffled mix of the named artists",
		Phrases: []string{
			"play a radio with {artists}", "play a radio of {artists}",
			"play a mix of {artists}", "play a mix with {artists}", "radio with {artists}",
		},
	}, m.mix)
	assistant.Handle(r, assistant.Spec{
		Description: "Pause the music",
		// Bare "stop" is the stop skill's: it stops a ringing timer first.
		Phrases: []string{"pause", "pause the music", "stop the music"},
	}, m.pause)
	assistant.Handle(r, assistant.Spec{
		Description: "Resume the music",
		Phrases:     []string{"play", "resume", "resume the music", "continue the music", "unpause"},
	}, m.resume)
	assistant.Handle(r, assistant.Spec{
		Description: "Skip to the next track",
		Phrases:     []string{"next", "next song", "next track", "skip", "skip this song"},
	}, m.next)
	assistant.Handle(r, assistant.Spec{
		Description: "Go back to the previous track",
		Phrases:     []string{"previous", "previous song", "previous track", "go back", "last song"},
	}, m.previous)
	assistant.Handle(r, assistant.Spec{
		Description: "Say which song is playing",
		Phrases:     []string{"what is playing", "what song is this", "what is this song", "who is this", "what am i listening to"},
	}, m.nowPlaying)
	assistant.Handle(r, assistant.Spec{
		Description: "Turn shuffle on",
		Phrases:     []string{"shuffle", "shuffle on", "turn on shuffle", "shuffle the music"},
	}, m.shuffle)
	assistant.Handle(r, assistant.Spec{
		Description: "Turn shuffle off",
		Phrases:     []string{"shuffle off", "turn off shuffle", "stop shuffling"},
	}, m.noShuffle)
	assistant.Handle(r, assistant.Spec{
		Description: "Stop the music after a while or at a time: a sleep timer",
		Phrases: []string{
			"stop the music in {when}", "pause the music in {when}", "turn off the music in {when}",
			"stop the music at {when}", "sleep timer {when}",
			"set a sleep timer for {when}", "sleep timer for {when}",
		},
	}, m.sleep)
	assistant.Handle(r, assistant.Spec{
		Description: "Cancel the sleep timer",
		Phrases:     []string{"cancel the sleep timer", "turn off the sleep timer", "no sleep timer"},
	}, m.cancelSleep)
	return m
}

// Music is the music skill as registered: its handlers and the pending
// sleep timer.
type Music struct {
	player Player
	logger *slog.Logger
	now    func() time.Time

	mu         sync.Mutex
	sleepTimer *time.Timer // the pending sleep timer, if any
}

func (m *Music) nowPlaying(ctx context.Context, _ NowPlaying) (assistant.Response, error) {
	item, err := m.player.NowPlaying(ctx, Target{})
	if errors.Is(err, fault.ErrNotFound) {
		return assistant.Response{Text: "Nothing is playing."}, nil
	}
	if err != nil {
		return assistant.Response{}, err
	}
	if item.Artist == "" {
		return assistant.Response{Text: "This is " + item.Title + "."}, nil
	}
	return assistant.Response{Text: "This is " + item.Title + " by " + item.Artist + "."}, nil
}

// sleep pauses the music after the given time. It is kept in memory only:
// the music doesn't resume after a restart either, and at shutdown it just
// goes with the process. A new one replaces the pending one; pausing or
// stopping the music (Stop) cancels it.
func (m *Music) sleep(ctx context.Context, in Sleep) (assistant.Response, error) {
	now := m.now()
	w, err := spoken.ParseWhen(match.Normalize(in.When), now)
	if err != nil {
		return assistant.Response{}, err
	}
	m.mu.Lock()
	if m.sleepTimer != nil {
		m.sleepTimer.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(w.At.Sub(now), func() {
		m.mu.Lock()
		if m.sleepTimer != timer { // replaced or cancelled as it fired
			m.mu.Unlock()
			return
		}
		m.sleepTimer = nil
		m.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := m.player.Pause(ctx, Target{}); err != nil {
			m.logger.Warn("Sleep timer could not pause the music", slog.String("error", err.Error()))
			return
		}
		m.logger.Info("Sleep timer paused the music")
	})
	m.sleepTimer = timer
	m.mu.Unlock()
	if w.Duration > 0 {
		return assistant.Response{Text: "OK, I'll stop the music in " + spoken.FormatDuration(w.Duration) + "."}, nil
	}
	return assistant.Response{Text: "OK, I'll stop the music at " + spoken.FormatClock(w.At, now) + "."}, nil
}

func (m *Music) play(ctx context.Context, in Play) (assistant.Response, error) {
	item, err := m.player.Play(ctx, Target{}, in.Query)
	if errors.Is(err, fault.ErrNotFound) {
		return assistant.Response{}, &assistant.SpokenError{Text: "I couldn't find anything called " + in.Query + ".", Err: err}
	}
	if err != nil {
		return assistant.Response{}, err
	}
	if item.Artist == "" {
		return assistant.Response{Text: "Playing " + item.Title + "."}, nil
	}
	return assistant.Response{Text: "Playing " + item.Title + " by " + item.Artist + "."}, nil
}

func (m *Music) mix(ctx context.Context, in Mix) (assistant.Response, error) {
	artists := splitArtists(in.Artists)
	if len(artists) == 0 || len(artists) > maxMixArtists {
		return assistant.Response{}, &assistant.SpokenError{
			Text: "Please name one to five artists for a mix.",
			Err:  errors.WithMessagef(fault.ErrInvalidValue, "mix of %d artists", len(artists)),
		}
	}
	resolved, err := m.player.PlayMix(ctx, Target{}, artists)
	if errors.Is(err, fault.ErrNotFound) {
		return assistant.Response{}, &assistant.SpokenError{Text: "I couldn't find all of " + joinNames(artists) + ".", Err: err}
	}
	if err != nil {
		return assistant.Response{}, err
	}
	return assistant.Response{Text: "Playing a mix of " + joinNames(resolved) + "."}, nil
}

// stopSleep cancels the pending sleep timer, reporting whether there was
// one.
func (m *Music) stopSleep() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sleepTimer == nil {
		return false
	}
	m.sleepTimer.Stop()
	m.sleepTimer = nil
	return true
}

func (m *Music) cancelSleep(context.Context, CancelSleep) (assistant.Response, error) {
	if !m.stopSleep() {
		return assistant.Response{Text: "There is no sleep timer."}, nil
	}
	return assistant.Response{Text: "Sleep timer cancelled."}, nil
}

func (m *Music) pause(ctx context.Context, _ Pause) (assistant.Response, error) {
	if _, err := m.Stop(ctx); err != nil {
		return assistant.Response{}, err
	}
	return assistant.Response{Text: "Paused."}, nil
}

// Stop cancels the sleep timer, so it can't pause music started later, and
// pauses the music (a stop.Stopper). The timer is cancelled even if the
// pause fails (e.g. the music was already paused). It reports true: whether
// anything was playing isn't known.
func (m *Music) Stop(ctx context.Context) (bool, error) {
	m.stopSleep()
	if err := m.player.Pause(ctx, Target{}); err != nil {
		return false, err
	}
	return true, nil
}

func (m *Music) shuffle(ctx context.Context, _ Shuffle) (assistant.Response, error) {
	return ack("Shuffle on.", m.player.SetShuffle(ctx, Target{}, true))
}

func (m *Music) noShuffle(ctx context.Context, _ NoShuffle) (assistant.Response, error) {
	return ack("Shuffle off.", m.player.SetShuffle(ctx, Target{}, false))
}

func (m *Music) resume(ctx context.Context, _ Resume) (assistant.Response, error) {
	return ack("Resuming.", m.player.Resume(ctx, Target{}))
}

func (m *Music) next(ctx context.Context, _ Next) (assistant.Response, error) {
	return ack("Skipping.", m.player.Next(ctx, Target{}))
}

func (m *Music) previous(ctx context.Context, _ Previous) (assistant.Response, error) {
	return ack("Going back.", m.player.Previous(ctx, Target{}))
}

func ack(text string, err error) (assistant.Response, error) {
	if err != nil {
		return assistant.Response{}, err
	}
	return assistant.Response{Text: text}, nil
}

// splitArtists splits "daft punk, justice and air" into its artists: slots
// keep the commas (match), and "and" separates too.
func splitArtists(s string) []string {
	var artists, words []string
	flush := func() {
		if len(words) > 0 {
			artists = append(artists, strings.Join(words, " "))
			words = nil
		}
	}
	for _, w := range strings.Fields(strings.ReplaceAll(s, ",", " , ")) {
		if w == "," || w == "and" {
			flush()
			continue
		}
		words = append(words, w)
	}
	flush()
	return artists
}

// joinNames joins names as in a sentence: "A", "A and B", "A, B and C".
func joinNames(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}
