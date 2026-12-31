package main

import (
	"context"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/plex-language-sync/internal/ignore"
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
