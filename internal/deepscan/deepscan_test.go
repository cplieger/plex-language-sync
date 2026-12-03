package deepscan

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/scheduler/v2"
	"github.com/cplieger/go/slogx/capture"
	"github.com/cplieger/go/textsafe"
	"github.com/cplieger/plex-language-sync/internal/ignore"
	"github.com/cplieger/plex-language-sync/internal/obs"
	"github.com/cplieger/plex-language-sync/internal/plex"
	"github.com/cplieger/plex-language-sync/internal/streams"
	"github.com/cplieger/plex-language-sync/internal/testsupport/fakeapi"
	"github.com/cplieger/plex-language-sync/internal/testsupport/metrictest"
)

// ---------------------------------------------------------------------------
// Fakes
// ---------------------------------------------------------------------------

// testStamp returns a Stamp backed by a fresh temp-dir file with no record:
// the "never run" state.
func testStamp(t *testing.T) *scheduler.Stamp {
	t.Helper()
	return scheduler.NewStamp(filepath.Join(t.TempDir(), "last-run"))
}

// stampAt returns a Stamp seeded with a completed run dated at. Record always
// stamps the current time, so backdating writes the file format directly.
func stampAt(t *testing.T, at time.Time) *scheduler.Stamp {
	t.Helper()
	path := filepath.Join(t.TempDir(), "last-run")
	line := at.UTC().Format(time.RFC3339Nano) + " ok\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatalf("seed stamp: %v", err)
	}
	return scheduler.NewStamp(path)
}

// stampTime returns the recorded run time, or the zero time when no run was
// ever recorded — the same collapse the production look-back read uses.
func stampTime(t *testing.T, st *scheduler.Stamp) time.Time {
	t.Helper()
	rec, _ := st.Last()
	return rec.Time
}

type fakeSyncer struct {
	reconcileCalls atomic.Int64
	seedCalls      atomic.Int64
	seedingOff     bool
}

func (s *fakeSyncer) Reconcile(_ context.Context, _ string, _ *streams.Episode, _ string) error {
	s.reconcileCalls.Add(1)
	return nil
}

func (s *fakeSyncer) SeedEpisode(_ context.Context, _ *streams.Episode, _ string) {
	s.seedCalls.Add(1)
}

func (s *fakeSyncer) SeedsNewEpisodes() bool { return !s.seedingOff }

// fakeIgnore is a skipChecker that returns fixed decisions.
// ShouldSkipEpisode defaults to false; set skipEpisode to flip it.
// Libraries holds the set of library titles to skip.
type fakeIgnore struct {
	libraries   map[string]bool
	skipEpisode bool
}

func (f *fakeIgnore) IgnoreLibrary(title string) bool {
	if f == nil {
		return false
	}
	return f.libraries[title]
}

func (f *fakeIgnore) ShouldSkipEpisode(_ context.Context, _ *streams.Episode) bool {
	if f == nil {
		return false
	}
	return f.skipEpisode
}

var _ skipChecker = (*fakeIgnore)(nil)

// ---------------------------------------------------------------------------
// worker pool sizing
// ---------------------------------------------------------------------------

// TestWorkerCount pins the pool-size seam the deterministic tests in this file
// rest on: an unset pool means the production concurrency, and an explicit pool
// means exactly that many workers. A fallback that also swallowed 1 would turn
// every "workers = 1" test here into a concurrent run, where the shared
// consecutive-error counter has no well-defined order — the tests would still
// pass, and would stop testing what they say they test.
func TestWorkerCount(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		workers int
		want    int
	}{
		{"unset falls back to the production pool", 0, deepAnalysisConcurrency},
		{"one means serial", 1, 1},
		{"explicit pool is honoured", 3, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := &Scheduler{workers: tt.workers}
			if got := s.workerCount(); got != tt.want {
				t.Errorf("workerCount() with workers=%d = %d, want %d", tt.workers, got, tt.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// processRecentHistory — circuit breaker
// ---------------------------------------------------------------------------

func TestProcessRecentHistory_CircuitBreakerAbortsAtThreshold(t *testing.T) {
	t.Parallel()
	// Every Episode() call returns an error. With maxConsecutiveErrors=5
	// and deepAnalysisConcurrency=4 workers, once the breaker trips the
	// remaining items drain without calling the Syncer. Because multiple
	// workers race to increment the counter, we give some slack on the
	// exact number of Episode calls but assert that NO Reconcile call
	// ever happened (every fetch fails) AND that we stopped well short
	// of the full list size.
	items := make([]plex.HistoryItem, 100)
	for i := range items {
		items[i] = plex.HistoryItem{
			RatingKey: "ep", Type: "episode",
		}
	}
	plx := &fakeapi.Plex{
		HistoryItems: items,
		EpisodeErr:   errors.New("fetch failed"),
	}
	c := fakeapi.NewCache()
	syncer := &fakeSyncer{}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      c,
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       syncer,
			SaveCache:  nil,
		},
	)

	sched.processRecentHistory(t.Context(), time.Now().Unix())

	if syncer.reconcileCalls.Load() != 0 {
		t.Errorf("Reconcile called %d times on all-fail history; want 0", syncer.reconcileCalls.Load())
	}
	// Breaker trips at maxConsecutiveErrors with deepAnalysisConcurrency
	// workers draining remaining items. The total Episode() calls are
	// bounded by (breaker threshold + in-flight workers) but can drift
	// slightly under concurrency; assert a generous upper bound well
	// below the full 100.
	calls := plx.Calls.Load()
	if calls > int64(maxConsecutiveErrors+2*deepAnalysisConcurrency) {
		t.Errorf("Episode called %d times; circuit breaker should have aborted earlier (threshold ~= %d + %d)",
			calls, maxConsecutiveErrors, deepAnalysisConcurrency)
	}
	if calls == 100 {
		t.Errorf("Episode called %d times (full list); breaker did not trip", calls)
	}
}

func TestProcessRecentHistory_SuccessResetsBreaker(t *testing.T) {
	t.Parallel()
	// Strictly alternating success/failure items: every failure is
	// immediately followed by a success that resets the consecutive-
	// error counter, so the breaker must never trip and all items are
	// processed.
	//
	// The pool is pinned to a single worker below so processing is
	// serial and the assertion is exact. With the default 4-worker pool
	// the shared atomic counter has no well-defined "consecutive" order:
	// a burst of failures can transiently spike it to the threshold
	// before an interleaved success resets it, tripping the breaker
	// nondeterministically under -race. The concurrent trip path is
	// covered by TestProcessRecentHistory_CircuitBreakerAbortsAtThreshold;
	// here we isolate and deterministically verify the reset semantics.
	items := make([]plex.HistoryItem, 50)
	episodeByKey := make(map[string]*streams.Episode, len(items))
	for i := range items {
		key := "ep" + strconv.Itoa(i)
		items[i] = plex.HistoryItem{RatingKey: key, Type: "episode"}
		if i%2 == 0 { // every other item resolves
			episodeByKey[key] = &streams.Episode{RatingKey: key}
		}
	}
	plx := &fakeapi.Plex{HistoryItems: items, EpisodeByKey: episodeByKey}
	c := fakeapi.NewCache()
	syncer := &fakeSyncer{}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      c,
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       syncer,
			SaveCache:  nil,
		},
	)
	sched.workers = 1 // serial run -> deterministic breaker-reset semantics

	sched.processRecentHistory(t.Context(), time.Now().Unix())

	// plx.Calls counts every fake Plex method call: the single History
	// fetch at the top of processRecentHistory plus one Episode fetch
	// per item. All items must be fetched — the breaker never trips.
	if got, want := plx.Calls.Load(), int64(len(items)+1); got != want {
		t.Errorf("Plex called %d times; want %d (1 History + %d Episode fetches; breaker must not trip)", got, want, len(items))
	}
	if got, want := syncer.reconcileCalls.Load(), int64(len(episodeByKey)); got != want {
		t.Errorf("Reconcile called %d times; want %d (one per resolved episode)", got, want)
	}
}

// TestHistoryWorker_TrippedBreakerDrainsWithoutFetching pins the worker's half
// of the circuit breaker. Once the shared counter has REACHED the threshold, a
// worker still holding queued items empties the queue without doing any work,
// which is what lets a feeder blocked on a send finish and close the channel.
// Driving the worker directly is what makes the threshold exact: in a full pass
// the feeder carries the same guard on the same counter, so which side of the
// boundary a queued item lands on is a race.
func TestHistoryWorker_TrippedBreakerDrainsWithoutFetching(t *testing.T) {
	t.Parallel()
	plx := &fakeapi.Plex{EpisodeErr: errors.New("fetch failed")}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       &fakeSyncer{},
			SaveCache:  nil,
		},
	)

	work := make(chan plex.HistoryItem, 2)
	work <- plex.HistoryItem{AccountID: 1, RatingKey: "1", Type: plex.TypeEpisode}
	work <- plex.HistoryItem{AccountID: 1, RatingKey: "2", Type: plex.TypeEpisode}
	close(work)

	var consecutiveErrors atomic.Int32
	var faults itemFaults
	consecutiveErrors.Store(maxConsecutiveErrors) // the breaker has just tripped
	var unknownUsers sync.Map

	sched.historyWorker(t.Context(), work, &consecutiveErrors, &faults, &unknownUsers)

	if got := plx.Calls.Load(); got != 0 {
		t.Errorf("historyWorker made %d Plex calls with the counter at the %d-error threshold; want 0 (drain, do not work)",
			got, maxConsecutiveErrors)
	}
	if got := len(work); got != 0 {
		t.Errorf("historyWorker left %d items queued; want 0 (the drain is what releases the feeder)", got)
	}
	if got, _ := faults.summary(); got != 0 {
		t.Errorf("recorded faults = %d after a drain-only pass; want 0 (no fetch was attempted, so nothing failed)", got)
	}
}

// ---------------------------------------------------------------------------
// processRecentlyAddedEpisode — dedup + skip
// ---------------------------------------------------------------------------

func TestProcessRecentlyAddedEpisode_DedupSkipsProcessed(t *testing.T) {
	t.Parallel()
	plx := &fakeapi.Plex{
		EpisodeByKey: map[string]*streams.Episode{
			"100": {RatingKey: "100", GrandparentRatingKey: "42"},
		},
	}
	c := fakeapi.NewCache()
	c.MarkProcessed("scheduler:100")
	syncer := &fakeSyncer{}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      c,
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       syncer,
			SaveCache:  nil,
		},
	)
	ep := &streams.Episode{RatingKey: "100"}
	sched.processRecentlyAddedEpisode(t.Context(), ep, &itemFaults{})
	// Dedup marks on success (after the fetch), so a fetch DOES occur on an
	// already-deduped key (a redundant idempotent read); the guarantee is
	// "not PROCESSED", not "not fetched". The CheckAndMark guard still skips
	// the per-user processing.
	if syncer.seedCalls.Load() != 0 {
		t.Errorf("SeedEpisode called %d times on deduped key; want 0", syncer.seedCalls.Load())
	}
}

// A transient (non-NotFound) fetch failure must NOT mark the dedup key, so a
// later pass retries instead of suppressing the episode for the dedup window.
// Pre-fix the key was marked before the fetch, permanently skipping a
// transiently-failing episode until the window expired.
func TestProcessRecentlyAddedEpisode_TransientFetchFailureRetries(t *testing.T) {
	t.Parallel()
	plx := &fakeapi.Plex{
		EpisodeErr: errors.New("plex 500"),
		EpisodeByKey: map[string]*streams.Episode{
			"100": {RatingKey: "100", GrandparentRatingKey: "42"},
		},
	}
	c := fakeapi.NewCache()
	syncer := &fakeSyncer{}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      c,
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       syncer,
			SaveCache:  nil,
		},
	)
	ep := &streams.Episode{RatingKey: "100"}

	// First pass: fetch fails transiently → not processed, key left unmarked.
	sched.processRecentlyAddedEpisode(t.Context(), ep, &itemFaults{})
	if syncer.seedCalls.Load() != 0 {
		t.Fatalf("processed despite a fetch failure; want 0")
	}

	// Recover: the key was never marked, so the retry processes the episode.
	plx.EpisodeErr = nil
	sched.processRecentlyAddedEpisode(t.Context(), ep, &itemFaults{})
	if got := syncer.seedCalls.Load(); got != 1 {
		t.Errorf("retry after transient failure processed %d times; want 1 (key must not have been marked on failure)", got)
	}
}

func TestProcessRecentlyAddedEpisode_SkipsIgnoredShow(t *testing.T) {
	t.Parallel()
	plx := &fakeapi.Plex{
		EpisodeByKey: map[string]*streams.Episode{
			"100": {RatingKey: "100", GrandparentRatingKey: "42"},
		},
	}
	c := fakeapi.NewCache()
	syncer := &fakeSyncer{}
	sched := New(
		Config{Enable: true, Ignore: &fakeIgnore{skipEpisode: true}},
		&Deps{
			Plex:       plx,
			Cache:      c,
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       syncer,
			SaveCache:  nil,
		},
	)
	ep := &streams.Episode{RatingKey: "100", GrandparentRatingKey: "42"}
	sched.processRecentlyAddedEpisode(t.Context(), ep, &itemFaults{})
	if syncer.seedCalls.Load() != 0 {
		t.Errorf("SeedEpisode called when show should have been skipped")
	}
}

