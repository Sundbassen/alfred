package music

import (
	"context"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"gitlab.com/tozd/go/errors"

	"github.com/sundbassen/alfred/internal/app"
	"github.com/sundbassen/alfred/internal/assistant"
	"github.com/sundbassen/alfred/internal/assistant/match"
	"github.com/sundbassen/alfred/internal/platform/fault"
)

// fakePlayer records calls and returns scripted results. A sleep timer
// calls Pause from its own goroutine, so calls is guarded by mu; tests read
// it with Calls.
type fakePlayer struct {
	mu      sync.Mutex
	calls   []string
	item    Item
	artists []string
	err     error
}

func (f *fakePlayer) Play(_ context.Context, _ Target, query string) (Item, error) {
	f.record("play:" + query)
	return f.item, f.err
}

func (f *fakePlayer) PlayMix(_ context.Context, _ Target, artists []string) ([]string, error) {
	f.record("mix:" + strings.Join(artists, "|"))
	return f.artists, f.err
}

func (f *fakePlayer) Pause(context.Context, Target) error    { return f.record("pause") }
func (f *fakePlayer) Resume(context.Context, Target) error   { return f.record("resume") }
func (f *fakePlayer) Next(context.Context, Target) error     { return f.record("next") }
func (f *fakePlayer) Previous(context.Context, Target) error { return f.record("previous") }

func (f *fakePlayer) NowPlaying(context.Context, Target) (Item, error) {
	f.record("now")
	if f.item == (Item{}) && f.err == nil {
		return Item{}, errors.WithMessage(fault.ErrNotFound, "nothing")
	}
	return f.item, f.err
}

func (f *fakePlayer) SetShuffle(_ context.Context, _ Target, on bool) error {
	if on {
		return f.record("shuffle on")
	}
	return f.record("shuffle off")
}

func (f *fakePlayer) record(call string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
	return f.err
}

// Calls returns the calls so far, joined with commas.
func (f *fakePlayer) Calls() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.calls, ",")
}

// respond runs a transcript through the real recognizer and router.
func respond(t *testing.T, p *fakePlayer, transcript string) (*app.Reply, error) {
	t.Helper()
	r := assistant.NewRouter()
	Register(r, p, nil)
	return app.NewAssistant(r, match.New(r.Intents())).Respond(context.Background(), transcript)
}

func TestTranscriptsReachThePlayer(t *testing.T) {
	tests := []struct {
		transcript string
		player     *fakePlayer
		wantCall   string
		wantText   string
	}{
		{"Hey Alfred, play Daft Punk.", &fakePlayer{item: Item{Title: "Get Lucky", Artist: "Daft Punk"}},
			"play:daft punk", "Playing Get Lucky by Daft Punk."},
		{"play some jazz", &fakePlayer{item: Item{Title: "Jazz Classics"}}, "play:jazz", "Playing Jazz Classics."},
		{"Play a radio with Daft Punk and Justice.", &fakePlayer{artists: []string{"Daft Punk", "Justice"}},
			"mix:daft punk|justice", "Playing a mix of Daft Punk and Justice."},
		{"play a mix of air", &fakePlayer{artists: []string{"Air"}}, "mix:air", "Playing a mix of Air."},
		{"pause the music", &fakePlayer{}, "pause", "Paused."},
		{"play", &fakePlayer{}, "resume", "Resuming."},
		{"next song", &fakePlayer{}, "next", "Skipping."},
		{"go back", &fakePlayer{}, "previous", "Going back."},
		{"What's playing?", &fakePlayer{item: Item{Title: "One More Time", Artist: "Daft Punk"}}, "now",
			"This is One More Time by Daft Punk."},
		{"What song is this?", &fakePlayer{}, "now", "Nothing is playing."},
		{"What's playing?", &fakePlayer{item: Item{Title: "Radio Paradise"}}, "now", "This is Radio Paradise."},
		{"Shuffle.", &fakePlayer{}, "shuffle on", "Shuffle on."},
		{"Turn off shuffle.", &fakePlayer{}, "shuffle off", "Shuffle off."},
	}
	for _, tt := range tests {
		p := tt.player
		reply, err := respond(t, p, tt.transcript)
		if err != nil {
			t.Errorf("%q: %v", tt.transcript, err)
			continue
		}
		if p.Calls() != tt.wantCall || reply.Text != tt.wantText {
			t.Errorf("%q: calls %q, reply %q; want %q, %q", tt.transcript, p.Calls(), reply.Text, tt.wantCall, tt.wantText)
		}
	}
}

func TestNotFoundIsSpoken(t *testing.T) {
	p := &fakePlayer{err: errors.WithMessage(fault.ErrNotFound, "no search results")}
	_, err := respond(t, p, "play zzyzx")
	if got, want := assistant.SpokenText(err), "I couldn't find anything called zzyzx."; got != want {
		t.Errorf("SpokenText = %q, want %q", got, want)
	}

	_, err = respond(t, p, "play a radio with daft punk and nobody")
	if got, want := assistant.SpokenText(err), "I couldn't find all of daft punk and nobody."; got != want {
		t.Errorf("SpokenText = %q, want %q", got, want)
	}
}

