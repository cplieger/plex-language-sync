// Package deepscan owns the periodic deep-analysis pass (recent-history replay
// plus recently-added sweep) over a bounded worker pool. The replay's circuit
// breaker aborts it after consecutive per-item failures; the sweep has none,
// because its job is to visit every section. It runs on a Go-duration interval
// (default 24h), so it reads no wall-clock time, and a scheduler.Stamp file
// keeps a cold restart from double-running. TestDeepScanStalledRuleMatchesCompletePassesOnly
// binds "deep analysis completed" and its complete field to alerts/logql.yaml,
// and docs/monitoring.md names "scheduled deep analysis starting": keep both
// exact. Every collaborator is an interface declared in deps.go, so deepscan
// imports no internal/tracksync.
package deepscan

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/plex-language-sync/internal/ignore"
	"github.com/cplieger/plex-language-sync/internal/obs"
	"github.com/cplieger/plex-language-sync/internal/plex"
	"github.com/cplieger/plex-language-sync/internal/streams"
	"golang.org/x/sync/singleflight"
)

// deepAnalysisConcurrency is the upper bound on in-flight per-item work
// during a deep-analysis pass. A higher value trades responsiveness of the
// Plex server for faster nightly catch-up.
const deepAnalysisConcurrency = 4

// maxConsecutiveErrors is the history replay's circuit-breaker threshold,
// shared across its workers — once this many per-item failures accumulate
// without an intervening success, the rest of the replay is aborted. The
// recently-added sweep deliberately carries no such threshold: an abort there
// would leave later sections unswept, which hides what they would have said
// and starts the next pass from an incomplete picture.
const maxConsecutiveErrors = 5

// maxItemFaultWarns is how many per-item read failures one pass reports at Warn
// on each path, the replay and the sweep alike. The first few carry their cause
// at the level the app installs by default, so a wrong base URL or a dead
// server cannot look like silence while the pass is still running; the rest are
// Debug and reach the default level only through the pass summary, so an
// ordinary deleted episode repeated across a 30-day window cannot write one
// warning per item.
const maxItemFaultWarns = 3

// maxDeepAnalysisLookback caps the dynamic look-back window. The window
// origin is the previous COMPLETED run, so a large DEEP_SCAN_INTERVAL or a
// long outage would otherwise grow it without bound — and History /
// RecentlyAdded are fetched in a single, non-paginated response capped at
// 10 MB, so an unbounded window risks overflowing that cap. The cap bounds
// the window; events older than it are the real-time WebSocket listener's
// responsibility, not this safety net's. 30 days comfortably covers a long
// outage or a multi-day interval while keeping the fetched window bounded.
const maxDeepAnalysisLookback = 30 * 24 * time.Hour

// Config captures the subset of application configuration the
// Scheduler actually reads. Decoupling from the full main.config keeps
// the package boundary clean and lets tests construct a Scheduler
// without mimicking the app's full env-var surface.
type Config struct {
	Ignore   skipChecker   // library skip rules; nil means "never skip"
	Interval time.Duration // deep-analysis cadence; <=0 means disabled
	Enable   bool          // scheduler on/off
}

// Scheduler owns the deep-analysis tick and its workers. Safe for
// concurrent Run calls, but the intended shape is a single Run
// goroutine per process.
//
// Concurrent Run invocations collapse their overlapping deep-analysis
// triggers onto a single in-flight run via singleflight.Group. The
// runner goroutine that loses the dedup race logs one WARN,
// "scheduler: deep analysis already in progress, skipping".
type Scheduler struct {
	plex   plexReader
	seeded runLedger
	sync   syncer
	stamp  *scheduler.Stamp
	dedup  singleflight.Group
	// loggedUnknownUsers holds the userIDs whose missing per-user client was
	// already logged, once per process.
	loggedUnknownUsers sync.Map
	userClient         userClientFunc
	usersKnown         func() bool
	// broken means that an item of the running pass was not handled because the
	// store failed.
	broken  atomic.Bool
	live    beater
	metrics *obs.Metrics
	cfg     Config
	// workers bounds in-flight per-item work during a deep-analysis
	// pass; zero (the default) means deepAnalysisConcurrency. Exists as
	// a test seam: a serial (workers=1) run lets the breaker's
	// reset-on-success semantics be asserted deterministically, without
	// depending on goroutine scheduling under -race.
	workers int
}