func TestProcessRecentlyAddedEpisode_HappyPathDelegates(t *testing.T) {
	t.Parallel()
	plx := &fakeapi.Plex{
		EpisodeByKey: map[string]*streams.Episode{
			"100": {RatingKey: "100", GrandparentRatingKey: "42"},
		},
	}
	c := fakeapi.NewCache()
	syncer := &fakeSyncer{}
	sched := New(
		Config{Enable: true, Ignore: &fakeIgnore{skipEpisode: false}},
		&Deps{
			Plex:       plx,
			Cache:      c,
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       syncer,
			SaveCache:  nil,
		},
	)
	ep := &streams.Episode{RatingKey: "100", GrandparentRatingKey: "42"}
	sched.processRecentlyAddedEpisode(t.Context(), ep, &itemFaults{})
	if syncer.seedCalls.Load() != 1 {
		t.Errorf("SeedEpisode called %d times; want 1", syncer.seedCalls.Load())
	}
}

// ---------------------------------------------------------------------------
// processRecentlyAdded — worker pool distributes sections' episodes
// ---------------------------------------------------------------------------

func TestProcessRecentlyAdded_FansOutAcrossSections(t *testing.T) {
	t.Parallel()
	plx := &fakeapi.Plex{
		Sections: []plex.Section{
			{Key: "1", Title: "TV"},
			{Key: "2", Title: "Anime"},
		},
		RecentlyAddedBySec: map[string][]streams.Episode{
			"1": {{RatingKey: "101"}, {RatingKey: "102"}},
			"2": {{RatingKey: "201"}},
		},
		EpisodeByKey: map[string]*streams.Episode{
			"101": {RatingKey: "101"},
			"102": {RatingKey: "102"},
			"201": {RatingKey: "201"},
		},
	}
	c := fakeapi.NewCache()
	syncer := &fakeSyncer{}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      c,
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       syncer,
			SaveCache:  nil,
		},
	)
	sched.processRecentlyAdded(t.Context(), time.Now().Unix())
	if syncer.seedCalls.Load() != 3 {
		t.Errorf("SeedEpisode called %d times; want 3 (one per episode)", syncer.seedCalls.Load())
	}
}

func TestProcessRecentlyAdded_HonorsIgnoreLibraries(t *testing.T) {
	t.Parallel()
	plx := &fakeapi.Plex{
		Sections: []plex.Section{
			{Key: "1", Title: "Kids"},
			{Key: "2", Title: "TV"},
		},
		RecentlyAddedBySec: map[string][]streams.Episode{
			"1": {{RatingKey: "101"}}, // ignored
			"2": {{RatingKey: "201"}},
		},
		EpisodeByKey: map[string]*streams.Episode{
			"201": {RatingKey: "201"},
		},
	}
	c := fakeapi.NewCache()
	syncer := &fakeSyncer{}
	sched := New(
		Config{Enable: true, Ignore: ignore.New(ignore.Config{Libraries: []string{"Kids"}})},
		&Deps{
			Plex:       plx,
			Cache:      c,
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       syncer,
			SaveCache:  nil,
		},
	)
	sched.processRecentlyAdded(t.Context(), time.Now().Unix())
	if syncer.seedCalls.Load() != 1 {
		t.Errorf("SeedEpisode called %d times; want 1 (Kids section ignored)", syncer.seedCalls.Load())
	}
}

// ---------------------------------------------------------------------------
// deepAnalysisCore — persistence (last-run stamp + cache flush)
// ---------------------------------------------------------------------------

// TestDeepAnalysisCore_SetsLastRunAndFlushesCache pins the deferred persistence in
// deepAnalysisCore: it records the last-run stamp (the documented cold-restart
// idempotency guard) and flushes the cache exactly once via saveCache. A nil
// saveCache must be a no-op, not a panic.
func TestDeepAnalysisCore_SetsLastRunAndFlushesCache(t *testing.T) {
	t.Parallel()
	plx := &fakeapi.Plex{}
	st := testStamp(t)
	if _, known := st.Last(); known {
		t.Fatal("precondition: fresh stamp must report no recorded run")
	}
	var saveCalls atomic.Int64
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			Stamp:      st,
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       &fakeSyncer{},
			SaveCache:  func() error { saveCalls.Add(1); return nil },
		},
	)

	sched.deepAnalysisCore(t.Context())

	if _, known := st.Last(); !known {
		t.Error("deepAnalysisCore did not record the last-run stamp")
	}
	if got := saveCalls.Load(); got != 1 {
		t.Errorf("saveCache called %d times; want 1", got)
	}

	// A nil saveCache must not panic.
	schedNilSave := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			Stamp:      testStamp(t),
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       &fakeSyncer{},
			SaveCache:  nil,
		},
	)
	schedNilSave.deepAnalysisCore(t.Context())
}

// ---------------------------------------------------------------------------
// Run — enable gate + initial-run decision (timing-bound loop excluded)
// ---------------------------------------------------------------------------

// TestRun_DisabledReturnsImmediately verifies the Enable=false short-circuit:
// Run must return without touching Plex or the cache.
func TestRun_DisabledReturnsImmediately(t *testing.T) {
	t.Parallel()
	plx := &fakeapi.Plex{}
	sched := New(
		Config{Enable: false},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			Stamp:      testStamp(t),
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       &fakeSyncer{},
			SaveCache:  nil,
		},
	)
	sched.Run(t.Context())
	if plx.Calls.Load() != 0 {
		t.Errorf("Run(disabled) made %d Plex calls; want 0", plx.Calls.Load())
	}
}

// TestRun_NonPositiveIntervalIsDisabled pins the interval half of the enable
// gate. The Enable=false test above short-circuits before the interval is ever
// read, so nothing else covers a configured-but-unusable interval: without this
// gate a zero period reaches the scheduling loop, where the meaning of "every
// 0" is whatever the loop happens to do with it.
func TestRun_NonPositiveIntervalIsDisabled(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		interval time.Duration
	}{
		{"zero", 0},
		{"negative", -time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			plx := &fakeapi.Plex{}
			sched := New(
				Config{Enable: true, Interval: tt.interval},
				&Deps{
					Plex:       plx,
					Cache:      fakeapi.NewCache(),
					Stamp:      testStamp(t),
					UserClient: func(_ string) EpisodeReader { return plx },
					Sync:       &fakeSyncer{},
					SaveCache:  nil,
				},
			)
			sched.Run(t.Context())
			if got := plx.Calls.Load(); got != 0 {
				t.Errorf("Run(Enable=true, Interval=%v) made %d Plex calls; want 0 (a non-positive interval disables the scheduler)",
					tt.interval, got)
			}
		})
	}
}

// TestRun_RunsInitialAnalysisWhenNeverRun verifies the "run immediately when the
// last-run record is absent" branch. A pre-cancelled context makes the scheduling
// loop return as soon as the initial pass is dispatched, so the timer wait
// (timing-bound, intentionally untested) is never entered. Because the initial
// pass therefore runs under an already-cancelled ctx, the h-f1 watermark-on-cancel
// guard means it does NOT record the run; the proof that the initial
// branch fired is the Plex History + ShowSections queries below (fetched at the
// top of the pass before any ctx short-circuit). Recording on a COMPLETED
// pass is pinned separately by
// TestDeepAnalysisCore_CancelledPassLeavesWatermarkUnchanged.
func TestRun_RunsInitialAnalysisWhenNeverRun(t *testing.T) {
	t.Parallel()
	plx := &fakeapi.Plex{}
	sched := New(
		Config{Enable: true, Interval: 24 * time.Hour},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			Stamp:      testStamp(t), // no record -> initial pass should fire
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       &fakeSyncer{},
			SaveCache:  nil,
		},
	)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // loop returns on ctx.Done() right after the initial pass
	sched.Run(ctx)

	names := plx.CallNames()
	var sawHistory, sawSections bool
	for _, n := range names {
		if n == "History" {
			sawHistory = true
		}
		if n == "ShowSections" {
			sawSections = true
		}
	}
	if !sawHistory || !sawSections {
		t.Errorf("initial pass did not query Plex (calls=%v); want History and ShowSections", names)
	}
}

// TestRun_InitialPassDecisionFromStamp pins Run's initial-pass gate
// (stamp.Due(Interval, now, CountFailed)). The other Run tests cover only the
// disabled short-circuit and the no-record arm; neither stages an existing
// record, so the documented cold-restart idempotency guard (a record newer
// than one interval must NOT double-run the analysis on restart) and its
// stale-record catch-up companion have no coverage -- and are not covered
// transitively, since the deepAnalysisCore-level tests call deepAnalysisCore
// directly and bypass this gate. A pre-cancelled context makes Run return on
// ctx.Done() right after the gate, so the timing-bound ticker loop is never
// entered (the technique TestRun_RunsInitialAnalysisWhenNeverRun uses).
func TestRun_InitialPassDecisionFromStamp(t *testing.T) {
	t.Parallel()
	t.Run("recent record skips the initial pass", func(t *testing.T) {
		t.Parallel()
		plx := &fakeapi.Plex{}
		st := testStamp(t)
		if err := st.Record(true); err != nil { // ran within the last interval
			t.Fatalf("seed stamp: %v", err)
		}
		sched := New(
			Config{Enable: true, Interval: 24 * time.Hour},
			&Deps{
				Plex:       plx,
				Cache:      fakeapi.NewCache(),
				Stamp:      st,
				UserClient: func(_ string) EpisodeReader { return plx },
				Sync:       &fakeSyncer{},
				SaveCache:  nil,
			},
		)
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // pre-cancelled on purpose; Background, not t.Context()
		sched.Run(ctx)
		if got := plx.Calls.Load(); got != 0 {
			t.Errorf("Run made %d Plex calls with a recent last-run record; want 0 (the cold-restart guard must skip the initial pass, not re-run a full sweep)", got)
		}
	})
	t.Run("stale record runs a catch-up pass", func(t *testing.T) {
		t.Parallel()
		plx := &fakeapi.Plex{}
		st := stampAt(t, time.Now().Add(-72*time.Hour)) // older than the 24h interval
		sched := New(
			Config{Enable: true, Interval: 24 * time.Hour},
			&Deps{
				Plex:       plx,
				Cache:      fakeapi.NewCache(),
				Stamp:      st,
				UserClient: func(_ string) EpisodeReader { return plx },
				Sync:       &fakeSyncer{},
				SaveCache:  nil,
			},
		)
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // pre-cancelled on purpose; Background, not t.Context()
		sched.Run(ctx)
		names := plx.CallNames()
		var sawHistory, sawSections bool
		for _, n := range names {
			if n == "History" {
				sawHistory = true
			}
			if n == "ShowSections" {
				sawSections = true
			}
		}
		if !sawHistory || !sawSections {
			t.Errorf("stale record did not trigger a catch-up pass (calls=%v); want History and ShowSections", names)
		}
	})
}

// countingBeater counts liveness beats.
type countingBeater struct{ n atomic.Int32 }

func (b *countingBeater) Beat() { b.n.Add(1) }

// beatSnapshotPlex records how many beats had landed when the pass first read
// Plex.
type beatSnapshotPlex struct {
	*fakeapi.Plex
	beats     *countingBeater
	atHistory atomic.Int32
}

func (p *beatSnapshotPlex) History(ctx context.Context, since int64) ([]plex.HistoryItem, error) {
	p.atHistory.Store(p.beats.n.Load())
	return p.Plex.History(ctx, since)
}

// The deep-scan loop beats when it starts and as each pass starts and ends, so
// a pass that never returns stops the beats; a disabled loop never beats.
func TestRun_BeatsItsLivenessAroundEachPass(t *testing.T) {
	t.Parallel()
	newSched := func(cfg Config, beats *countingBeater) (*Scheduler, *beatSnapshotPlex) {
		plx := &beatSnapshotPlex{Plex: &fakeapi.Plex{}, beats: beats}
		return New(cfg, &Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			Stamp:      testStamp(t),
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       &fakeSyncer{},
			Liveness:   beats,
		}), plx
	}
	t.Run("enabled", func(t *testing.T) {
		t.Parallel()
		beats := &countingBeater{}
		sched, plx := newSched(Config{Enable: true, Interval: 24 * time.Hour}, beats)
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // pre-cancelled on purpose: Run returns after the initial pass
		sched.Run(ctx)
		if got := plx.atHistory.Load(); got != 2 {
			t.Errorf("beats before the pass read Plex = %d, want 2 (loop start and pass start)", got)
		}
		if got := beats.n.Load(); got != 3 {
			t.Errorf("beats after one pass = %d, want 3 (loop start, pass start, pass end)", got)
		}
	})
	t.Run("disabled", func(t *testing.T) {
		t.Parallel()
		beats := &countingBeater{}
		sched, _ := newSched(Config{Enable: false, Interval: 24 * time.Hour}, beats)
		sched.Run(t.Context())
		if got := beats.n.Load(); got != 0 {
			t.Errorf("a disabled deep scan beat %d times, want 0", got)
		}
	})
}