func TestNowPlayingError(t *testing.T) {
	p := &fakePlayer{err: errors.WithMessage(fault.ErrServiceUnavailable, "spotify down")}
	if _, err := respond(t, p, "What's playing?"); !errors.Is(err, fault.ErrServiceUnavailable) {
		t.Errorf("error = %v, want fault.ErrServiceUnavailable", err)
	}
}

func TestProviderErrorsKeepTheirCategory(t *testing.T) {
	p := &fakePlayer{err: errors.WithMessage(fault.ErrUnauthorized, "token revoked")}
	_, err := respond(t, p, "pause")
	if !errors.Is(err, fault.ErrUnauthorized) {
		t.Errorf("error = %v, want fault.ErrUnauthorized", err)
	}
	if got, want := assistant.SpokenText(err), "I need you to log in to that service again."; got != want {
		t.Errorf("SpokenText = %q, want %q", got, want)
	}
}

func TestMixArtistCount(t *testing.T) {
	p := &fakePlayer{}
	_, err := respond(t, p, "play a mix of a and b and c and d and e and f")
	if !errors.Is(err, fault.ErrInvalidValue) || p.Calls() != "" {
		t.Errorf("six artists: error %v, calls %q; want ErrInvalidValue and no call", err, p.Calls())
	}
}

func TestJoinNames(t *testing.T) {
	for in, want := range map[string]string{"": "", "a": "a", "a|b": "a and b", "a|b|c": "a, b and c"} {
		var names []string
		if in != "" {
			names = strings.Split(in, "|")
		}
		if got := joinNames(names); got != want {
			t.Errorf("joinNames(%v) = %q, want %q", names, got, want)
		}
	}
}

func TestSleepTimer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &fakePlayer{}
		r := assistant.NewRouter()
		Register(r, p, nil)
		a := app.NewAssistant(r, match.New(r.Intents()))
		reply, err := a.Respond(context.Background(), "Stop the music in 30 minutes.")
		if err != nil || reply.Text != "OK, I'll stop the music in 30 minutes." {
			t.Fatalf("%+v, %v", reply, err)
		}
		// A new sleep timer replaces the pending one.
		if _, err := a.Respond(context.Background(), "Stop the music in 45 minutes."); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Minute)
		synctest.Wait()
		if calls := p.Calls(); calls != "" {
			t.Fatalf("after 30 minutes: %q, want nothing (replaced)", calls)
		}
		time.Sleep(15 * time.Minute)
		synctest.Wait()
		if calls := p.Calls(); calls != "pause" {
			t.Errorf("after 45 minutes: %q, want pause", calls)
		}
		if reply, err := a.Respond(context.Background(), "Cancel the sleep timer."); err != nil || reply.Text != "There is no sleep timer." {
			t.Errorf("cancel after it went off: %+v, %v", reply, err)
		}
	})
}

func TestSleepTimerCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &fakePlayer{}
		r := assistant.NewRouter()
		m := Register(r, p, nil)
		a := app.NewAssistant(r, match.New(r.Intents()))
		for _, say := range []string{"Stop the music at 23:00.", "Cancel the sleep timer."} {
			if _, err := a.Respond(context.Background(), say); err != nil {
				t.Fatal(err)
			}
		}
		// Pausing by hand also cancels it.
		for _, say := range []string{"Stop the music in 10 minutes.", "Pause."} {
			if _, err := a.Respond(context.Background(), say); err != nil {
				t.Fatal(err)
			}
		}
		// So does the stop skill's "stop" (Music.Stop). The duration has a
		// comma, as whisper writes it.
		if _, err := a.Respond(context.Background(), "Stop the music in 1 hour, 20 minutes."); err != nil {
			t.Fatal(err)
		}
		if stopped, err := m.Stop(context.Background()); !stopped || err != nil {
			t.Fatalf("Stop: %v, %v", stopped, err)
		}
		time.Sleep(24 * time.Hour)
		synctest.Wait()
		if calls := p.Calls(); calls != "pause,pause" {
			t.Errorf("calls %q, want only the manual pause and the stop", calls)
		}
	})
}

func TestStopCancelsTheSleepTimerEvenIfThePauseFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &fakePlayer{}
		r := assistant.NewRouter()
		m := Register(r, p, nil)
		a := app.NewAssistant(r, match.New(r.Intents()))
		if _, err := a.Respond(context.Background(), "Stop the music in 10 minutes."); err != nil {
			t.Fatal(err)
		}
		// Already paused, e.g. from the Spotify app: the pause fails.
		p.mu.Lock()
		p.err = errors.WithMessage(fault.ErrPermission, "already paused")
		p.mu.Unlock()
		if _, err := m.Stop(context.Background()); !errors.Is(err, fault.ErrPermission) {
			t.Fatalf("Stop: %v, want the pause error", err)
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if calls := p.Calls(); calls != "pause" {
			t.Errorf("calls %q, want only the failed pause", calls)
		}
	})
}
