package main

import (
	"context"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/plex-language-sync/internal/ignore"
	"github.com/cplieger/plex-language-sync/internal/notify"
	"github.com/cplieger/plex-language-sync/internal/streams"
	"github.com/cplieger/plexapi/v4"
)

// unreadUntil is a show whose labels cannot be read before a time.
type unreadUntil struct {
	readable time.Time
	asked    []time.Duration
	start    time.Time
}

func (u *unreadUntil) ShouldSkipEpisode(context.Context, *streams.Episode) (bool, error) {
	u.asked = append(u.asked, time.Since(u.start))
	if time.Now().Before(u.readable) {
		return true, ignore.ErrUnread
	}
	return false, nil
}

func TestANewEpisodeIsAskedForAgain(t *testing.T) {
	seconds := func(all ...int) (out []time.Duration) {
		for _, s := range all {
			out = append(out, time.Duration(s)*time.Second)
		}
		return out
	}
	for name, c := range map[string]struct {
		readable time.Duration
		want     []time.Duration
		seeded   bool
	}{
		"until the labels can be read": {readable: time.Minute, want: seconds(0, 10, 30, 70), seeded: true},
		"for an hour at most": {
			readable: 24 * time.Hour,
			want:     seconds(0, 10, 30, 70, 150, 310, 610, 910, 1210, 1510, 1810, 2110, 2410, 2710, 3010, 3310, 3610),
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, client := newFakePlex(t)
				s.SetItems("1", plexapi.Item{RatingKey: "1", Type: plexapi.TypeEpisode})
				adapter := newTestAdapter(t, client, false, true)
				show := &unreadUntil{start: time.Now(), readable: time.Now().Add(c.readable)}
				adapter.ignore = show

				adapter.OnTimeline(t.Context(), createdEpisode)
				adapter.OnTimeline(t.Context(), createdEpisode)
				adapter.retries.wg.Wait()

				show.asked = show.asked[1:] // the second announcement asked at once too
				if !slices.Equal(show.asked, c.want) {
					t.Errorf("asked after %v, want %v", show.asked, c.want)
				}
				if got := adapter.announced.Seen("1"); got != c.seeded {
					t.Errorf("seeded = %v, want %v", got, c.seeded)
				}
			})
		})
	}
}

// An episode announced while others wait has its own waits and its own hour.
func TestALaterEpisodeWaitsByItself(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start, asked := time.Now(), map[string][]time.Duration{}
		never := func(_ context.Context, e *notify.TimelineEntry) bool {
			asked[e.ItemID] = append(asked[e.ItemID], time.Since(start))
			return false
		}
		r := &seedRetries{wg: new(sync.WaitGroup)}
		r.add(t.Context(), &notify.TimelineEntry{ItemID: "1"}, never)
		time.Sleep(59*time.Minute + 5*time.Second)
		r.add(t.Context(), &notify.TimelineEntry{ItemID: "2"}, never)
		r.wg.Wait()

		if got := asked["2"]; len(got) != len(asked["1"]) || got[0] > 59*time.Minute+20*time.Second {
			t.Errorf("the later episode was asked for after %v, want as often as the first, %d times, and within 15 seconds", got, len(asked["1"]))
		}
	})
}

func TestTheRetriesOfNewEpisodesEndWithTheApp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, client := newFakePlex(t)
		s.SetItems("1", plexapi.Item{RatingKey: "1", Type: plexapi.TypeEpisode})
		adapter := newTestAdapter(t, client, false, true)
		show := &unreadUntil{start: time.Now(), readable: time.Now().Add(24 * time.Hour)}
		adapter.ignore = show
		ctx, cancel := context.WithCancel(t.Context())

		adapter.OnTimeline(ctx, createdEpisode)
		cancel()
		adapter.retries.wg.Wait()

		if took := time.Since(show.start); took != 0 {
			t.Errorf("the retries went on for %v after the stop", took)
		}
	})
}