// ---------------------------------------------------------------------------
// deep-analysis fetch-error branches — WARN keys
// ---------------------------------------------------------------------------

// captureSlog redirects the default slog logger to a buffer for the duration of
// fn and returns everything logged, restoring the previous logger afterward.
// Tests using it must not be parallel (the default logger is process-global).
func captureSlog(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	capture.SwapDefault(t, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	fn()
	return buf.String()
}

// fetchErrPlex wraps fakeapi.Plex and forces History or ShowSections to fail,
// exercising the two fetch-error branches the base fake (no History/ShowSections
// error fields) cannot reach.
type fetchErrPlex struct {
	*fakeapi.Plex
	historyErr  error
	sectionsErr error
}

func (p *fetchErrPlex) History(ctx context.Context, since int64) ([]plex.HistoryItem, error) {
	if p.historyErr != nil {
		return nil, p.historyErr
	}
	return p.Plex.History(ctx, since)
}

func (p *fetchErrPlex) ShowSections(ctx context.Context) ([]plex.Section, error) {
	if p.sectionsErr != nil {
		return nil, p.sectionsErr
	}
	return p.Plex.ShowSections(ctx)
}

// TestProcessRecentHistory_HistoryFetchErrorWarnsAndAborts pins the
// WARN key on a history-fetch failure and that no per-item work runs.
func TestProcessRecentHistory_HistoryFetchErrorWarnsAndAborts(t *testing.T) {
	plx := &fetchErrPlex{Plex: &fakeapi.Plex{}, historyErr: errors.New("boom")}
	syncer := &fakeSyncer{}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			UserClient: func(_ string) EpisodeReader { return plx.Plex },
			Sync:       syncer,
			SaveCache:  nil,
		},
	)
	out := captureSlog(t, func() {
		sched.processRecentHistory(t.Context(), time.Now().Unix())
	})
	if !strings.Contains(out, "scheduler: failed to fetch history") {
		t.Errorf("missing inviolate WARN key on history-fetch error; log: %q", out)
	}
	if syncer.reconcileCalls.Load() != 0 {
		t.Errorf("Reconcile called %d times after history-fetch error; want 0", syncer.reconcileCalls.Load())
	}
}

func TestDeepScanHistoryFailureStillSweeps(t *testing.T) {
	t.Parallel()
	base := &fakeapi.Plex{
		Sections:           []plex.Section{{Key: "1", Title: "TV"}},
		RecentlyAddedBySec: map[string][]streams.Episode{"1": {{RatingKey: "2001"}}},
		EpisodeByKey:       map[string]*streams.Episode{"2001": {RatingKey: "2001", GrandparentRatingKey: "1001"}},
	}
	plx := &fetchErrPlex{Plex: base, historyErr: errors.New("boom")}
	syncer := &fakeSyncer{}
	prev := time.Now().Add(-72 * time.Hour)
	st := stampAt(t, prev)
	sched := New(Config{Enable: true}, &Deps{
		Plex: plx, Cache: fakeapi.NewCache(), Stamp: st, Sync: syncer,
		UserClient: func(_ string) EpisodeReader { return base },
	})

	sched.deepAnalysisCore(t.Context())

	if n := syncer.reconcileCalls.Load(); n != 0 {
		t.Errorf("Reconcile called %d times after a failed history fetch, want 0", n)
	}
	if n := syncer.seedCalls.Load(); n != 1 {
		t.Errorf("recently added episodes processed %d times, want 1: the sweep runs without the history", n)
	}
	if got := stampTime(t, st); !got.Equal(prev) {
		t.Errorf("a pass with no history advanced the record to %v, want it left at %v", got.UTC(), prev.UTC())
	}
}

func TestDeepScanSeedingOffWritesNothing(t *testing.T) {
	t.Parallel()
	admin := &fakeapi.Plex{
		Sections:           []plex.Section{{Key: "1", Title: "TV"}},
		RecentlyAddedBySec: map[string][]streams.Episode{"1": {{RatingKey: "2002"}}},
		EpisodeByKey:       map[string]*streams.Episode{"2002": {RatingKey: "2002", GrandparentRatingKey: "1001"}},
		HistoryItems:       []plex.HistoryItem{{RatingKey: "2001", Type: "episode", AccountID: 2}},
	}
	user := &fakeapi.Plex{EpisodeByKey: map[string]*streams.Episode{"2001": {RatingKey: "2001", GrandparentRatingKey: "1001"}}}
	syncer := &fakeSyncer{seedingOff: true}
	prev := time.Now().Add(-72 * time.Hour)
	st := stampAt(t, prev)
	sched := New(Config{Enable: true}, &Deps{
		Plex: admin, Cache: fakeapi.NewCache(), Stamp: st, Sync: syncer,
		UserClient: func(_ string) EpisodeReader { return user },
	})

	sched.deepAnalysisCore(t.Context())

	if got, want := admin.CallNames(), []string{"History"}; !slices.Equal(got, want) {
		t.Errorf("admin requests = %v, want %v: with seeding off the sweep fetches nothing", got, want)
	}
	if n := syncer.seedCalls.Load(); n != 0 {
		t.Errorf("SeedEpisode called %d times with seeding off, want 0", n)
	}
	if n := syncer.reconcileCalls.Load(); n != 1 {
		t.Errorf("Reconcile called %d times, want 1: the history replay runs whatever the seeding switch", n)
	}
	if got := stampTime(t, st); !got.After(prev) {
		t.Errorf("run record = %v, want it advanced past %v: the pass is complete", got.UTC(), prev.UTC())
	}
}

// TestProcessRecentlyAdded_SectionsFetchErrorWarnsAndAborts pins the
// WARN key on a sections-fetch failure and that no episodes are processed.
func TestProcessRecentlyAdded_SectionsFetchErrorWarnsAndAborts(t *testing.T) {
	plx := &fetchErrPlex{Plex: &fakeapi.Plex{}, sectionsErr: errors.New("boom")}
	syncer := &fakeSyncer{}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			UserClient: func(_ string) EpisodeReader { return plx.Plex },
			Sync:       syncer,
			SaveCache:  nil,
		},
	)
	out := captureSlog(t, func() {
		sched.processRecentlyAdded(t.Context(), time.Now().Unix())
	})
	if !strings.Contains(out, "scheduler: failed to fetch sections") {
		t.Errorf("missing inviolate WARN key on sections-fetch error; log: %q", out)
	}
	if syncer.seedCalls.Load() != 0 {
		t.Errorf("SeedEpisode called %d times after sections-fetch error; want 0", syncer.seedCalls.Load())
	}
}

func TestProcessRecentHistory_BreakerAbortLogsInviolateWarn(t *testing.T) {
	items := make([]plex.HistoryItem, 100)
	for i := range items {
		items[i] = plex.HistoryItem{RatingKey: "ep", Type: "episode"}
	}
	plx := &fakeapi.Plex{HistoryItems: items, EpisodeErr: errors.New("fetch failed")}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       &fakeSyncer{},
			SaveCache:  nil,
		},
	)

	out := captureSlog(t, func() {
		sched.processRecentHistory(t.Context(), time.Now().Unix())
	})

	if !strings.Contains(out, "scheduler: aborting history processing after consecutive failures") {
		t.Errorf("missing inviolate breaker-abort WARN key; log: %q", out)
	}
	if !strings.Contains(out, "consecutive_errors=") {
		t.Errorf("breaker-abort WARN must carry the consecutive_errors attribute; log: %q", out)
	}
}

// TestProcessRecentHistory_BreakerAbortNamesItsCause pins that the abort WARN
// carries why the replay gave up and not only how many failures it took, so
// whoever is paged reads the cause on the line that announces the abort.
// Not parallel: captureSlog mutates the process-global default logger.
func TestProcessRecentHistory_BreakerAbortNamesItsCause(t *testing.T) {
	const cause = "401 Unauthorized"
	items := make([]plex.HistoryItem, 100)
	for i := range items {
		items[i] = plex.HistoryItem{RatingKey: strconv.Itoa(i), Type: plex.TypeEpisode}
	}
	plx := &fakeapi.Plex{HistoryItems: items, EpisodeErr: errors.New(cause)}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       &fakeSyncer{},
			SaveCache:  nil,
		},
	)

	out := captureSlog(t, func() {
		sched.processRecentHistory(t.Context(), time.Now().Unix())
	})

	line := logLineWith(t, out, "scheduler: aborting history processing after consecutive failures")
	if !strings.Contains(line, `error="`+cause+`"`) {
		t.Errorf("breaker-abort WARN carries no cause, so the abort is a dead end; line: %q", line)
	}
}

// TestProcessRecentlyAddedEpisode_GenericFetchErrorSkipsSync pins the
// fetch-error contract: a failed Episode() fetch during the
// recently-added sweep must report the failure at WARN, the level the
// default configuration emits, and must NOT call the Syncer (a fetch failure
// must never propagate to a sync write). Not parallel: captureSlog mutates
// the process-global default logger.
func TestProcessRecentlyAddedEpisode_GenericFetchErrorSkipsSync(t *testing.T) {
	plx := &fakeapi.Plex{EpisodeErr: errors.New("boom")}
	c := fakeapi.NewCache()
	syncer := &fakeSyncer{}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      c,
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       syncer,
			SaveCache:  nil,
		},
	)
	ep := &streams.Episode{RatingKey: "100"}
	out := captureSlog(t, func() {
		sched.processRecentlyAddedEpisode(t.Context(), ep, &itemFaults{})
	})
	if syncer.seedCalls.Load() != 0 {
		t.Errorf("SeedEpisode called %d times after fetch error; want 0", syncer.seedCalls.Load())
	}
	if !strings.Contains(out, `level=WARN msg="scheduler: failed to fetch recently added episode, not seeded"`) {
		t.Errorf("a fetch error must be reported at WARN; log: %q", out)
	}
}

// TestProcessRecentlyAddedEpisode_EmptyAnswerSkipsSyncAndLogs pins the
// zero-row contract: an answer carrying no rows says nothing about the
// episode, so the sweep skips it like any other unreadable item AND reports
// it at the level the default configuration emits, where it once stayed
// silent on the belief the episode had vanished. Not parallel: captureSlog
// mutates the process-global default logger.
func TestProcessRecentlyAddedEpisode_EmptyAnswerSkipsSyncAndLogs(t *testing.T) {
	plx := &fakeapi.Plex{} // no EpisodeByKey entry -> Episode returns plex.ErrEmptyAnswer
	c := fakeapi.NewCache()
	syncer := &fakeSyncer{}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      c,
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       syncer,
			SaveCache:  nil,
		},
	)
	ep := &streams.Episode{RatingKey: "404"}
	out := captureSlog(t, func() {
		ok := sched.processRecentlyAddedEpisode(t.Context(), ep, &itemFaults{})
		if ok {
			t.Error("processRecentlyAddedEpisode = true on a zero-row answer, want false so the pass counts the failure")
		}
	})
	if syncer.seedCalls.Load() != 0 {
		t.Errorf("SeedEpisode called %d times after a zero-row answer; want 0", syncer.seedCalls.Load())
	}
	if !strings.Contains(out, `level=WARN msg="scheduler: failed to fetch recently added episode, not seeded"`) {
		t.Errorf("a zero-row answer must be reported at WARN; log: %q", out)
	}
	if strings.Contains(out, "no longer") || strings.Contains(out, "gone") {
		t.Errorf("the report must not claim the episode is absent; log: %q", out)
	}
}

// TestProcessRecentlyAdded_AllZeroRowAnswersIsIncomplete pins the pass
// verdict a zero-row sweep must produce: every episode of the window
// answering with no rows means the sweep did none of its work, so it reports
// complete=false (the field PlexLanguageSyncDeepScanStalled reads) and the
// aggregate WARN carries the counts. Not parallel: captureSlog mutates the
// process-global default logger.
func TestProcessRecentlyAdded_AllZeroRowAnswersIsIncomplete(t *testing.T) {
	var listed []streams.Episode
	for i := range maxConsecutiveErrors + 2 {
		listed = append(listed, streams.Episode{RatingKey: strconv.Itoa(500 + i)})
	}
	// No EpisodeByKey entries, so every by-key read answers with no rows.
	plx := &fakeapi.Plex{
		Sections:           []plex.Section{{Key: "1", Title: "TV"}},
		RecentlyAddedBySec: map[string][]streams.Episode{"1": listed},
	}
	syncer := &fakeSyncer{}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       syncer,
			SaveCache:  nil,
		},
	)

	var complete bool
	out := captureSlog(t, func() {
		complete = sched.processRecentlyAdded(t.Context(), time.Now().Unix())
	})

	if complete {
		t.Error("processRecentlyAdded = true with every episode answering no rows, want false")
	}
	if !strings.Contains(out, "scheduler: recently-added sweep incomplete, some episodes failed to fetch") {
		t.Errorf("missing the aggregate per-item WARN; log: %q", out)
	}
	if syncer.seedCalls.Load() != 0 {
		t.Errorf("SeedEpisode called %d times; want 0", syncer.seedCalls.Load())
	}
}

