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
	wg      *sync.WaitGroup
	waiting []seedRetry
	mu      sync.Mutex
	running bool
}

// seedRetry is one episode with its own waits.
type seedRetry struct {
	entry       notify.TimelineEntry
	since, next time.Time
	wait        time.Duration
}

// add has seed asked for entry again, by one goroutine for all entries that ends
// with ctx or when none is left. seed reports whether it is done with one.
func (r *seedRetries) add(ctx context.Context, entry *notify.TimelineEntry, seed func(context.Context, *notify.TimelineEntry) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	same := func(w seedRetry) bool { return w.entry.ItemID == entry.ItemID }
	if ctx.Err() != nil || len(r.waiting) >= maxSeedRetries || slices.ContainsFunc(r.waiting, same) {
		return
	}
	now := time.Now()
	r.waiting = append(r.waiting, seedRetry{entry: *entry, since: now, next: now.Add(firstSeedRetry), wait: firstSeedRetry})
	if !r.running {
		r.running = true
		r.wg.Go(func() { r.run(ctx, seed) })
	}
}

func (r *seedRetries) run(ctx context.Context, seed func(context.Context, *notify.TimelineEntry) bool) {
	for httpclient.SleepCtx(ctx, firstSeedRetry) == nil {
		done := make(map[string]bool)
		for _, w := range r.due() {
			done[w.entry.ItemID] = seed(ctx, &w.entry)
		}
		if r.settle(done) {
			return
		}
	}
}

// due returns the entries whose wait is over.
func (r *seedRetries) due() []seedRetry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(r.waiting), func(w seedRetry) bool { return time.Now().Before(w.next) })
}

// settle takes out the entries that are done or have waited long enough, doubles
// the wait of the others that were asked for, and reports whether none is left.
func (r *seedRetries) settle(asked map[string]bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for i := range r.waiting {
		if w := &r.waiting[i]; !now.Before(w.next) {
			w.wait = min(2*w.wait, longestSeedRetry)
			w.next = now.Add(w.wait)
		}
	}
	r.waiting = slices.DeleteFunc(r.waiting, func(w seedRetry) bool {
		done, was := asked[w.entry.ItemID]
		return done || was && now.Sub(w.since) >= seedRetryFor
	})
	r.running = len(r.waiting) > 0
	return !r.running
}
