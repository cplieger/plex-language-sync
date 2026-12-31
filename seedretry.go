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
	entries []notify.TimelineEntry
	mu      sync.Mutex
	running bool
}

// add has seed asked for entry again, by one goroutine for all entries that ends
// with ctx or when none is left. seed reports whether it is done with one.
func (r *seedRetries) add(ctx context.Context, entry *notify.TimelineEntry, seed func(context.Context, *notify.TimelineEntry) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	same := func(e notify.TimelineEntry) bool { return e.ItemID == entry.ItemID }
	if ctx.Err() != nil || len(r.entries) >= maxSeedRetries || slices.ContainsFunc(r.entries, same) {
		return
	}
	r.entries = append(r.entries, *entry)
	if !r.running {
		r.running = true
		r.wg.Go(func() { r.run(ctx, seed) })
	}
}

func (r *seedRetries) run(ctx context.Context, seed func(context.Context, *notify.TimelineEntry) bool) {
	wait, start := firstSeedRetry, time.Now()
	for httpclient.SleepCtx(ctx, wait) == nil {
		r.mu.Lock()
		due := slices.Clone(r.entries)
		r.mu.Unlock()
		done := make(map[string]bool, len(due))
		for i := range due {
			done[due[i].ItemID] = seed(ctx, &due[i])
		}
		if r.drop(done, time.Since(start) >= seedRetryFor) {
			return
		}
		wait = min(2*wait, longestSeedRetry)
	}
}

// drop takes out the entries that are done, or all, and reports whether none is left.
func (r *seedRetries) drop(done map[string]bool, all bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = slices.DeleteFunc(r.entries, func(e notify.TimelineEntry) bool { return all || done[e.ItemID] })
	r.running = len(r.entries) > 0
	return !r.running
}