// TestProcessRecentlyAdded_FailedReadsDoNotStopTheSweep pins the sweep's
// contract against the history replay's: the sweep visits every section it was
// going to visit, however many item reads fail in a row, because a run of
// failures is ordinary (episodes deleted between the section listing and the
// by-key read). A serial pool makes the counts deterministic and puts
// maxConsecutiveErrors failures behind the feeder before the later section is
// reached. Not parallel: captureSlog mutates the process-global default logger.
func TestProcessRecentlyAdded_FailedReadsDoNotStopTheSweep(t *testing.T) {
	// One more than the replay's breaker threshold needs, so a sweep carrying
	// that breaker would stop inside the first section.
	failing := make([]streams.Episode, 0, maxConsecutiveErrors+2)
	for i := range maxConsecutiveErrors + 2 {
		failing = append(failing, streams.Episode{RatingKey: strconv.Itoa(500 + i)})
	}
	sections := []plex.Section{{Key: "1", Title: "TV"}, {Key: "2", Title: "Anime"}}

	t.Run("every section is still read", func(t *testing.T) {
		// No EpisodeByKey entries at all, so every by-key read in both
		// sections answers with no rows.
		plx := &fakeapi.Plex{
			Sections: sections,
			RecentlyAddedBySec: map[string][]streams.Episode{
				"1": failing,
				"2": {{RatingKey: "201"}, {RatingKey: "202"}},
			},
		}
		sched := New(
			Config{Enable: true},
			&Deps{
				Plex:       plx,
				Cache:      fakeapi.NewCache(),
				UserClient: func(_ string) EpisodeReader { return plx },
				Sync:       &fakeSyncer{},
				SaveCache:  nil,
			},
		)
		sched.workers = 1

		var complete bool
		out := captureSlog(t, func() {
			complete = sched.processRecentlyAdded(t.Context(), time.Now().Unix())
		})

		calls := plx.CallNames()
		if !slices.Contains(calls, "RecentlyAdded:2") {
			t.Errorf("the second section was never listed after a run of failed reads; calls: %v", calls)
		}
		for _, key := range []string{"Episode:201", "Episode:202"} {
			if !slices.Contains(calls, key) {
				t.Errorf("%s was never read, so the second section went unswept; calls: %v", key, calls)
			}
		}
		if complete {
			t.Error("processRecentlyAdded = true with every episode answering no rows, want false")
		}
		want := len(failing) + 2
		if !strings.Contains(out, "failed_items="+strconv.Itoa(want)) {
			t.Errorf("aggregate WARN must report failed_items=%d (every item of both sections); log: %q", want, out)
		}
		if !strings.Contains(out, "fed_items="+strconv.Itoa(want)) {
			t.Errorf("aggregate WARN must report fed_items=%d (every item of both sections); log: %q", want, out)
		}
	})

	t.Run("a later section is still seeded", func(t *testing.T) {
		plx := &fakeapi.Plex{
			Sections: sections,
			RecentlyAddedBySec: map[string][]streams.Episode{
				"1": failing,
				"2": {{RatingKey: "301"}},
			},
			EpisodeByKey: map[string]*streams.Episode{"301": {RatingKey: "301"}},
		}
		syncer := &fakeSyncer{}
		sched := New(
			Config{Enable: true},
			&Deps{
				Plex:       plx,
				Cache:      fakeapi.NewCache(),
				UserClient: func(_ string) EpisodeReader { return plx },
				Sync:       syncer,
				SaveCache:  nil,
			},
		)
		sched.workers = 1

		sched.processRecentlyAdded(t.Context(), time.Now().Unix())

		if got := syncer.seedCalls.Load(); got != 1 {
			t.Errorf("SeedEpisode called %d times; want 1 (the readable episode of the later section)", got)
		}
	})
}

// countLogLines returns how many captured lines report msg at level.
func countLogLines(out, level, msg string) int {
	return strings.Count(out, `level=`+level+` msg="`+msg+`"`)
}

// logLineWith returns the first captured line reporting msg, so an assertion
// reads that line's own attributes instead of the whole log.
func logLineWith(t *testing.T, out, msg string) string {
	t.Helper()
	for line := range strings.SplitSeq(out, "\n") {
		if strings.Contains(line, `msg="`+msg+`"`) {
			return line
		}
	}
	t.Fatalf("no log line reports %q; log: %q", msg, out)
	return ""
}

// TestProcessRecentlyAdded_PerItemWarnsAreBoundedOnAFailingWindow pins what a
// dead server's sweep emits: over a window where every by-key read fails, the
// first maxItemFaultWarns failures are reported at WARN, the level the default
// configuration emits, and every later one at DEBUG. Both halves matter — a
// wrong base URL must reach an operator while the pass is still running, and
// the size of the window must not turn into one warning per episode. Not
// parallel: captureSlog mutates the process-global default logger.
func TestProcessRecentlyAdded_PerItemWarnsAreBoundedOnAFailingWindow(t *testing.T) {
	const perSection = 25
	sections := []plex.Section{{Key: "1", Title: "TV"}, {Key: "2", Title: "Anime"}}
	listed := make(map[string][]streams.Episode, len(sections))
	for _, section := range sections {
		eps := make([]streams.Episode, 0, perSection)
		for i := range perSection {
			eps = append(eps, streams.Episode{RatingKey: section.Key + "-" + strconv.Itoa(i)})
		}
		listed[section.Key] = eps
	}
	plx := &fakeapi.Plex{
		Sections:           sections,
		RecentlyAddedBySec: listed,
		EpisodeErr:         errors.New("connect: connection refused"),
	}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       &fakeSyncer{},
			SaveCache:  nil,
		},
	)

	out := captureSlog(t, func() {
		sched.processRecentlyAdded(t.Context(), time.Now().Unix())
	})

	const perItem = "scheduler: failed to fetch recently added episode, not seeded"
	window := perSection * len(sections)
	if got := countLogLines(out, "WARN", perItem); got != maxItemFaultWarns {
		t.Errorf("per-item WARN lines = %d over a %d-episode all-failing window; want %d (the whole pass budget)",
			got, window, maxItemFaultWarns)
	}
	if got, want := countLogLines(out, "DEBUG", perItem), window-maxItemFaultWarns; got != want {
		t.Errorf("per-item DEBUG lines = %d; want %d (every failure past the WARN budget, none dropped)", got, want)
	}
}

// TestProcessRecentlyAdded_DegradedSweepNamesItsCause pins that the sweep's
// aggregate line carries why it degraded and not only how much: with the
// per-item detail bounded, the summary is where an operator reads the cause.
// Not parallel: captureSlog mutates the process-global default logger.
func TestProcessRecentlyAdded_DegradedSweepNamesItsCause(t *testing.T) {
	const cause = "connect: connection refused"
	plx := &fakeapi.Plex{
		Sections:           []plex.Section{{Key: "1", Title: "TV"}},
		RecentlyAddedBySec: map[string][]streams.Episode{"1": {{RatingKey: "500"}, {RatingKey: "501"}}},
		EpisodeErr:         errors.New(cause),
	}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       &fakeSyncer{},
			SaveCache:  nil,
		},
	)

	out := captureSlog(t, func() {
		sched.processRecentlyAdded(t.Context(), time.Now().Unix())
	})

	line := logLineWith(t, out, "scheduler: recently-added sweep incomplete, some episodes failed to fetch")
	if !strings.Contains(line, `error="`+cause+`"`) {
		t.Errorf("aggregate WARN carries no cause, so the counts are a dead end; line: %q", line)
	}
}

// cancelThenFaultPlex wraps fakeapi.Plex and answers its first cancelReads
// Episode calls with context.Canceled and every later one with fault, the seam
// a test needs to tell a shutdown's reads apart from real ones on the same pass.
type cancelThenFaultPlex struct {
	*fakeapi.Plex
	fault       error
	seen        atomic.Int64
	cancelReads int64
}

func (p *cancelThenFaultPlex) Episode(_ context.Context, _ plex.RatingKey) (*streams.Episode, error) {
	if p.seen.Add(1) <= p.cancelReads {
		return nil, context.Canceled
	}
	return nil, p.fault
}

// twoFaultPlex wraps fakeapi.Plex and answers its first Episode call with first
// and every later one with second, the seam a test needs to tell two genuine
// faults of the same pass apart.
type twoFaultPlex struct {
	*fakeapi.Plex
	first  error
	second error
	seen   atomic.Int64
}

func (p *twoFaultPlex) Episode(_ context.Context, _ plex.RatingKey) (*streams.Episode, error) {
	if p.seen.Add(1) == 1 {
		return nil, p.first
	}
	return nil, p.second
}

// TestScheduler_CanceledItemReadIsDebugAndSpendsNoBudget pins the per-item half
// of the shutdown log contract that TestScheduler_ContextCanceledFetchIsDebugNotWarn
// pins for the window fetches: a read failing because the pass was cancelled is
// a graceful stop, so it reports at DEBUG and leaves the pass's WARN budget for
// the faults an operator is paged about. Not parallel: captureSlog mutates the
// process-global default logger.
func TestScheduler_CanceledItemReadIsDebugAndSpendsNoBudget(t *testing.T) {
	t.Run("a cancelled replay read is debug", func(t *testing.T) {
		const perItem = "scheduler: skipping history item, fetch failed"
		items := []plex.HistoryItem{
			{RatingKey: "1", Type: plex.TypeEpisode},
			{RatingKey: "2", Type: plex.TypeEpisode},
			{RatingKey: "3", Type: plex.TypeEpisode},
		}
		plx := &fakeapi.Plex{HistoryItems: items, EpisodeErr: context.Canceled}
		sched := New(
			Config{Enable: true},
			&Deps{
				Plex:       plx,
				Cache:      fakeapi.NewCache(),
				UserClient: func(_ string) EpisodeReader { return plx },
				Sync:       &fakeSyncer{},
				SaveCache:  nil,
			},
		)
		sched.workers = 1

		out := captureSlog(t, func() {
			sched.processRecentHistory(t.Context(), time.Now().Unix())
		})

		if got := countLogLines(out, "WARN", perItem); got != 0 {
			t.Errorf("per-item WARN lines = %d for reads cancelled by a shutdown; want 0; log: %q", got, out)
		}
		if got := countLogLines(out, "DEBUG", perItem); got != len(items) {
			t.Errorf("per-item DEBUG lines = %d; want %d (every cancelled read, none dropped); log: %q", got, len(items), out)
		}
	})

	t.Run("a cancelled sweep read spends no warn budget", func(t *testing.T) {
		const perItem = "scheduler: failed to fetch recently added episode, not seeded"
		const fault = "connect: connection refused"
		const cancelled = int64(maxItemFaultWarns)
		episodes := make([]streams.Episode, 0, 2*maxItemFaultWarns)
		for i := range 2 * maxItemFaultWarns {
			episodes = append(episodes, streams.Episode{RatingKey: strconv.Itoa(i)})
		}
		plx := &cancelThenFaultPlex{
			Plex: &fakeapi.Plex{
				Sections:           []plex.Section{{Key: "1", Title: "TV"}},
				RecentlyAddedBySec: map[string][]streams.Episode{"1": episodes},
			},
			fault:       errors.New(fault),
			cancelReads: cancelled,
		}
		sched := New(
			Config{Enable: true},
			&Deps{
				Plex:       plx,
				Cache:      fakeapi.NewCache(),
				UserClient: func(_ string) EpisodeReader { return plx },
				Sync:       &fakeSyncer{},
				SaveCache:  nil,
			},
		)
		sched.workers = 1 // serial -> the cancelled reads are the first ones

		out := captureSlog(t, func() {
			sched.processRecentlyAdded(t.Context(), time.Now().Unix())
		})

		warns := 0
		for line := range strings.SplitSeq(out, "\n") {
			if !strings.Contains(line, "level=WARN") || !strings.Contains(line, `msg="`+perItem+`"`) {
				continue
			}
			warns++
			if !strings.Contains(line, `error="`+fault+`"`) {
				t.Errorf("a cancelled read took a WARN slot the fault needed; line: %q", line)
			}
		}
		if warns != maxItemFaultWarns {
			t.Errorf("per-item WARN lines = %d; want %d (the whole budget, spent on the faults); log: %q",
				warns, maxItemFaultWarns, out)
		}
	})
}

