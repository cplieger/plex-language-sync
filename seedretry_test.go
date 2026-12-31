package main

import (
	"context"
	"slices"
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
	start    time.Time
	asked    []time.Duration
}

func (u *unreadUntil) ShouldSkipEpisode(context.Context, *streams.Episode) (bool, error) {
	u.asked = append(u.asked, time.Since(u.start))
	if time.Now().Before(u.readable) {
		return true, ignore.ErrUnread
	}
	return false, nil
}

func seconds(all ...int) (out []time.Duration) {
	for _, s := range all {
		out = append(out, time.Duration(s)*time.Second)
	}
	return out
}

// theHour is when an episode is asked for that is never answered.
var theHour = seconds(10, 30, 70, 150, 310, 610, 910, 1210, 1510, 1810, 2110, 2410, 2710, 3010, 3310, 3610)

func TestANewEpisodeIsAskedForAgain(t *testing.T) {
	for name, c := range map[string]struct {
		want     []time.Duration
		readable time.Duration
		seeded   bool
	}{
		"until the labels can be read": {readable: time.Minute, want: seconds(0, 10, 30, 70), seeded: true},
		"for an hour at most":          {readable: 24 * time.Hour, want: append(seconds(0), theHour...)},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, client := newFakePlex(t)
				s.SetItems("1", plexapi.Item{RatingKey: "1", Type: plexapi.TypeEpisode})
				adapter := newTestAdapter(t, client, false, true)
				show := &unreadUntil{start: time.Now(), readable: time.Now().Add(c.readable)}
				adapter.ignore = show

				adapter.OnTimeline(t.Context(), createdEpisode)
				go adapter.retries.run(t.Context(), adapter.seedAnnounced)
				time.Sleep(c.want[len(c.want)-1] + time.Second)
				synctest.Wait()
				seeded := adapter.announced.Seen("1")
				time.Sleep(3 * time.Hour)
				synctest.Wait()

				if !slices.Equal(show.asked, c.want) {
					t.Errorf("asked after %v, want %v", show.asked, c.want)
				}
				if seeded != c.seeded {
					t.Errorf("seeded = %v, want %v", seeded, c.seeded)
				}
			})
		})
	}
}

// Each episode has its own waits and its own hour, also beside a slow answer.
func TestEachEpisodeWaitsByItself(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		since, asked := map[string]time.Time{}, map[string][]time.Duration{}
		r := new(seedRetries)
		add := func(id string) {
			since[id] = time.Now()
			r.add(&notify.TimelineEntry{ItemID: id})
		}
		add("1")
		go r.run(t.Context(), func(_ context.Context, e *notify.TimelineEntry) bool {
			asked[e.ItemID] = append(asked[e.ItemID], time.Since(since[e.ItemID]))
			return false
		})
		time.Sleep(59*time.Minute + 50*time.Second)
		synctest.Wait()
		add("2")
		time.Sleep(3 * time.Hour)
		synctest.Wait()
		if !slices.Equal(asked["1"], theHour) || !slices.Equal(asked["2"], theHour) {
			t.Errorf("asked after %v and %v, want both after %v", asked["1"], asked["2"], theHour)
		}
	})
}

// The retry finds the episode marked by the announcement that is seeding it, and
// that one fails: the episode stays.
func TestAnEpisodeAnnouncedAnewDuringTheRetryStays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, entry, asked := new(seedRetries), &notify.TimelineEntry{ItemID: "1"}, 0
		r.add(entry)
		go r.run(t.Context(), func(context.Context, *notify.TimelineEntry) bool {
			if asked++; asked == 1 {
				r.add(entry)
			}
			return true
		})
		time.Sleep(time.Hour)
		synctest.Wait()
		if asked != 2 {
			t.Errorf("asked %d times, want 2: once more after the new announcement", asked)
		}
	})
}