// workerCount is the effective size of the per-item worker pool,
// falling back to deepAnalysisConcurrency when unset (the production
// path). Tests override Scheduler.workers to force a deterministic
// serial run.
func (s *Scheduler) workerCount() int {
	if s.workers < 1 {
		return deepAnalysisConcurrency
	}
	return s.workers
}

// Deps carries New's collaborators. Seven positional parameters, six of them
// interfaces this package declares, is a transposition waiting to happen: the
// compatible method sets among them mean a swapped pair type-checks and the
// pass then reads history through the wrong collaborator. Named fields, wired
// once at the composition root.
type Deps struct {
	// Plex reads history and library metadata for the sweep.
	Plex plexReader
	// Seeded remembers the added episodes that were seeded lately.
	Seeded runLedger
	// Stamp is the persisted record of the last complete pass, the only kind
	// written: it times the first pass and anchors the replay look-back window.
	Stamp *scheduler.Stamp
	// UserClient returns the per-user episode reader for a userID.
	UserClient userClientFunc
	// UsersKnown reports whether the shared users are known yet; a pass that
	// starts before they are is not complete, so the next one covers its
	// window for them. Nil means they are.
	UsersKnown func() bool
	// Sync replays recorded choices and seeds added episodes.
	Sync syncer
	// Metrics records each pass; nil records nothing.
	Metrics *obs.Metrics
	// Liveness is beaten when Run starts and as each pass starts and ends;
	// nil receives no beats.
	Liveness beater
}

// New constructs a Scheduler from cfg and deps.
func New(cfg Config, deps *Deps) *Scheduler {
	s := &Scheduler{
		cfg:        cfg,
		plex:       deps.Plex,
		seeded:     deps.Seeded,
		stamp:      deps.Stamp,
		userClient: deps.UserClient,
		usersKnown: deps.UsersKnown,
		sync:       deps.Sync,
		live:       deps.Liveness,
		metrics:    deps.Metrics,
	}
	if s.live == nil {
		s.live = noBeat{}
	}
	if s.usersKnown == nil {
		s.usersKnown = func() bool { return true }
	}
	return s
}

// Run is the outer scheduler loop: it runs a deep-analysis pass at once when
// the last-run stamp is absent or older than one Interval, otherwise one
// Interval after it, then one Interval after each pass ends. Returns when the
// context is cancelled. A disabled scheduler (Enable=false or Interval<=0)
// returns immediately.
func (s *Scheduler) Run(ctx context.Context) {
	defer slog.Info("scheduler stopped")

	if !s.cfg.Enable || s.cfg.Interval <= 0 {
		slog.Info("scheduler disabled")
		return
	}

	slog.Info("scheduler enabled", "interval", s.cfg.Interval.String())
	s.live.Beat()

	// CountFailed because only complete passes are recorded and the loop owns
	// the retry.
	scheduler.RunLoop(ctx, func(ctx context.Context) {
		slog.Info("scheduled deep analysis starting")
		s.live.Beat()
		s.deepAnalysis(ctx)
		s.live.Beat()
	}, scheduler.LoopOptions{
		Cadence: scheduler.Scheduled(s.cfg.Interval),
		Last:    s.stamp.LastRun(scheduler.CountFailed),
	})
}

// Now runs a deep scan at once, also when the daily one is off, and reports
// whether it was complete. One that runs already is waited for instead. It does not
// beat Liveness, which says that the daily one still turns.
func (s *Scheduler) Now(ctx context.Context) (complete bool) {
	slog.Info("deep analysis asked for by the command scan")
	return s.deepAnalysis(ctx)
}

// deepAnalysis runs the recent-history replay + recently-added sweep,
// deduplicating concurrent invocations via singleflight so the ticks of
// concurrent Run calls collapse to a single run. Callers that lose the race
// receive no error and observe a WARN log from this method — they do NOT re-run.
func (s *Scheduler) deepAnalysis(ctx context.Context) (complete bool) {
	// singleflight.Do returns shared=true to EVERY caller that received
	// this result once a duplicate joined — including the goroutine
	// that actually executed the callback (Do returns c.dups>0 to the
	// winner, not only to the losers). Guarding the skip WARN on
	// `shared` alone therefore makes the winner that DID the work also
	// log the skip under concurrent Run. Track execution with a local
	// flag set inside the callback: only the winner runs the callback,
	// so `executed` stays false on every loser.
	executed := false
	result, _, shared := s.dedup.Do("deep_analysis", func() (any, error) {
		executed = true
		return s.deepAnalysisCore(ctx), nil
	})
	if shared && !executed {
		slog.Warn("scheduler: deep analysis already in progress, skipping")
	}
	complete, _ = result.(bool)
	return complete
}