// TestProcessRecentHistory_CancelledReadCountsAsAFailedItem pins that a read
// reporting context.Canceled while the pass context is still alive reaches the
// pass accounting the breaker shares: both counters answer that error the same
// way, so a replay degraded or aborted by cancelled reads names its cause on a
// line the default configuration emits instead of reporting a count nothing
// explains. Not parallel: captureSlog mutates the process-global default logger.
func TestProcessRecentHistory_CancelledReadCountsAsAFailedItem(t *testing.T) {
	const cancelled = `error="context canceled"`

	newScheduler := func(items []plex.HistoryItem) *Scheduler {
		plx := &fakeapi.Plex{HistoryItems: items, EpisodeErr: context.Canceled}
		sched := New(
			Config{Enable: true},
			&Deps{
				Plex:       plx,
				Cache:      fakeapi.NewCache(),
				UserClient: func(_ string) EpisodeReader { return plx },
				Sync:       &fakeSyncer{},
				SaveCache:  nil,
			},
		)
		sched.workers = 1
		return sched
	}

	t.Run("the aggregate counts and names them", func(t *testing.T) {
		// 3 failures < breaker threshold (5), and one serial worker, so
		// failed_items is deterministic and the feeder never aborts.
		items := []plex.HistoryItem{
			{RatingKey: "1", Type: plex.TypeEpisode},
			{RatingKey: "2", Type: plex.TypeEpisode},
			{RatingKey: "3", Type: plex.TypeEpisode},
		}
		sched := newScheduler(items)

		out := captureSlog(t, func() {
			sched.processRecentHistory(t.Context(), time.Now().Unix())
		})

		line := logLineWith(t, out, "scheduler: recent-history replay incomplete, some items failed to fetch")
		if !strings.Contains(line, "failed_items="+strconv.Itoa(len(items))) {
			t.Errorf("aggregate WARN must count every cancelled read among failed_items (want %d); line: %q",
				len(items), line)
		}
		if !strings.Contains(line, cancelled) {
			t.Errorf("aggregate WARN carries no cause, so the cancelled reads are a dead end; line: %q", line)
		}
	})

	t.Run("the abort names them", func(t *testing.T) {
		items := make([]plex.HistoryItem, 100)
		for i := range items {
			items[i] = plex.HistoryItem{RatingKey: strconv.Itoa(i), Type: plex.TypeEpisode}
		}
		sched := newScheduler(items)

		out := captureSlog(t, func() {
			sched.processRecentHistory(t.Context(), time.Now().Unix())
		})

		line := logLineWith(t, out, "scheduler: aborting history processing after consecutive failures")
		if !strings.Contains(line, cancelled) {
			t.Errorf("breaker-abort WARN carries no cause for the reads that tripped it; line: %q", line)
		}
	})
}

// TestScheduler_MixedPassNamesTheRealFault pins which cause the three lines an
// operator is paged with name when one pass files both a cancelled read and a
// genuine fault: the fault, because a cancellation is the one failure this
// design classifies as not worth paging about, so letting it hold the cause
// slot leaves the failure that degraded the pass on the per-item lines alone.
// A second genuine fault does not move the cause either, so the line names the
// same error for the whole pass.
// Not parallel: captureSlog mutates the process-global default logger.
func TestScheduler_MixedPassNamesTheRealFault(t *testing.T) {
	const fault = "connect: connection refused"

	t.Run("the sweep aggregate names the fault", func(t *testing.T) {
		episodes := make([]streams.Episode, 0, 2*maxItemFaultWarns)
		for i := range 2 * maxItemFaultWarns {
			episodes = append(episodes, streams.Episode{RatingKey: strconv.Itoa(i)})
		}
		plx := &cancelThenFaultPlex{
			Plex: &fakeapi.Plex{
				Sections:           []plex.Section{{Key: "1", Title: "TV"}},
				RecentlyAddedBySec: map[string][]streams.Episode{"1": episodes},
			},
			fault:       errors.New(fault),
			cancelReads: int64(maxItemFaultWarns),
		}
		sched := New(
			Config{Enable: true},
			&Deps{
				Plex:       plx,
				Cache:      fakeapi.NewCache(),
				UserClient: func(_ string) EpisodeReader { return plx },
				Sync:       &fakeSyncer{},
				SaveCache:  nil,
			},
		)
		sched.workers = 1 // serial -> the cancelled reads are the first ones

		out := captureSlog(t, func() {
			sched.processRecentlyAdded(t.Context(), time.Now().Unix())
		})

		line := logLineWith(t, out, "scheduler: recently-added sweep incomplete, some episodes failed to fetch")
		if !strings.Contains(line, `error="`+fault+`"`) {
			t.Errorf("aggregate WARN names the cancelled read over the fault that degraded the pass; line: %q", line)
		}
	})

	t.Run("the replay abort names the fault", func(t *testing.T) {
		items := make([]plex.HistoryItem, 100)
		for i := range items {
			items[i] = plex.HistoryItem{RatingKey: strconv.Itoa(i), Type: plex.TypeEpisode}
		}
		plx := &cancelThenFaultPlex{
			Plex:        &fakeapi.Plex{HistoryItems: items},
			fault:       errors.New(fault),
			cancelReads: 2, // below the breaker threshold, so the faults trip it
		}
		sched := New(
			Config{Enable: true},
			&Deps{
				Plex:       plx,
				Cache:      fakeapi.NewCache(),
				UserClient: func(_ string) EpisodeReader { return plx },
				Sync:       &fakeSyncer{},
				SaveCache:  nil,
			},
		)
		sched.workers = 1

		out := captureSlog(t, func() {
			sched.processRecentHistory(t.Context(), time.Now().Unix())
		})

		line := logLineWith(t, out, "scheduler: aborting history processing after consecutive failures")
		if !strings.Contains(line, `error="`+fault+`"`) {
			t.Errorf("breaker-abort WARN names the cancelled read rather than the fault that tripped it; line: %q", line)
		}
	})

	t.Run("the replay aggregate names the fault", func(t *testing.T) {
		// 3 failures < breaker threshold (5), so the pass degrades without
		// aborting and the aggregate WARN is the line an operator reads.
		items := []plex.HistoryItem{
			{RatingKey: "1", Type: plex.TypeEpisode},
			{RatingKey: "2", Type: plex.TypeEpisode},
			{RatingKey: "3", Type: plex.TypeEpisode},
		}
		plx := &cancelThenFaultPlex{
			Plex:        &fakeapi.Plex{HistoryItems: items},
			fault:       errors.New(fault),
			cancelReads: 1,
		}
		sched := New(
			Config{Enable: true},
			&Deps{
				Plex:       plx,
				Cache:      fakeapi.NewCache(),
				UserClient: func(_ string) EpisodeReader { return plx },
				Sync:       &fakeSyncer{},
				SaveCache:  nil,
			},
		)
		sched.workers = 1 // serial -> the cancelled read is the first one

		out := captureSlog(t, func() {
			sched.processRecentHistory(t.Context(), time.Now().Unix())
		})

		line := logLineWith(t, out, "scheduler: recent-history replay incomplete, some items failed to fetch")
		if !strings.Contains(line, `error="`+fault+`"`) {
			t.Errorf("aggregate WARN names the cancelled read over the fault that degraded the pass; line: %q", line)
		}
	})

	t.Run("a second fault does not displace the first", func(t *testing.T) {
		const first = "401 Unauthorized"
		items := []plex.HistoryItem{
			{RatingKey: "1", Type: plex.TypeEpisode},
			{RatingKey: "2", Type: plex.TypeEpisode},
			{RatingKey: "3", Type: plex.TypeEpisode},
		}
		plx := &twoFaultPlex{
			Plex:   &fakeapi.Plex{HistoryItems: items},
			first:  errors.New(first),
			second: errors.New(fault),
		}
		sched := New(
			Config{Enable: true},
			&Deps{
				Plex:       plx,
				Cache:      fakeapi.NewCache(),
				UserClient: func(_ string) EpisodeReader { return plx },
				Sync:       &fakeSyncer{},
				SaveCache:  nil,
			},
		)
		sched.workers = 1 // serial -> the first fault is filed first

		out := captureSlog(t, func() {
			sched.processRecentHistory(t.Context(), time.Now().Unix())
		})

		line := logLineWith(t, out, "scheduler: recent-history replay incomplete, some items failed to fetch")
		if !strings.Contains(line, `error="`+first+`"`) {
			t.Errorf("aggregate WARN reports the last fault, so the cause moves while the pass runs; line: %q", line)
		}
	})
}

// TestFeedHistory_AbortOmitsTheErrorKeyWithNoCauseFiled pins that the abort WARN
// never renders error=<nil>: a nil cause on the line that announces the abort
// reads as "the cause is not known", which is worse for whoever is paged than a
// line carrying its count alone. Not parallel: captureSlog mutates the
// process-global default logger.
func TestFeedHistory_AbortOmitsTheErrorKeyWithNoCauseFiled(t *testing.T) {
	plx := &fakeapi.Plex{}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       &fakeSyncer{},
			SaveCache:  nil,
		},
	)
	var consecutiveErrors atomic.Int32
	consecutiveErrors.Store(maxConsecutiveErrors) // the breaker has just tripped
	var faults itemFaults                         // with nothing filed, so there is no cause to name
	work := make(chan plex.HistoryItem, 1)

	out := captureSlog(t, func() {
		sched.feedHistory(t.Context(), work,
			[]plex.HistoryItem{{RatingKey: "1", Type: plex.TypeEpisode}}, &consecutiveErrors, &faults)
	})

	line := logLineWith(t, out, "scheduler: aborting history processing after consecutive failures")
	if strings.Contains(line, "error=") {
		t.Errorf("abort WARN carries an error key with no cause filed; line: %q", line)
	}
	if !strings.Contains(line, "consecutive_errors="+strconv.Itoa(maxConsecutiveErrors)) {
		t.Errorf("abort WARN must still carry its count; line: %q", line)
	}
}

// blockingDeepAnalysisPlex wraps fakeapi.Plex and makes the first History call
// block until released, signalling once it has been entered. It is the seam that
// lets a test hold the singleflight winner inside deepAnalysisCore long enough for
// a second caller to collapse into the loser branch deterministically (mirrors the
// fetchErrPlex / recentlyAddedErrPlex wrappers). entered is closed on the first
// History call; release gates that call's return so the winner stays in-flight
// until the test allows it. calls counts History invocations: the singleflight
// winner is the only caller that reaches History, so a post-test value of 1 proves
// the second caller collapsed rather than running a second deep-analysis pass.
type blockingDeepAnalysisPlex struct {
	*fakeapi.Plex
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int64
	once    sync.Once
}

func (p *blockingDeepAnalysisPlex) History(ctx context.Context, since int64) ([]plex.HistoryItem, error) {
	p.calls.Add(1)
	p.once.Do(func() { close(p.entered) })
	<-p.release
	return p.Plex.History(ctx, since)
}

// TestDeepAnalysis_ConcurrentCallCollapsesAndWarnsOnce pins the singleflight
// collapse path of deepAnalysis: when two Run goroutines trigger an overlapping
// deep-analysis tick, exactly one (the winner) executes deepAnalysisCore and the
// other (the loser) collapses into the in-flight call, logging the
// WARN key "scheduler: deep analysis already in progress, skipping" EXACTLY ONCE.
//
// The winner is held inside deepAnalysisCore (blocked on a History fetch) so it
// owns the "deep_analysis" singleflight key; only then is the loser started.
// The test runs in a synctest bubble so synctest.Wait returns only once the
// loser is parked on the winner's in-flight call inside singleflight.Do (a
// WaitGroup the bubble added to, so the wait is durably blocking), and the
// winner is released after that. The History call-count oracle (want 1)
// independently proves the collapse: had the loser not joined, it would have
// run a second pass and History would have been called twice. Not parallel:
// captureSlog mutates the process-global default logger.
func TestDeepAnalysis_ConcurrentCallCollapsesAndWarnsOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		plx := &blockingDeepAnalysisPlex{
			Plex:    &fakeapi.Plex{},
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		sched := New(
			Config{Enable: true},
			&Deps{
				Plex:       plx,
				Cache:      fakeapi.NewCache(),
				Stamp:      testStamp(t),
				UserClient: func(_ string) EpisodeReader { return plx.Plex },
				Sync:       &fakeSyncer{},
				SaveCache:  nil,
			},
		)

		out := captureSlog(t, func() {
			var wg sync.WaitGroup
			wg.Go(func() {
				sched.deepAnalysis(t.Context()) // winner: blocks inside History
			})
			// The winner is inside the singleflight callback (blocked in
			// History), so it owns the "deep_analysis" key before the loser
			// calls Do.
			<-plx.entered

			wg.Go(func() {
				sched.deepAnalysis(t.Context()) // loser: collapses, logs skip
			})
			// Every goroutine in the bubble is now durably blocked: the
			// winner on release, the loser on the winner's in-flight call.
			synctest.Wait()

			close(plx.release) // winner finishes -> singleflight wakes the loser
			wg.Wait()
		})

		const skipKey = "scheduler: deep analysis already in progress, skipping"
		if got := strings.Count(out, skipKey); got != 1 {
			t.Errorf("skip WARN appeared %d times; want exactly 1 (one winner, one loser); log: %q", got, out)
		}
		// Oracle: only the singleflight winner reaches History. Exactly one
		// call proves the loser collapsed into the in-flight run instead of
		// executing a second deep-analysis pass.
		if got := plx.calls.Load(); got != 1 {
			t.Errorf("History called %d times; want 1 (loser must collapse, not run a second pass)", got)
		}
	})
}

// recentlyAddedErrPlex wraps fakeapi.Plex and forces RecentlyAdded to fail for
// a chosen set of section keys, leaving the rest to the base fake. The base
// fake's RecentlyAdded never errors, so this wrapper is the only seam that
// reaches feedRecentlyAdded's partial-failure accounting (mirrors the existing
// fetchErrPlex wrapper used for History/ShowSections).
type recentlyAddedErrPlex struct {
	*fakeapi.Plex
	failSections map[string]bool
}

