package main

import (
	"net/http"
	"sync/atomic"
	"time"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/plex-language-sync/internal/notify"
)

var _ notify.Loop = (*health.Loop)(nil)

// livenessTick is how often health.Loops reads the loops and sets the verdict.
const livenessTick = 10 * time.Second

// markerLease is how old the last healthy verdict may get, for the health
// subcommand and /healthz alike: three ticks, the lease health.Loops.Lease
// returns, so a late tick passes and only a stopped owner fails it.
var markerLease = health.Lease{Interval: livenessTick, Cycles: 3}

// healthMarkerPath is the file the verdict is mirrored to for the health
// subcommand.
var healthMarkerPath = health.MarkerPath("plex-language-sync")

// deepScanPassAllowance is the slack the deep-scan lease adds to two
// intervals, the same 2h the deep scan alerts add; nothing bounds a pass.
const deepScanPassAllowance = 2 * time.Hour

// websocketBeat is how often the websocket loop's waits wake to beat, and how
// often it pings Plex while connected.
const websocketBeat = 2 * time.Minute

// listenerWorkBudget is the longest the websocket loop works between two
// beats: a startup connect attempt, two Plex requests under plexapi's
// two-minute request timeout. The initial user refresh (five 30s plex.tv
// attempts and 75s of backoff) takes less, and a notification's handler beats
// on each Plex request it makes (notify.Handler).
const listenerWorkBudget = 5 * time.Minute

// websocketLease is the websocket loop's: one beat interval and one unit of
// work, so the loop turns healthy through a Plex outage of any length and goes
// stale once it stops turning.
var websocketLease = health.Lease{Interval: websocketBeat, Cycles: 1, Timeout: listenerWorkBudget, Attempts: 1}

// runHealthProbe is the health subcommand: it exits 0 while the marker at path
// is no older than markerLease, or cannot be written, and 1 otherwise.
func runHealthProbe(path string) {
	health.RunProbe(path, health.WithMaxAge(markerLease.Duration()))
}

// deepScanLease is the deep scan's lease, the zero Lease with the scan off.
func deepScanLease(cfg *config) health.Lease {
	if !cfg.schedulerEnabled || cfg.schedulerInterval <= 0 {
		return health.Lease{}
	}
	return health.Lease{
		Interval: cfg.schedulerInterval, Cycles: 2,
		Timeout: deepScanPassAllowance, Attempts: 1,
	}
}

// liveness holds the health verdict, which health.Loops sets from the app's
// loops on every tick, and /readyz's.
type liveness struct {
	status    *health.Status
	loops     *health.Loops
	websocket *health.Loop
	// deepScan is nil with the scan off: its loop is not registered.
	deepScan *health.Loop
	// read is when the owner last read serving, nil before the first read,
	// and seen what it read: the verdict on the marker follows them, not
	// serving.
	read    atomic.Pointer[time.Time]
	serving atomic.Bool
	seen    atomic.Bool
	// opened is /readyz's verdict: the cache in cacheDir is open and no drain
	// has begun. Plex never sets it, so an unreachable Plex never clears it.
	opened atomic.Bool
}

// newLiveness returns a liveness mirroring its verdict to the marker at path,
// unhealthy and not yet serving, with the websocket loop and, unless the scan
// is off, the deep scan's registered. Build it in the long-running process
// only: it removes the marker another process left.
func newLiveness(path string, cfg *config) (*liveness, error) {
	l := &liveness{status: health.NewStatus(health.WithMarker(path))}
	loops, err := health.NewLoops(l.status, health.LoopsOptions{
		Also: []health.Signal{health.SignalFunc(l.ownerRead)},
		Tick: livenessTick,
	})
	if err != nil {
		return nil, err
	}
	l.loops = loops
	if l.websocket, err = loops.Add("websocket", websocketLease); err != nil {
		return nil, err
	}
	if lease := deepScanLease(cfg); lease.Duration() > 0 {
		if l.deepScan, err = loops.Add("deep_scan", lease); err != nil {
			return nil, err
		}
	}
	return l, nil
}

// ownerRead is the owner's read of serving on each tick, before it sets the
// verdict.
func (l *liveness) ownerRead() bool {
	ok := l.serving.Load()
	l.seen.Store(ok)
	t := time.Now()
	l.read.Store(&t)
	return ok
}

// servingSeen reports whether the app serves and the owner has read so, so
// /healthz reads the app starting until the verdict it sets says serving.
func (l *liveness) servingSeen() bool {
	return l.serving.Load() && l.seen.Load()
}

// deepScanBeater is the deep scan's loop as deepscan.Deps.Liveness takes it,
// a nil interface with the scan off rather than a nil *health.Loop.
func (l *liveness) deepScanBeater() interface{ Beat() } {
	if l.deepScan == nil {
		return nil
	}
	return l.deepScan
}

// loopsHealthy reports whether every registered loop is inside its lease.
func (l *liveness) loopsHealthy() bool {
	return l.websocket.Healthy() && (l.deepScan == nil || l.deepScan.Healthy())
}

// verdictRefreshed fails once the owner has not set the verdict for a marker
// lease while every other check passes; when one fails, that check names the
// cause.
func (l *liveness) verdictRefreshed() bool {
	if !l.servingSeen() || !l.loopsHealthy() {
		return true
	}
	read := l.read.Load()
	return read == nil || time.Since(*read) <= markerLease.Duration()
}

// checks are /healthz's: one per registered loop, plus the two other
// conditions the probe fails on, the app not serving and a verdict the owner
// no longer refreshes, so the endpoint and the probe give one verdict.
func (l *liveness) checks() []health.Check {
	cs := []health.Check{
		{Signal: health.SignalFunc(l.servingSeen), Reason: "the app is starting or shutting down"},
		{Signal: l.websocket, Reason: "the Plex listener has stopped"},
	}
	if l.deepScan != nil {
		cs = append(cs, health.Check{Signal: l.deepScan, Reason: "the deep scan stopped making progress"})
	}
	return append(cs, health.Check{Signal: health.SignalFunc(l.verdictRefreshed), Reason: "the app stopped updating its health state"})
}

// start marks the app able to serve, so from the owner's next tick the
// verdict follows the loops. Calling it again changes nothing.
func (l *liveness) start() {
	l.serving.Store(true)
}

// ready marks the app's own prerequisites open, so /readyz answers 200 until
// the drain.
func (l *liveness) ready() {
	l.opened.Store(true)
}

// readyz is the listener's GET /readyz: 200 while ready, 503 otherwise, with
// no body.
func (l *liveness) readyz() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !l.opened.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
}

// drain turns the verdict unhealthy and the app unready for good, at shutdown
// or a fatal exit.
func (l *liveness) drain() {
	l.opened.Store(false)
	l.serving.Store(false)
	l.status.BeginDrain()
}
