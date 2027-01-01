package main

import (
	"net/http"
	"sync/atomic"
	"time"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/plex-language-sync/internal/notify"
	"github.com/cplieger/plex-language-sync/internal/store"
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
// two-minute request timeout. The initial user refresh, one plex.tv request of
// at most 30s, takes less, and a notification's handler beats on each Plex
// request it makes (notify.Handler).
const listenerWorkBudget = 5 * time.Minute

// websocketLease is the websocket loop's: one beat interval and one unit of
// work, so the loop turns healthy through a Plex outage of any length and goes
// stale once it stops turning.
var websocketLease = health.Lease{Interval: websocketBeat, Cycles: 1, Timeout: listenerWorkBudget, Attempts: 1}

// conditionsLease is that of the loop that looks at the store and its backups: three
// looks, since the checks of what is wrong keep the answer of the last one.
var conditionsLease = health.Lease{Interval: store.LookEvery, Cycles: 3}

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

// liveness holds the health verdict, which health.Loops sets on every tick from the
// app's loops and from what is wrong with the store, and /readyz's.
type liveness struct {
	status     *health.Status
	loops      *health.Loops
	websocket  *health.Loop
	conditions *health.Loop
	// wrong is what the last look at the store and its backups found. Its checks fail
	// while the app cannot write where it has to.
	wrong *health.ConditionLog
	// deepScan is nil with the scan off: its loop is not registered.
	deepScan *health.Loop
	// read is when the owner last read serving, nil before the first read,
	// and seen what it read: the verdict on the marker follows them, not
	// serving.
	read    atomic.Pointer[time.Time]
	serving atomic.Bool
	seen    atomic.Bool
	// opened is /readyz's verdict: the store in dataDir is open and no drain
	// has begun. Plex never sets it, so an unreachable Plex never clears it.
	opened atomic.Bool
}

// newLiveness returns a liveness mirroring its verdict to the marker at path,
// unhealthy and not yet serving, with the websocket loop, the one that looks at the
// store and, unless the scan is off, the deep scan's registered. Build it in the long-running process
// only: it removes the marker another process left.
func newLiveness(path string, cfg *config) (*liveness, error) {
	wrong, err := store.NewConditionLog()
	if err != nil {
		return nil, err
	}
	l := &liveness{status: health.NewStatus(health.WithMarker(path)), wrong: wrong}
	also := []health.Signal{health.SignalFunc(l.ownerRead)}
	for _, c := range wrong.Checks() {
		also = append(also, c.Signal)
	}
	loops, err := health.NewLoops(l.status, health.LoopsOptions{Also: also, Tick: livenessTick})
	if err != nil {
		return nil, err
	}
	l.loops = loops
	if l.conditions, err = loops.Add("conditions", conditionsLease); err != nil {
		return nil, err
	}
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
	return l.websocket.Healthy() && l.conditions.Healthy() && (l.deepScan == nil || l.deepScan.Healthy())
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

// checks are /healthz's: one per registered loop, one per code of what can be wrong
// with the store, and the two others the probe fails on, the app not serving and a
// verdict the owner no longer refreshes, so the endpoint and the probe give one
// verdict.
func (l *liveness) checks() []health.Check {
	cs := []health.Check{
		{Signal: health.SignalFunc(l.servingSeen), Reason: "the app is starting or shutting down"},
		{Signal: l.websocket, Reason: "the Plex listener has stopped"},
		{Signal: l.conditions, Reason: "the app stopped looking at its data"},
	}
	if l.deepScan != nil {
		cs = append(cs, health.Check{Signal: l.deepScan, Reason: "the deep scan stopped making progress"})
	}
	cs = append(cs, l.wrong.Checks()...)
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

func (l *liveness) readyz() http.Handler {
	return health.CheckHandler(health.Check{
		Signal: health.SignalFunc(l.opened.Load),
		Reason: "the app has not opened /data or is shutting down",
	})
}

// drain turns the verdict unhealthy and the app unready for good, at shutdown
// or a fatal exit.
func (l *liveness) drain() {
	l.opened.Store(false)
	l.serving.Store(false)
	l.status.BeginDrain()
}