func (p *recentlyAddedErrPlex) RecentlyAdded(ctx context.Context, sectionKey plex.RatingKey, since int64) ([]streams.Episode, error) {
	if p.failSections[sectionKey.String()] {
		return nil, errors.New("section fetch boom")
	}
	return p.Plex.RecentlyAdded(ctx, sectionKey, since)
}

// TestFeedRecentlyAdded_PartialSectionFailureWarnsWithCounts pins the aggregate
// sweep-incomplete WARN: when some (but not all) sections fail their
// RecentlyAdded fetch, the sweep finishes processing the sections that
// succeeded AND emits one WARN reporting failed/total section counts.
// Not parallel: captureSlog mutates the process-global default logger.
func TestFeedRecentlyAdded_PartialSectionFailureWarnsWithCounts(t *testing.T) {
	base := &fakeapi.Plex{
		Sections: []plex.Section{
			{Key: "1", Title: "TV"},
			{Key: "2", Title: "Anime"},
		},
		RecentlyAddedBySec: map[string][]streams.Episode{
			"2": {{RatingKey: "201"}},
		},
		EpisodeByKey: map[string]*streams.Episode{
			"201": {RatingKey: "201"},
		},
	}
	plx := &recentlyAddedErrPlex{Plex: base, failSections: map[string]bool{"1": true}}
	syncer := &fakeSyncer{}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			UserClient: func(_ string) EpisodeReader { return plx.Plex },
			Sync:       syncer,
			SaveCache:  nil,
		},
	)
	out := captureSlog(t, func() {
		sched.processRecentlyAdded(t.Context(), time.Now().Unix())
	})
	if !strings.Contains(out, "scheduler: recently-added sweep incomplete, some sections failed to fetch") {
		t.Errorf("missing aggregate sweep-incomplete WARN on partial section failure; log: %q", out)
	}
	if !strings.Contains(out, "failed_sections=1") {
		t.Errorf("aggregate WARN must report failed_sections=1; log: %q", out)
	}
	if !strings.Contains(out, "total_sections=2") {
		t.Errorf("aggregate WARN must report total_sections=2; log: %q", out)
	}
	if syncer.seedCalls.Load() != 1 {
		t.Errorf("SeedEpisode called %d times; want 1 (only the succeeding section's episode)", syncer.seedCalls.Load())
	}
}

// TestProcessHistoryItem_NilPerUserClientSkips pins the fail-closed per-user
// write contract: when the per-user client is nil, the history item is skipped
// (no admin-client fallback, no Episode fetch, no Reconcile) and
// the skip is logged. Not parallel: captureSlog mutates the global logger.
func TestProcessHistoryItem_NilPerUserClientSkips(t *testing.T) {
	plx := &fakeapi.Plex{
		HistoryItems: []plex.HistoryItem{{RatingKey: "300", Type: "episode"}},
	}
	syncer := &fakeSyncer{}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			UserClient: func(_ string) EpisodeReader { return nil },
			Sync:       syncer,
			SaveCache:  nil,
		},
	)
	out := captureSlog(t, func() {
		sched.processRecentHistory(t.Context(), time.Now().Unix())
	})
	if syncer.reconcileCalls.Load() != 0 {
		t.Errorf("Reconcile called %d times with a nil per-user client; want 0 (must skip, never fall back to admin)", syncer.reconcileCalls.Load())
	}
	if plx.Calls.Load() != 1 {
		t.Errorf("Plex called %d times; want 1 (History only, no per-user Episode fetch when the client is nil)", plx.Calls.Load())
	}
	if !strings.Contains(out, "scheduler: no per-user client, skipping history item") {
		t.Errorf("missing per-user-client skip WARN; log: %q", out)
	}
}

// A user with no per-user client is logged once per process while every pass
// still counts it. Not parallel: it swaps the process-global default logger.
func TestUnknownUserLoggedOncePerProcessCountedPerPass(t *testing.T) {
	plx := &fakeapi.Plex{HistoryItems: []plex.HistoryItem{
		{AccountID: 7, RatingKey: "300", Type: plex.TypeEpisode},
		{AccountID: 7, RatingKey: "301", Type: plex.TypeEpisode},
	}}
	sched := New(Config{Enable: true}, &Deps{
		Plex: plx, Cache: fakeapi.NewCache(), Stamp: testStamp(t),
		UserClient: func(string) EpisodeReader { return nil }, Sync: &fakeSyncer{},
	})
	rec := capture.Default(t)
	sched.deepAnalysisCore(t.Context())
	sched.deepAnalysisCore(t.Context())

	if got := rec.CountExact("scheduler: no per-user client, skipping history item"); got != 1 {
		t.Errorf("unknown user logged %d times over two passes, want 1", got)
	}
	got := rec.AttrValuesExact("deep analysis completed", "unknown_users")
	if !slices.Equal(got, []string{"1", "1"}) {
		t.Errorf("deep analysis completed unknown_users = %q, want [1 1]", got)
	}
}

// TestDeepAnalysisCore_SaveCacheErrorWarns pins the deferred cache-flush error
// branch: a failing saveCache still records the last-run stamp and logs the
// "cache save failed" WARN rather than swallowing the error. Companion to
// TestDeepAnalysisCore_SetsLastRunAndFlushesCache. Not parallel: captureSlog
// mutates the global logger.
func TestDeepAnalysisCore_SaveCacheErrorWarns(t *testing.T) {
	plx := &fakeapi.Plex{}
	st := testStamp(t)
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			Stamp:      st,
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       &fakeSyncer{},
			SaveCache:  func() error { return errors.New("disk full") },
		},
	)
	out := captureSlog(t, func() {
		sched.deepAnalysisCore(t.Context())
	})
	if !strings.Contains(out, "cache save failed") {
		t.Errorf("missing cache-save-failure WARN when saveCache errors; log: %q", out)
	}
	if _, known := st.Last(); !known {
		t.Error("last-run stamp must still be recorded even when the cache flush fails")
	}
}

// TestDeepAnalysisCore_StampRecordFailureWarnsOnly pins the deferred stamp
// write's error branch: a Record that cannot write (its directory is gone)
// logs a WARN and never fails the pass — the completion line still logs and
// the cache flush still runs. Not parallel: captureSlog mutates the global
// logger.
func TestDeepAnalysisCore_StampRecordFailureWarnsOnly(t *testing.T) {
	plx := &fakeapi.Plex{}
	st := scheduler.NewStamp(filepath.Join(t.TempDir(), "missing-dir", "last-run"))
	var saveCalls atomic.Int64
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			Stamp:      st,
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       &fakeSyncer{},
			SaveCache:  func() error { saveCalls.Add(1); return nil },
		},
	)
	out := captureSlog(t, func() {
		sched.deepAnalysisCore(t.Context())
	})
	if !strings.Contains(out, "last-run stamp write failed") {
		t.Errorf("missing stamp-write-failure WARN; log: %q", out)
	}
	if !strings.Contains(out, "deep analysis completed") {
		t.Errorf("pass did not run to completion despite the stamp write failing; log: %q", out)
	}
	if got := saveCalls.Load(); got != 1 {
		t.Errorf("saveCache called %d times after a failed stamp write; want 1 (the flush must still run)", got)
	}
}

// TestScheduler_CancelledContextSkipsPerItemWork pins graceful-shutdown
// responsiveness: a cancelled context short-circuits the deep-analysis feeders
// so no per-item work runs (regression guard for the ctx checks in feedHistory
// and feedRecentlyAdded).
func TestScheduler_CancelledContextSkipsPerItemWork(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-cancelled on purpose; also Background because the parallel subtests below outlive this parent, and t.Context() would already be cancelled for a different reason
	t.Run("history feeder", func(t *testing.T) {
		t.Parallel()
		plx := &fakeapi.Plex{
			HistoryItems: []plex.HistoryItem{{RatingKey: "1", Type: "episode"}, {RatingKey: "2", Type: "episode"}},
			EpisodeByKey: map[string]*streams.Episode{"1": {RatingKey: "1"}, "2": {RatingKey: "2"}},
		}
		syncer := &fakeSyncer{}
		sched := New(Config{Enable: true}, &Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       syncer,
			SaveCache:  nil,
		})
		sched.processRecentHistory(ctx, time.Now().Unix())
		if syncer.reconcileCalls.Load() != 0 {
			t.Errorf("Reconcile called %d times under a cancelled context; want 0", syncer.reconcileCalls.Load())
		}
	})
	t.Run("recently-added feeder", func(t *testing.T) {
		t.Parallel()
		plx := &fakeapi.Plex{
			Sections:           []plex.Section{{Key: "1", Title: "TV"}},
			RecentlyAddedBySec: map[string][]streams.Episode{"1": {{RatingKey: "101"}}},
			EpisodeByKey:       map[string]*streams.Episode{"101": {RatingKey: "101"}},
		}
		syncer := &fakeSyncer{}
		sched := New(Config{Enable: true}, &Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       syncer,
			SaveCache:  nil,
		})
		sched.processRecentlyAdded(ctx, time.Now().Unix())
		if syncer.seedCalls.Load() != 0 {
			t.Errorf("SeedEpisode called %d times under a cancelled context; want 0", syncer.seedCalls.Load())
		}
	})
}

// TestFeedHistory_PreFiltersNonEpisodeAndIgnoredLibrary pins feedHistory's two
// pre-dispatch filters: a non-episode history item (a movie) and an episode
// from an ignored library must both be dropped before any worker fetches them,
// so only the eligible TV episode is processed. The symmetric recently-added
// path has TestProcessRecentlyAdded_HonorsIgnoreLibraries; the history path's
// identical filters were unpinned. reconcileCalls catches an ignore-library
// regression (the Kids episode would then be synced); Calls catches a
// non-episode regression (the movie would then trigger an Episode fetch).
func TestFeedHistory_PreFiltersNonEpisodeAndIgnoredLibrary(t *testing.T) {
	t.Parallel()
	items := []plex.HistoryItem{
		{RatingKey: "1", Type: "movie", LibraryTitle: "Movies"},
		{RatingKey: "2", Type: "episode", LibraryTitle: "Kids"},
		{RatingKey: "3", Type: "episode", LibraryTitle: "TV"},
	}
	plx := &fakeapi.Plex{
		HistoryItems: items,
		EpisodeByKey: map[string]*streams.Episode{
			"2": {RatingKey: "2"},
			"3": {RatingKey: "3"},
		},
	}
	syncer := &fakeSyncer{}
	sched := New(
		Config{Enable: true, Ignore: ignore.New(ignore.Config{Libraries: []string{"Kids"}})},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       syncer,
			SaveCache:  nil,
		},
	)

	sched.processRecentHistory(t.Context(), time.Now().Unix())

	if got := syncer.reconcileCalls.Load(); got != 1 {
		t.Errorf("Reconcile called %d times; want 1 (movie type and ignored-library episode must be filtered before dispatch)", got)
	}
	if got := plx.Calls.Load(); got != 2 {
		t.Errorf("Plex called %d times; want 2 (1 History + 1 Episode for the TV episode only; filtered items must never trigger a fetch)", got)
	}
}

// TestScheduler_ContextCanceledFetchIsDebugNotWarn pins the shutdown log
// contract: a History or ShowSections fetch failing with context.Canceled
// (graceful shutdown) must emit the Debug "cancelled during shutdown" line, NOT
// the "failed to fetch" WARN: a spurious one on every shutdown would bury
// real fetch failures. Reuses the fetchErrPlex
// wrapper and captureSlog helper already in this file. Not parallel: captureSlog
// mutates the process-global default logger.
func TestScheduler_ContextCanceledFetchIsDebugNotWarn(t *testing.T) {
	t.Run("history", func(t *testing.T) {
		plx := &fetchErrPlex{Plex: &fakeapi.Plex{}, historyErr: context.Canceled}
		sched := New(
			Config{Enable: true},
			&Deps{
				Plex:       plx,
				Cache:      fakeapi.NewCache(),
				UserClient: func(_ string) EpisodeReader { return plx.Plex },
				Sync:       &fakeSyncer{},
				SaveCache:  nil,
			},
		)
		out := captureSlog(t, func() {
			sched.processRecentHistory(t.Context(), time.Now().Unix())
		})
		if strings.Contains(out, "scheduler: failed to fetch history") {
			t.Errorf("context.Canceled must not emit the fetch-failure WARN; log: %q", out)
		}
		if !strings.Contains(out, "history fetch cancelled during shutdown") {
			t.Errorf("context.Canceled during shutdown should emit the Debug line; log: %q", out)
		}
	})
	t.Run("sections", func(t *testing.T) {
		plx := &fetchErrPlex{Plex: &fakeapi.Plex{}, sectionsErr: context.Canceled}
		sched := New(
			Config{Enable: true},
			&Deps{
				Plex:       plx,
				Cache:      fakeapi.NewCache(),
				UserClient: func(_ string) EpisodeReader { return plx.Plex },
				Sync:       &fakeSyncer{},
				SaveCache:  nil,
			},
		)
		out := captureSlog(t, func() {
			sched.processRecentlyAdded(t.Context(), time.Now().Unix())
		})
		if strings.Contains(out, "scheduler: failed to fetch sections") {
			t.Errorf("context.Canceled must not emit the fetch-failure WARN; log: %q", out)
		}
		if !strings.Contains(out, "sections fetch cancelled during shutdown") {
			t.Errorf("context.Canceled during shutdown should emit the Debug line; log: %q", out)
		}
	})
}

