package main

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/plex-language-sync/internal/notify"
)

// The waits before a new episode is asked for again double from the first to the
// longest. After seedRetryFor the deep scan is left to find it.
const (
	firstSeedRetry   = 10 * time.Second
	longestSeedRetry = 5 * time.Minute
	seedRetryFor     = time.Hour
	maxSeedRetries   = 1000
)

// seedRetries holds the new episodes that could not be handled when Plex
// announced them. An episode that is played before it is seeded passes Plex's
// default for the user's pick, so the daily deep scan alone would be late.
type seedRetries struct {
	waiting []seedRetry
	mu      sync.Mutex
}

// seedRetry is one episode with its own waits.
type seedRetry struct {
	entry       notify.TimelineEntry
	since, next time.Time
	wait        time.Duration
	again       bool // announced anew since it was last asked for
}

// add keeps entry to be asked for again.
func (r *seedRetries) add(entry *notify.TimelineEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.waiting {
		if r.waiting[i].entry.ItemID == entry.ItemID {
			r.waiting[i].again = true
			return
		}
	}
	if len(r.waiting) < maxSeedRetries {
		now := time.Now()
		r.waiting = append(r.waiting, seedRetry{entry: *entry, since: now, next: now.Add(firstSeedRetry), wait: firstSeedRetry})
	}
}

// run has seed asked for each entry whose wait is over, until ctx ends. seed
// reports whether it is done with one. ctx is the app's and not the one of the
// Plex listener, whose requests beat the listener's health loop.
func (r *seedRetries) run(ctx context.Context, seed func(context.Context, *notify.TimelineEntry) bool) {
	for httpclient.SleepCtx(ctx, firstSeedRetry) == nil {
		for _, w := range r.due() {
			r.settle(w.entry.ItemID, seed(ctx, &w.entry))
		}
	}
}

// due returns the entries whose wait is over.
func (r *seedRetries) due() []seedRetry {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []seedRetry
	for i := range r.waiting {
		if w := &r.waiting[i]; !time.Now().Before(w.next) {
			w.again = false
			out = append(out, *w)
		}
	}
	return out
}

// settle takes out an entry that was asked for when it is done or has waited long
// enough, and doubles its wait otherwise. One that was announced anew meanwhile
// stays, because that announcement could not be handled either.
func (r *seedRetries) settle(id string, done bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	r.waiting = slices.DeleteFunc(r.waiting, func(w seedRetry) bool {
		return w.entry.ItemID == id && !w.again && (done || now.Sub(w.since) >= seedRetryFor)
	})
	for i := range r.waiting {
		if w := &r.waiting[i]; w.entry.ItemID == id {
			w.wait = min(2*w.wait, longestSeedRetry)
			w.next = now.Add(w.wait)
		}
	}
}