// deepAnalysisCore is the actual body of a deep-analysis tick. It
// runs exactly once per singleflight key; overlapping callers share
// its completion via dedup.Do.
func (s *Scheduler) deepAnalysisCore(ctx context.Context) (complete bool) {
	s.broken.Store(false)
	defer func() {
		// Record the run ONLY when this pass fully covered its look-back
		// window. The sweeps run newest-first, so any early exit (cancel,
		// breaker abort, fetch/overflow error, per-section failure) leaves
		// the OLDER end unprocessed; recording then would move the next
		// run's look-back origin past those unswept events and drop them
		// permanently. An unrecorded pass re-sweeps the same window, which
		// is idempotent. The outcome bit is informational: Run reads the
		// record under CountFailed, which considers age alone.
		if complete {
			if err := s.stamp.Record(true); err != nil {
				slog.Warn("last-run stamp write failed", "error", err)
			}
		}
	}()

	// Look back to the previous completed run so no window is missed when
	// DEEP_SCAN_INTERVAL exceeds 24h; floor at 24h so a frequent interval
	// (or no record on first boot) still replays a full recent day. The
	// stamp still holds the PREVIOUS run here because this run is only
	// recorded in the deferred Record above, after the body completes.
	lookback := 24 * time.Hour
	rec, _ := s.stamp.Last()
	if last := rec.Time; !last.IsZero() {
		if since := time.Since(last); since > lookback {
			lookback = since
		}
	}
	// Cap the window (see maxDeepAnalysisLookback) so a long outage or a
	// large interval cannot grow the non-paginated 10 MB fetch without bound.
	if lookback > maxDeepAnalysisLookback {
		lookback = maxDeepAnalysisLookback
	}
	sinceUnix := time.Now().Add(-lookback).Unix()

	usersKnown := s.usersKnown()
	histComplete, unknownUsers := s.processRecentHistory(ctx, sinceUnix)
	addedComplete := s.processRecentlyAdded(ctx, sinceUnix)
	complete = usersKnown && histComplete && addedComplete && !s.broken.Load() && ctx.Err() == nil
	s.metrics.DeepScanFinished(complete, time.Now())

	slog.Info("deep analysis completed",
		"since", time.Unix(sinceUnix, 0).UTC().Format(time.RFC3339),
		"complete", complete,
		"unknown_users", unknownUsers)
	return complete
}

// itemFaults is one pass's per-item read-failure accounting on one path: the
// count its summary line reports, the cause that line names, and the
// reportable failures the Warn budget maxItemFaultWarns bounds. Shared across
// the workers of a pass.
type itemFaults struct {
	cause error
	mu    sync.Mutex
	count int32
	warns int32
}

// record files one failure and returns the level to report it at, Warn while
// the pass is inside its budget and Debug after. A context.Canceled read is a
// graceful stop rather than a fault to page on: it reports at Debug, spends no
// budget, and yields the cause slot to any real fault of the same pass, so a
// shutdown inside a pass neither warns per in-flight item nor takes the cause
// an operator is paged with. It still counts, because the breaker counts it too
// and a count whose cause is nil leaves a degraded pass unexplained at every
// level the default configuration emits.
func (f *itemFaults) record(err error) slog.Level {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count++
	cancelled := errors.Is(err, context.Canceled)
	if f.cause == nil || (!cancelled && errors.Is(f.cause, context.Canceled)) {
		f.cause = err
	}
	if cancelled {
		return slog.LevelDebug
	}
	f.warns++
	if f.warns <= maxItemFaultWarns {
		return slog.LevelWarn
	}
	return slog.LevelDebug
}

// summary returns the failure count and the cause the pass reports, for the
// pass's aggregate line: a real fault in preference to a cancellation, and the
// first of several real faults. The error is nil only when the count is zero.
func (f *itemFaults) summary() (int32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.count, f.cause
}