// TestProcessRecentHistory_PartialItemFailureWarnsWithCounts pins the aggregate
// replay-incomplete WARN: each of its three counts must be readable on its own,
// so the window holds two movies the replay never feeds and a line collapsing
// the fed count onto the window count cannot pass. A single worker makes the
// counts deterministic and keeps the consecutive-error total (3) below
// maxConsecutiveErrors (5), so every fed item is processed. Not parallel:
// captureSlog mutates the process-global default logger.
func TestProcessRecentHistory_PartialItemFailureWarnsWithCounts(t *testing.T) {
	items := []plex.HistoryItem{
		{RatingKey: "1", Type: "episode"},
		{RatingKey: "2", Type: "episode"},
		{RatingKey: "3", Type: "episode"},
		{RatingKey: "4", Type: "movie"},
		{RatingKey: "5", Type: "movie"},
	}
	plx := &fakeapi.Plex{HistoryItems: items, EpisodeErr: errors.New("fetch boom")}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       &fakeSyncer{},
			SaveCache:  nil,
		},
	)
	sched.workers = 1 // serial -> deterministic failed_items; 3 failures < breaker threshold (5)
	out := captureSlog(t, func() {
		sched.processRecentHistory(t.Context(), time.Now().Unix())
	})
	if !strings.Contains(out, "scheduler: recent-history replay incomplete, some items failed to fetch") {
		t.Errorf("missing aggregate replay-incomplete WARN on partial item failure; log: %q", out)
	}
	if !strings.Contains(out, "failed_items=3") {
		t.Errorf("aggregate WARN must report failed_items=3 (the episodes whose fetch failed); log: %q", out)
	}
	if !strings.Contains(out, "fed_items=3") {
		t.Errorf("aggregate WARN must report fed_items=3 (the episodes fed to workers), so the failures have a denominator; log: %q", out)
	}
	if !strings.Contains(out, "window_items=5") {
		t.Errorf("aggregate WARN must report window_items=5 (the whole fetched window); log: %q", out)
	}
}

// TestProcessRecentHistory_DegradedPassNamesItsCause pins that the replay's
// aggregate line carries why it degraded and not only how much: with the
// per-item detail bounded, the summary is where an operator reads the cause.
// Not parallel: captureSlog mutates the process-global default logger.
func TestProcessRecentHistory_DegradedPassNamesItsCause(t *testing.T) {
	const cause = "401 Unauthorized"
	items := []plex.HistoryItem{
		{RatingKey: "1", Type: plex.TypeEpisode},
		{RatingKey: "2", Type: plex.TypeEpisode},
	}
	plx := &fakeapi.Plex{HistoryItems: items, EpisodeErr: errors.New(cause)}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       &fakeSyncer{},
			SaveCache:  nil,
		},
	)
	sched.workers = 1

	out := captureSlog(t, func() {
		sched.processRecentHistory(t.Context(), time.Now().Unix())
	})

	line := logLineWith(t, out, "scheduler: recent-history replay incomplete, some items failed to fetch")
	if !strings.Contains(line, `error="`+cause+`"`) {
		t.Errorf("aggregate WARN carries no cause, so the counts are a dead end; line: %q", line)
	}
}

// TestProcessRecentHistory_PerItemWarnsAreBoundedOnAFailingWindow pins the
// replay's answer to the sweep's question, which must be the same answer: over a
// window where every per-user read fails, the first maxItemFaultWarns failures
// are reported at WARN, the level the default configuration emits, and every
// later one at DEBUG. The breaker caps how many items such a pass reaches, so
// only the WARN budget is exact here; what matters is that the cause reaches the
// default level at once and cannot scale with the window. Not parallel:
// captureSlog mutates the process-global default logger.
func TestProcessRecentHistory_PerItemWarnsAreBoundedOnAFailingWindow(t *testing.T) {
	items := make([]plex.HistoryItem, 100)
	for i := range items {
		items[i] = plex.HistoryItem{AccountID: 1, RatingKey: strconv.Itoa(i), Type: plex.TypeEpisode}
	}
	plx := &fakeapi.Plex{HistoryItems: items, EpisodeErr: errors.New("connect: connection refused")}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       &fakeSyncer{},
			SaveCache:  nil,
		},
	)
	sched.workers = 1

	out := captureSlog(t, func() {
		sched.processRecentHistory(t.Context(), time.Now().Unix())
	})

	const perItem = "scheduler: skipping history item, fetch failed"
	if got := countLogLines(out, "WARN", perItem); got != maxItemFaultWarns {
		t.Errorf("per-item WARN lines = %d over a 100-item all-failing window; want %d (the whole pass budget)",
			got, maxItemFaultWarns)
	}
	// The breaker stops the replay once maxConsecutiveErrors failures are
	// recorded, so at least that many minus the WARN budget went to DEBUG.
	if got, atLeast := countLogLines(out, "DEBUG", perItem), maxConsecutiveErrors-maxItemFaultWarns; got < atLeast {
		t.Errorf("per-item DEBUG lines = %d; want at least %d (the failures past the WARN budget, none dropped)", got, atLeast)
	}
}

// ---------------------------------------------------------------------------
// deepAnalysisCore — extended look-back window (l-f11 resolution)
// ---------------------------------------------------------------------------

// sinceCapturePlex wraps fakeapi.Plex and records the sinceUnix argument
// passed to History -- the seam that lets a test assert the deep-analysis
// look-back window start (mirrors the fetchErrPlex / recentlyAddedErrPlex /
// blockingDeepAnalysisPlex wrappers already in this file). Only History is
// overridden; every other method is promoted from the embedded *fakeapi.Plex.
type sinceCapturePlex struct {
	*fakeapi.Plex
	historySince atomic.Int64
}

func (p *sinceCapturePlex) History(ctx context.Context, since int64) ([]plex.HistoryItem, error) {
	p.historySince.Store(since)
	return p.Plex.History(ctx, since)
}

// TestDeepAnalysisCore_ExtendsLookbackBeyond24hFromLastRun pins the extended
// look-back window: when the previous run is older than 24h (DEEP_SCAN_INTERVAL
// > 24h, or a restart after a long downtime), the replay look-back extends to
// the full since-last-run gap instead of the fixed 24h floor, so the span
// between 24h and the interval is not silently skipped by the safety net.
// deepAnalysisCore reads stamp.Last() (the PREVIOUS run -- this run is only
// recorded in the deferred Record after the body), extends lookback to
// max(24h, time.Since(last)), and feeds the resulting sinceUnix to History.
// The two older deepAnalysisCore tests use a fresh (no record) stamp, so they
// exercise only the 24h floor; the extend branch and the resulting window
// value were unasserted.
func TestDeepAnalysisCore_ExtendsLookbackBeyond24hFromLastRun(t *testing.T) {
	t.Parallel()
	plx := &sinceCapturePlex{Plex: &fakeapi.Plex{}}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			Stamp:      stampAt(t, time.Now().Add(-72*time.Hour)), // previous run 72h ago
			UserClient: func(_ string) EpisodeReader { return plx.Plex },
			Sync:       &fakeSyncer{},
			SaveCache:  nil,
		},
	)

	sched.deepAnalysisCore(t.Context())
	after := time.Now()

	windowStart := time.Unix(plx.historySince.Load(), 0)
	lookback := after.Sub(windowStart)
	// ~72h expected. The lower bound well above the 24h floor proves the branch
	// extended the window; the upper bound proves it stayed bounded by the
	// since-last-run gap rather than an unbounded/incorrect value.
	if lookback < 48*time.Hour {
		t.Errorf("look-back %v was not extended past the 24h floor; the >24h gap since the last run is unswept (window start %v)",
			lookback, windowStart.UTC())
	}
	if lookback > 96*time.Hour {
		t.Errorf("look-back %v exceeds the ~72h since-last-run gap (window start %v)",
			lookback, windowStart.UTC())
	}
}

// TestDeepAnalysisCore_LookbackFloorIsOneDayOnFirstRun pins the 24h floor at
// the other end of the same window calculation: with no previous run recorded —
// first boot, or a deleted record file — the replay still covers a full
// recent day. This is the arm the two older deepAnalysisCore tests exercise but
// never assert: a floor that collapsed would leave the safety-net pass fetching
// an empty window and repairing nothing, silently, forever.
func TestDeepAnalysisCore_LookbackFloorIsOneDayOnFirstRun(t *testing.T) {
	t.Parallel()
	plx := &sinceCapturePlex{Plex: &fakeapi.Plex{}}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			Stamp:      testStamp(t), // no record -> the floor decides the window
			UserClient: func(_ string) EpisodeReader { return plx.Plex },
			Sync:       &fakeSyncer{},
			SaveCache:  nil,
		},
	)

	sched.deepAnalysisCore(t.Context())
	after := time.Now()

	windowStart := time.Unix(plx.historySince.Load(), 0)
	lookback := after.Sub(windowStart)
	if lookback < 23*time.Hour {
		t.Errorf("first-run look-back = %v, want ~24h; a window this short leaves recent plays unswept (window start %v)",
			lookback, windowStart.UTC())
	}
	if lookback > 25*time.Hour {
		t.Errorf("first-run look-back = %v, want ~24h; the floor must not widen the window on its own (window start %v)",
			lookback, windowStart.UTC())
	}
}

// ---------------------------------------------------------------------------
// deepAnalysisCore — watermark-on-cancel guard (h-f1 resolution)
// ---------------------------------------------------------------------------

// TestDeepAnalysisCore_CancelledPassLeavesWatermarkUnchanged pins the h-f1
// watermark-on-cancel guard: deepAnalysisCore's deferred stamp.Record runs
// ONLY when the pass completed (ctx.Err()==nil). A pass cancelled mid-flight
// (graceful shutdown) fetches history and recently-added newest-first and may
// leave the OLDER end of its window unprocessed, so recording it would make
// the next run's dynamic look-back (l-f11) start past those unprocessed
// events -- permanently skipping them. The record must therefore stay at the
// previous completed run's value on a cancelled pass and advance on a
// completed one. The saveCache flush stays UNGUARDED (persisting partial
// learning is harmless; main.go re-saves on shutdown), which the cancelled
// subtest's saveCalls check keeps pinned so a regression that wrongly guards
// the whole defer body is caught too.
func TestDeepAnalysisCore_CancelledPassLeavesWatermarkUnchanged(t *testing.T) {
	t.Parallel()
	t.Run("cancelled pass does not advance the record", func(t *testing.T) {
		t.Parallel()
		plx := &fakeapi.Plex{}
		prev := time.Now().Add(-72 * time.Hour) // previous COMPLETED run's record
		st := stampAt(t, prev)
		var saveCalls atomic.Int64
		sched := New(
			Config{Enable: true},
			&Deps{
				Plex:       plx,
				Cache:      fakeapi.NewCache(),
				Stamp:      st,
				UserClient: func(_ string) EpisodeReader { return plx },
				Sync:       &fakeSyncer{},
				SaveCache:  func() error { saveCalls.Add(1); return nil },
			},
		)
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // graceful-shutdown: the pass sees a cancelled context

		sched.deepAnalysisCore(ctx)

		if got := stampTime(t, st); !got.Equal(prev) {
			t.Errorf("cancelled pass advanced the record to %v; want it unchanged at the previous completed run %v (advancing would skip the unprocessed older window)",
				got.UTC(), prev.UTC())
		}
		// saveCache stays UNGUARDED: a cancelled pass still flushes partial
		// learning. A regression that wrongly guards the whole defer body
		// would drop this flush.
		if got := saveCalls.Load(); got != 1 {
			t.Errorf("saveCache called %d times on a cancelled pass; want 1 (the flush is intentionally unguarded)", got)
		}
	})
	t.Run("completed pass advances the record", func(t *testing.T) {
		t.Parallel()
		plx := &fakeapi.Plex{}
		prev := time.Now().Add(-72 * time.Hour)
		st := stampAt(t, prev)
		sched := New(
			Config{Enable: true},
			&Deps{
				Plex:       plx,
				Cache:      fakeapi.NewCache(),
				Stamp:      st,
				UserClient: func(_ string) EpisodeReader { return plx },
				Sync:       &fakeSyncer{},
				SaveCache:  nil,
			},
		)
		before := time.Now()

		sched.deepAnalysisCore(t.Context())

		got := stampTime(t, st)
		if !got.After(prev) {
			t.Errorf("completed pass did not advance the record: got %v, still <= previous run %v", got.UTC(), prev.UTC())
		}
		if got.Before(before) {
			t.Errorf("completed pass set the record to %v, before the run started %v", got.UTC(), before.UTC())
		}
	})
}