// processRecentHistory hands each item of the last window of play history
// to the Syncer's Reconcile, across deepAnalysisConcurrency workers. The
// workers share the maxConsecutiveErrors breaker through an atomic counter
// that a success resets; once it trips, every worker stops processing. It
// also returns how many distinct users the pass skipped for having no
// per-user client.
func (s *Scheduler) processRecentHistory(ctx context.Context, sinceUnix int64) (complete bool, unknownUsers int) {
	history, err := s.plex.History(ctx, sinceUnix)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			slog.Debug("scheduler: history fetch cancelled during shutdown", "error", err)
			return false, 0
		}
		slog.Warn("scheduler: failed to fetch history", "error", err)
		return false, 0
	}
	slog.Debug("scheduler: processing recent history",
		"items", len(history))

	work := make(chan plex.HistoryItem)
	var wg sync.WaitGroup
	var consecutiveErrors atomic.Int32
	var faults itemFaults
	// passUnknown holds the distinct unknown userIDs of this pass, shared
	// across workers.
	var passUnknown sync.Map

	for range s.workerCount() {
		wg.Go(func() { s.historyWorker(ctx, work, &consecutiveErrors, &faults, &passUnknown) })
	}
	fedAll, fed := s.feedHistory(ctx, work, history, &consecutiveErrors, &faults)
	close(work)
	wg.Wait()
	// A degraded replay is visible at WARN with the cause the pass reports, a
	// real fault where it has one: counts alone leave whoever is paged unable
	// to tell a rejected per-user token from a deleted item. The ctx.Err()==nil guard keeps
	// in-flight context.Canceled fetches on shutdown from raising a false alarm.
	if n, cause := faults.summary(); n > 0 && ctx.Err() == nil {
		slog.Warn("scheduler: recent-history replay incomplete, some items failed to fetch",
			"failed_items", n, "fed_items", fed, "window_items", len(history), "error", cause)
	}
	// Complete iff every item was fed (breaker did not abort, ctx not
	// cancelled). Scattered per-item fetch failures that did not trip the
	// breaker do NOT block completion — they are the design's accepted
	// skip-and-continue loss, already surfaced by the WARN above.
	passUnknown.Range(func(_, _ any) bool { unknownUsers++; return true })
	return fedAll && ctx.Err() == nil, unknownUsers
}

// historyWorker drains work until it closes, replaying each history
// item via processHistoryItem. It does no further work once the context
// is cancelled (returning) or the shared circuit breaker has tripped
// (continuing to drain so the feeder can finish and close the channel).
func (s *Scheduler) historyWorker(ctx context.Context, work <-chan plex.HistoryItem, consecutiveErrors *atomic.Int32, faults *itemFaults, passUnknown *sync.Map) {
	for item := range work {
		if ctx.Err() != nil {
			return
		}
		if consecutiveErrors.Load() >= maxConsecutiveErrors {
			// Continue draining the channel so the feeder goroutine can
			// exit; do no further work.
			continue
		}
		s.processHistoryItem(ctx, item, consecutiveErrors, faults, passUnknown)
	}
}

// feedHistory pushes episode history items into work, skipping non-episode
// types and ignored libraries so workers are never woken for a no-op, under the
// shared circuit breaker: once maxConsecutiveErrors accumulates without an
// intervening success it logs the abort WARN, carrying the cause when one is
// filed, and stops feeding. Returns how many items it pushed, the denominator
// the failure count is measured against; on an abort the workers drain the last
// pushes without attempting them, so fed bounds the attempts rather than
// counting them.
func (s *Scheduler) feedHistory(
	ctx context.Context,
	work chan<- plex.HistoryItem,
	history []plex.HistoryItem,
	consecutiveErrors *atomic.Int32,
	faults *itemFaults,
) (fedAll bool, fed int) {
	for _, item := range history {
		if ctx.Err() != nil {
			return false, fed
		}
		if n := consecutiveErrors.Load(); n >= maxConsecutiveErrors {
			// error=<nil> reads as "cause unknown", so the key is omitted
			// instead: the breaker counts what faults counts, so a trip has one.
			abort := []any{"consecutive_errors", n}
			if _, cause := faults.summary(); cause != nil {
				abort = append(abort, "error", cause)
			}
			slog.Warn("scheduler: aborting history processing after consecutive failures", abort...)
			return false, fed
		}
		if item.Type != plex.TypeEpisode {
			continue
		}
		if s.cfg.Ignore != nil && s.cfg.Ignore.IgnoreLibrary(item.LibraryTitle) {
			continue
		}
		select {
		case work <- item:
			fed++
		case <-ctx.Done():
			return false, fed
		}
	}
	return true, fed
}