// TestDeepAnalysisCore_IncompletePassLeavesWatermarkUnchanged pins the uniform
// completeness gate that generalises the h-f1 ctx-cancel guard: deepAnalysisCore
// records the run ONLY when the pass fully covered its look-back window.
// Because History/RecentlyAdded are swept newest-first, ANY early exit leaves
// the OLDER end of the window unprocessed, so recording it would make the next
// run's dynamic look-back start past those unswept events and drop them
// permanently. The three incomplete-pass triggers below (in addition to the
// ctx-cancel case, which has its own test) must all leave the record unchanged:
// a history circuit-breaker abort, a History fetch/overflow error, and a
// recently-added per-section fetch failure.
func TestDeepAnalysisCore_IncompletePassLeavesWatermarkUnchanged(t *testing.T) {
	t.Parallel()

	// prev is the previous COMPLETED run's record; every subtest asserts it is
	// left untouched by an incomplete pass.
	newSched := func(plx plexReader, reader func(string) EpisodeReader, st *scheduler.Stamp) *Scheduler {
		return New(Config{Enable: true}, &Deps{Plex: plx, Cache: fakeapi.NewCache(), Stamp: st, UserClient: reader, Sync: &fakeSyncer{}})
	}

	t.Run("history circuit-breaker abort", func(t *testing.T) {
		t.Parallel()
		// 20 episode history items whose per-user Episode fetch always fails →
		// the consecutive-error breaker trips and feedHistory aborts before
		// feeding the whole window (older items never processed).
		items := make([]plex.HistoryItem, 20)
		for i := range items {
			items[i] = plex.HistoryItem{AccountID: 1, RatingKey: strconv.Itoa(1000 + i), Type: plex.TypeEpisode}
		}
		plx := &fakeapi.Plex{HistoryItems: items, EpisodeErr: errors.New("fetch boom")}
		prev := time.Now().Add(-72 * time.Hour)
		st := stampAt(t, prev)
		sched := newSched(plx, func(_ string) EpisodeReader { return plx }, st)

		sched.deepAnalysisCore(t.Context())

		if got := stampTime(t, st); !got.Equal(prev) {
			t.Errorf("breaker-abort pass advanced the record to %v; want unchanged at %v (older window unswept)", got.UTC(), prev.UTC())
		}
	})

	t.Run("history fetch/overflow error", func(t *testing.T) {
		t.Parallel()
		// A History error models the 10MB-overflow case (errBodyOverCap): zero
		// items replayed, so the record must not advance.
		plx := &fetchErrPlex{Plex: &fakeapi.Plex{}, historyErr: errors.New("body over cap")}
		prev := time.Now().Add(-72 * time.Hour)
		st := stampAt(t, prev)
		sched := newSched(plx, func(_ string) EpisodeReader { return plx.Plex }, st)

		sched.deepAnalysisCore(t.Context())

		if got := stampTime(t, st); !got.Equal(prev) {
			t.Errorf("history-error pass advanced the record to %v; want unchanged at %v", got.UTC(), prev.UTC())
		}
	})

	t.Run("recently-added section fetch failure", func(t *testing.T) {
		t.Parallel()
		// History is empty (complete), but one recently-added section fails its
		// fetch, leaving that section's window unswept → pass incomplete.
		base := &fakeapi.Plex{Sections: []plex.Section{{Key: "1", Title: "TV"}}}
		plx := &recentlyAddedErrPlex{Plex: base, failSections: map[string]bool{"1": true}}
		prev := time.Now().Add(-72 * time.Hour)
		st := stampAt(t, prev)
		sched := newSched(plx, func(_ string) EpisodeReader { return plx.Plex }, st)

		sched.deepAnalysisCore(t.Context())

		if got := stampTime(t, st); !got.Equal(prev) {
			t.Errorf("section-failure pass advanced the record to %v; want unchanged at %v", got.UTC(), prev.UTC())
		}
	})
}

// TestDeepAnalysisCore_CapsLookback pins the maxDeepAnalysisLookback cap: a
// record far older than the cap (a long outage or a very large
// DEEP_SCAN_INTERVAL) must not grow the non-paginated History/RecentlyAdded
// window without bound. The look-back is clamped to ~30 days regardless of how
// old the previous run is.
func TestDeepAnalysisCore_CapsLookback(t *testing.T) {
	t.Parallel()
	plx := &sinceCapturePlex{Plex: &fakeapi.Plex{}}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			Stamp:      stampAt(t, time.Now().Add(-60*24*time.Hour)), // 60 days ago, well past the 30d cap
			UserClient: func(_ string) EpisodeReader { return plx.Plex },
			Sync:       &fakeSyncer{},
			SaveCache:  nil,
		},
	)

	sched.deepAnalysisCore(t.Context())
	after := time.Now()

	windowStart := time.Unix(plx.historySince.Load(), 0)
	lookback := after.Sub(windowStart)
	if lookback > 31*24*time.Hour {
		t.Errorf("look-back %v exceeds the 30d cap; a 60d-old record must be clamped (window start %v)", lookback, windowStart.UTC())
	}
	if lookback < 29*24*time.Hour {
		t.Errorf("look-back %v is below the 30d cap; expected the window clamped to ~30d (window start %v)", lookback, windowStart.UTC())
	}
}

// TestDeepAnalysisCore_ScatteredHistoryFailuresBelowBreakerStillAdvanceMarker
// pins the completeness gate's accepted-loss boundary: scattered per-user
// Episode() fetch failures that stay BELOW the circuit-breaker threshold do NOT
// block completion, so the pass is complete and the run is recorded.
// processRecentHistory keys completeness on fedAll (every item fed, breaker did
// not abort), NOT on totalErrors==0 -- its comment documents this as "the
// design's accepted skip-and-continue loss". The breaker-ABORT side is pinned by
// TestDeepAnalysisCore_IncompletePassLeavesWatermarkUnchanged; this pins the
// complement. Without it a regression coupling completeness to the error count
// (return fedAll && totalErrors.Load()==0 && ctx.Err()==nil) survives every test
// -- statement coverage of processRecentHistory/deepAnalysisCore is already
// 100% -- yet makes any pass with a single transient item failure never record,
// growing the look-back to the 30d cap and re-sweeping it every tick.
func TestDeepAnalysisCore_ScatteredHistoryFailuresBelowBreakerStillAdvanceMarker(t *testing.T) {
	t.Parallel()
	// 3 episode items whose per-user Episode fetch always fails: 3 consecutive
	// errors stay below maxConsecutiveErrors (5), so the breaker never trips,
	// feedHistory feeds every item (fedAll=true), and the pass is complete
	// despite the 3 accepted-loss failures. workers=1 keeps the count
	// deterministic. Sections are empty, so the recently-added leg is trivially
	// complete and the record's advance is governed solely by the history leg.
	items := []plex.HistoryItem{
		{AccountID: 1, RatingKey: "1", Type: plex.TypeEpisode},
		{AccountID: 1, RatingKey: "2", Type: plex.TypeEpisode},
		{AccountID: 1, RatingKey: "3", Type: plex.TypeEpisode},
	}
	plx := &fakeapi.Plex{HistoryItems: items, EpisodeErr: errors.New("fetch boom")}
	prev := time.Now().Add(-72 * time.Hour) // previous COMPLETED run's record
	st := stampAt(t, prev)
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			Stamp:      st,
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       &fakeSyncer{},
			SaveCache:  nil,
		},
	)
	sched.workers = 1 // serial -> 3 failures deterministic, below the breaker threshold

	sched.deepAnalysisCore(t.Context())

	if got := stampTime(t, st); !got.After(prev) {
		t.Errorf("pass with scattered below-breaker item failures did not advance the record: got %v, still <= previous run %v (accepted-loss failures must not block completion)", got.UTC(), prev.UTC())
	}
}

// TestDeepAnalysis_CleanPassRaisesNoIncompleteWarning pins the negative half of
// both partial-failure summaries: a pass where every fetch succeeded raises
// neither. Both lines are WARNs an operator reads as "this
// sweep lost items", so one that also fired on a healthy pass would make the
// signal worthless — and the healthy pass is the one that runs every day.
// Not parallel: captureSlog mutates the process-global default logger.
func TestDeepAnalysis_CleanPassRaisesNoIncompleteWarning(t *testing.T) {
	plx := &fakeapi.Plex{
		HistoryItems: []plex.HistoryItem{
			{AccountID: 1, RatingKey: "100", Type: plex.TypeEpisode},
		},
		Sections: []plex.Section{{Key: "1", Title: "TV"}},
		RecentlyAddedBySec: map[string][]streams.Episode{
			"1": {{RatingKey: "200"}},
		},
		EpisodeByKey: map[string]*streams.Episode{
			"100": {RatingKey: "100"},
			"200": {RatingKey: "200"},
		},
	}
	sched := New(
		Config{Enable: true},
		&Deps{
			Plex:       plx,
			Cache:      fakeapi.NewCache(),
			Stamp:      testStamp(t),
			UserClient: func(_ string) EpisodeReader { return plx },
			Sync:       &fakeSyncer{},
			SaveCache:  nil,
		},
	)

	out := captureSlog(t, func() {
		sched.deepAnalysisCore(t.Context())
	})

	if strings.Contains(out, "recent-history replay incomplete") {
		t.Errorf("a pass with no failed history item raised the replay-incomplete WARN; log: %q", out)
	}
	if strings.Contains(out, "recently-added sweep incomplete") {
		t.Errorf("a pass with no failed section raised the sweep-incomplete WARN; log: %q", out)
	}
}

// Section titles and rating keys come from the Plex server's REST
// responses, so a hostile value must reach the log as one line.
//
// Not parallel: it swaps the process-global default logger.
func TestDeepscanLogs_sanitizePlexValues(t *testing.T) {
	const hostile = "7\nlevel=ERROR \u202ex"
	want := textsafe.SanitizeSingleLine(hostile)

	t.Run("history key", func(t *testing.T) {
		rec := capture.Default(t)
		plx := &fakeapi.Plex{
			HistoryItems: []plex.HistoryItem{{RatingKey: hostile, Type: plex.TypeEpisode}},
			EpisodeErr:   errors.New("boom"),
		}
		sched := New(Config{Enable: true}, &Deps{
			Plex: plx, Cache: fakeapi.NewCache(), Sync: &fakeSyncer{},
			UserClient: func(string) EpisodeReader { return plx },
		})
		sched.processRecentHistory(t.Context(), time.Now().Unix())
		if !rec.HasAttr("scheduler: skipping history item, fetch failed", "key", want) {
			t.Errorf("key was not logged as %q: %v", want, rec.Records())
		}
	})
	t.Run("section title", func(t *testing.T) {
		rec := capture.Default(t)
		plx := &recentlyAddedErrPlex{
			Plex:         &fakeapi.Plex{Sections: []plex.Section{{Key: "1", Title: hostile}}},
			failSections: map[string]bool{"1": true},
		}
		sched := New(Config{Enable: true}, &Deps{
			Plex: plx, Cache: fakeapi.NewCache(), Sync: &fakeSyncer{},
			UserClient: func(string) EpisodeReader { return plx.Plex },
		})
		sched.processRecentlyAdded(t.Context(), time.Now().Unix())
		if !rec.HasAttr("scheduler: failed to fetch recently added", "section", want) {
			t.Errorf("section was not logged as %q: %v", want, rec.Records())
		}
	})
	t.Run("recently added key", func(t *testing.T) {
		rec := capture.Default(t)
		plx := &fakeapi.Plex{EpisodeErr: errors.New("boom")}
		sched := New(Config{Enable: true}, &Deps{
			Plex: plx, Cache: fakeapi.NewCache(), Sync: &fakeSyncer{},
			UserClient: func(string) EpisodeReader { return plx },
		})
		sched.processRecentlyAddedEpisode(t.Context(), &streams.Episode{RatingKey: hostile}, &itemFaults{})
		if !rec.HasAttr("scheduler: failed to fetch recently added episode", "key", want) {
			t.Errorf("key was not logged as %q: %v", want, rec.Records())
		}
	})
}

func TestDeepScanMetricsMoveOnlyOnACompletePass(t *testing.T) {
	t.Parallel()
	m := obs.New("test")
	newSched := func(plx plexReader) *Scheduler {
		return New(Config{Enable: true}, &Deps{
			Plex: plx, Cache: fakeapi.NewCache(), Stamp: testStamp(t),
			UserClient: func(string) EpisodeReader { return nil }, Sync: &fakeSyncer{}, Metrics: m,
		})
	}
	const lastSuccess = "plex_language_sync_deep_scan_last_success_timestamp_seconds"

	newSched(&fetchErrPlex{Plex: &fakeapi.Plex{}, historyErr: errors.New("boom")}).deepAnalysisCore(t.Context())
	if got := metrictest.Value(t, m, lastSuccess); got != 0 {
		t.Errorf("an incomplete pass moved the last complete scan to %v, want 0", got)
	}
	if got := metrictest.Value(t, m, "plex_language_sync_deep_scan_runs_total", "incomplete"); got != 1 {
		t.Errorf("incomplete runs = %v, want 1", got)
	}

	before := time.Now().Unix()
	newSched(&fakeapi.Plex{}).deepAnalysisCore(t.Context())
	if got := metrictest.Value(t, m, lastSuccess); got < float64(before) {
		t.Errorf("a complete pass left the last complete scan at %v, want at least %d", got, before)
	}
	if got := metrictest.Value(t, m, "plex_language_sync_deep_scan_runs_total", "complete"); got != 1 {
		t.Errorf("complete runs = %v, want 1", got)
	}
}