// processHistoryItem replays one history item: it fetches the episode
// through the user's client, to resolve its show and season, and hands it
// to the Syncer's Reconcile. Success resets the shared error counter; a
// fetch failure is recorded, which both the breaker and the pass summary read.
func (s *Scheduler) processHistoryItem(
	ctx context.Context,
	item plex.HistoryItem,
	consecutiveErrors *atomic.Int32,
	faults *itemFaults,
	passUnknown *sync.Map,
) {
	userID := strconv.Itoa(int(item.AccountID))
	userClient := s.userClient(userID)
	if userClient == nil {
		passUnknown.Store(userID, struct{}{})
		if _, logged := s.loggedUnknownUsers.LoadOrStore(userID, struct{}{}); !logged {
			slog.Warn("scheduler: no per-user client, skipping history item",
				"user", userID)
		}
		return
	}
	ep, fetchErr := userClient.Episode(ctx, plex.RatingKey(item.RatingKey))
	if fetchErr != nil {
		consecutiveErrors.Add(1)
		slog.Log(ctx, faults.record(fetchErr), "scheduler: skipping history item, fetch failed",
			"key", textsafe.SanitizeSingleLine(item.RatingKey), "user", userID, "error", fetchErr)
		return
	}
	consecutiveErrors.Store(0)
	err := s.sync.Reconcile(ctx, userID, ep, "scheduler")
	if errors.Is(err, ignore.ErrUnread) {
		// Not for the breaker: Plex answers, and one show must not end the replay.
		// The pass is not complete, so the next one asks again.
		s.broken.Store(true)
		slog.Log(ctx, faults.record(err), "scheduler: skipping history item, fetch failed",
			"key", textsafe.SanitizeSingleLine(item.RatingKey), "user", userID, "error", err)
		return
	}
	if err != nil {
		s.broken.Store(true)
		slog.Debug("scheduler: history replay stopped", "user", userID, "error", err)
	}
}

// processRecentlyAdded applies language settings to recently added
// episodes for all users. Fans episodes out across the same bounded
// worker pool as processRecentHistory. With seeding off it
// fetches nothing and reports the sweep complete.
func (s *Scheduler) processRecentlyAdded(ctx context.Context, sinceUnix int64) bool {
	if !s.sync.SeedsNewEpisodes() {
		slog.Debug("scheduler: seeding new episodes is off, skipping recently added episodes")
		return true
	}
	sections, err := s.plex.ShowSections(ctx)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			slog.Debug("scheduler: sections fetch cancelled during shutdown", "error", err)
			return false
		}
		slog.Warn("scheduler: failed to fetch sections", "error", err)
		return false
	}
	slog.Debug("scheduler: scanning recently added episodes",
		"sections", len(sections))

	// Fan episodes across the worker pool. The feeder iterates sections
	// sequentially (one HTTP call per section to RecentlyAdded) but
	// pushes individual episodes into the work channel so per-episode
	// processing runs concurrently.
	work := make(chan streams.Episode)
	var wg sync.WaitGroup
	var tally sweepTally

	for range s.workerCount() {
		wg.Go(func() { s.recentlyAddedWorker(ctx, work, &tally) })
	}
	fedAll, fed := s.feedRecentlyAdded(ctx, work, sections, sinceUnix)
	close(work)
	wg.Wait()
	if failed, cause := tally.faults.summary(); failed > 0 && ctx.Err() == nil {
		slog.Warn("scheduler: recently-added sweep incomplete, some episodes failed to fetch",
			"failed_items", failed, "fed_items", fed, "error", cause)
	}
	// Complete iff every non-ignored section was fed AND the sweep read at
	// least one episode it fed: a pass that read none of them did none of
	// its work, and the deadman alert reads this field. Scattered failures
	// beside a success do not block completion, as in the history replay.
	readSomething := fed == 0 || tally.read.Load() > 0
	return fedAll && readSomething && ctx.Err() == nil
}

// sweepTally is one recently-added pass's shared item accounting: the per-item
// read faults its summary reports, and the reads that succeeded, which the pass
// verdict needs because a worker that returned on a cancelled context leaves
// a fed item neither.
type sweepTally struct {
	faults itemFaults
	read   atomic.Int32
}

func (t *sweepTally) success() { t.read.Add(1) }

// recentlyAddedWorker drains work until it closes, handling each
// recently-added episode for all users. A failed metadata read feeds the pass
// accounting, which the pass verdict and the aggregate summary read. Returns
// promptly once the context is cancelled.
func (s *Scheduler) recentlyAddedWorker(ctx context.Context, work <-chan streams.Episode, tally *sweepTally) {
	for ep := range work {
		if ctx.Err() != nil {
			return
		}
		if s.processRecentlyAddedEpisode(ctx, &ep, &tally.faults) {
			tally.success()
		}
	}
}

// feedRecentlyAdded iterates sections sequentially (one RecentlyAdded
// fetch per non-ignored section) and pushes each returned episode into
// work for the pool, returning how many it pushed. Preserves the earlier
// skip rules (ignored libraries, per-section fetch-failure skip) and the
// section/episode ordering. Per-item failures never stop it: the sweep's
// contract is to visit every section, so a run of failed reads is reported
// rather than acted on.
func (s *Scheduler) feedRecentlyAdded(ctx context.Context, work chan<- streams.Episode, sections []plex.Section, sinceUnix int64) (fedAll bool, fed int) {
	var total, failed int
	for _, section := range sections {
		if ctx.Err() != nil {
			return false, fed
		}
		if s.cfg.Ignore != nil && s.cfg.Ignore.IgnoreLibrary(section.Title) {
			continue
		}
		total++
		episodes, err := s.plex.RecentlyAdded(ctx, plex.RatingKey(section.Key), sinceUnix)
		if err != nil {
			failed++
			slog.Debug("scheduler: failed to fetch recently added",
				"section", textsafe.SanitizeSingleLine(section.Title), "error", err)
			continue
		}
		pushed, ok := feedEpisodes(ctx, work, episodes)
		fed += pushed
		if !ok {
			return false, fed
		}
	}
	if failed > 0 && ctx.Err() == nil {
		slog.Warn("scheduler: recently-added sweep incomplete, some sections failed to fetch",
			"failed_sections", failed, "total_sections", total)
	}
	// A per-section fetch failure leaves that section's window unswept, so
	// the pass is incomplete even though the loop ran to the end.
	return failed == 0 && ctx.Err() == nil, fed
}

// feedEpisodes pushes every episode into work in order, returning how many
// it pushed and whether it pushed them all. It stops early only when ctx is
// cancelled, which signals the caller to stop the sweep.
func feedEpisodes(ctx context.Context, work chan<- streams.Episode, episodes []streams.Episode) (int, bool) {
	for i := range episodes {
		select {
		case work <- episodes[i]:
		case <-ctx.Done():
			return i, false
		}
	}
	return len(episodes), true
}

// processRecentlyAddedEpisode seeds one recently added episode for every
// user, from the admin reader's copy of it. Reports false when that read
// failed, which the pass counts: an answer without the episode says nothing
// about it, so the sweep neither seeds it nor concludes it is gone.
func (s *Scheduler) processRecentlyAddedEpisode(ctx context.Context, ep *streams.Episode, faults *itemFaults) bool {
	full, fetchErr := s.plex.Episode(ctx, plex.RatingKey(ep.RatingKey))
	if fetchErr != nil {
		// The section listing of this same pass returned the episode, so a read
		// that cannot produce it is a fault the default level must carry.
		slog.Log(ctx, faults.record(fetchErr), "scheduler: failed to fetch recently added episode, not seeded",
			"key", textsafe.SanitizeSingleLine(ep.RatingKey), "error", fetchErr)
		return false
	}
	if s.cfg.Ignore != nil {
		skip, err := s.cfg.Ignore.ShouldSkipEpisode(ctx, full)
		if err != nil {
			s.broken.Store(true)
			slog.Log(ctx, faults.record(err), "scheduler: failed to fetch recently added episode, not seeded",
				"key", textsafe.SanitizeSingleLine(ep.RatingKey), "error", err)
			return false
		}
		if skip {
			return true
		}
	}

	// Marked only after the fetch and the ignore check, so a failed fetch is
	// retried on the next pass; Mark lets one worker through.
	if !s.seeded.Mark(ep.RatingKey) {
		return true
	}

	slog.Info("scheduler: processing recently added episode",
		"episode", ep.ShortName())

	if err := s.sync.SeedEpisode(ctx, full, "scheduler"); err != nil {
		s.broken.Store(true)
		s.seeded.Forget(ep.RatingKey)
	}
	return true
}
