// Package main is the composition root for plex-language-sync.
//
// Responsibilities of this file:
//   - main() entry point + health subcommand dispatch.
//   - run(): construct the admin Plex client, cache, user manager,
//     syncer, and scheduler, wire them together, start the WebSocket
//     listener, and orchestrate a bounded shutdown join.
//   - notifyAdapter: the thin glue between internal/notify's WebSocket
//     listener and internal/tracksync. It gates play events on
//     cfg.triggerOnPlay and forwards relevant events to the syncer.
//
// Env-var contract, DEEP_SCAN_INTERVAL parsing, and _FILE-suffix secret
// handling live in config.go. Business logic lives under internal/.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/core/lifecycle"
	"github.com/cplieger/go/core/memlimit"
	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/sqlitestore/storecmd"
	"github.com/cplieger/plex-language-sync/internal/deepscan"
	"github.com/cplieger/plex-language-sync/internal/ignore"
	"github.com/cplieger/plex-language-sync/internal/notify"
	"github.com/cplieger/plex-language-sync/internal/obs"
	"github.com/cplieger/plex-language-sync/internal/plex"
	"github.com/cplieger/plex-language-sync/internal/recent"
	"github.com/cplieger/plex-language-sync/internal/store"
	"github.com/cplieger/plex-language-sync/internal/streams"
	"github.com/cplieger/plex-language-sync/internal/tracksync"
	"github.com/cplieger/plex-language-sync/internal/users"
	"github.com/cplieger/plexapi/v4"
)

// Compile-time assertion that the real client satisfies the per-user surface
// tracksync declares. Checked here, at the composition root, because that is
// where the two are joined — neither package imports the other.
var _ tracksync.PlexReadWriter = (*plex.Client)(nil)

// dataDir holds the store and the deep scan's last run. Moving it strands what
// every existing install has learned. It is a variable so that no test reaches
// the machine's own folder.
var dataDir = "/data"

// sharedBackups takes the backups when somebody has mounted it.
const sharedBackups = "/backups"

// lastRunStampName is the deep-analysis last-run record (a scheduler.Stamp
// file) inside dataDir.
const lastRunStampName = ".plex-language-sync-last-run"

// shutdownWaitBudget bounds how long run() waits for the background loops
// (user-token refresh and scheduler) before it closes the store. A save that
// runs then is waited for apart, and every earlier one is on the disk.
const shutdownWaitBudget = 6 * time.Second

// storeCloseBudget follows it. Docker kills the container after 10 seconds.
const storeCloseBudget = 3 * time.Second

// ---------------------------------------------------------------------------
// Entry point
// ---------------------------------------------------------------------------

func main() {
	if versionCommand(os.Args[1:], os.Stdout) {
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "health" {
		runHealthProbe(healthMarkerPath)
	}
	if len(os.Args) > 1 && os.Args[1] == "store" {
		os.Exit(runStoreCommand(os.Args[2:]))
	}
	if len(os.Args) > 1 && (os.Args[1] == "changes" || os.Args[1] == "scan") {
		os.Exit(runAdminCommand(os.Args[1], os.Args[2:], os.Stdout, os.Stderr))
	}
	memlimit.Set(memlimit.Config{Beside: sqlitestore.MemoryPerFile})
	os.Exit(run())
}

// runStoreCommand checks, saves and restores the store while the app is
// stopped.
func runStoreCommand(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return storecmd.Run(ctx, store.Backups(dataDir, version, store.Nightly{Shared: sharedBackups}, nil), args, os.Stdout, os.Stderr)
}

func run() int {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	setupLog()
	lifecycle.Begin(nil, "plex-language-sync", version)
	cfg := loadConfig()
	logConfig(&cfg)

	live, err := newLiveness(healthMarkerPath, &cfg)
	if err != nil {
		slog.Error("cannot build the health state", "error", err)
		return 1
	}
	metrics := obs.New(version)
	metrics.DeepScanInterval(cfg.schedulerInterval)
	stamp := scheduler.NewStamp(filepath.Join(dataDir, lastRunStampName))
	seedDeepScan(metrics, stamp, deepScanLease(&cfg).Duration(), time.Now())

	// Started before the ops listener: until Run arms the leases, /healthz
	// lists every loop as stopped.
	tickerDone := make(chan struct{})
	go func() {
		defer close(tickerDone)
		_ = live.loops.Run(ctx)
	}()
	defer func() { cancel(); <-tickerDone }()

	ops, err := listenOps(ctx, &cfg, metrics, live)
	if err != nil {
		slog.Error("cannot start the ops listener", "error", err)
		return 1
	}
	if addr := ops.Addr(); addr != nil {
		done := serveOps(ctx, ops)
		defer func() { cancel(); <-done }()
		slog.Info("ops listener started", "addr", addr.String())
	}

	// The deep scan's goroutine starts now so its loop beats while Plex is
	// awaited; scans delivers the scan once its collaborators exist.
	var wg sync.WaitGroup
	refreshDone := make(chan struct{})
	schedDone := make(chan struct{})
	scans := make(chan *deepscan.Scheduler, 1)
	wg.Go(func() {
		defer close(schedDone)
		runDeepScan(ctx, scans, live.deepScan)
	})

	// NewClient warns (via the shared library) when the URL is plain http
	// to a non-local host — the X-Plex-Token would transit unencrypted.
	client, err := plex.NewClient(plex.Options{ServerURL: cfg.plexURL, Token: cfg.plexToken, CACertPath: cfg.caCertPath, Proxy: cfg.proxy})
	if err != nil {
		slog.Error("cannot initialize plex client", "error", err)
		return 1
	}

	// The store needs no Plex answer, so it opens before the connect loop and
	// /readyz never waits on Plex.
	st, code := openStore(ctx, cfg.nightly, metrics, live.drain)
	if st == nil {
		return code
	}
	defer closeStore(st, live.drain)
	removeOldTokens(dataDir)

	live.ready()
	metrics.Conditions(store.Codes, st.Conditions)
	wg.Go(func() { st.LogConditions(ctx, live.wrong, live.conditions.Beat) })
	wg.Go(func() { st.Nights(ctx) })
	var asked atomic.Pointer[deepscan.Scheduler]
	wg.Go(func() { serveAdmin(ctx, st.Changes, &asked) })
	wg.Go(func() { st.ForgetChanges(ctx) })

	// Establish the initial Plex connection and resolve the admin user. A
	// transient failure (Plex down or unreachable at boot) marks the container
	// healthy-degraded and keeps retrying rather than crash-looping under the
	// restart policy; an error isFatalStartupError calls fatal exits non-zero.
	// Blocks until connected, fatal, or a shutdown signal.
	identity, admin, err := connectAndResolveAdmin(ctx, client, live)
	if err != nil {
		live.drain() // clear any degraded-healthy marker before exiting
		if ctx.Err() != nil {
			slog.Info("shutdown requested during startup", "cause", context.Cause(ctx))
			return 0
		}
		slog.Error("cannot establish initial plex connection", "error", err)
		return 1
	}
	logConnected(identity, admin)

	// User manager — admin identity + shared-user tokens.
	um := users.NewManager(metrics)
	um.Init(admin)

	// The app can serve. Starting before the plex.tv user refresh, whose
	// request may take up to its 30s timeout, keeps a plex.tv outage from
	// failing a probe that a restart cannot fix.
	live.start()

	learned, err := st.Server(ctx, identity.MachineIdentifier)
	if err != nil {
		slog.Error("store.open.refused", "error", err, "fix", store.Fix(err))
		return 1
	}

	// Before the deep scan and the listener start, so both know the shared
	// users when plex.tv answers. RefreshLoop retries a failure.
	um.InitialRefresh(ctx, client, identity.MachineIdentifier)

	// ClientForUser returns a typed nil (*plex.Client)(nil) when no per-user
	// client can be built, and stored in an interface that nil is non-nil,
	// which defeats every consumer's `== nil` check. Each adapter below checks
	// for nil before it puts perUserClient's result in its interface.
	perUserClient := func(userID string) *plex.Client {
		return um.ClientForUser(userID, client)
	}
	syncUserClient := func(userID string) tracksync.PlexReadWriter {
		if uc := perUserClient(userID); uc != nil {
			return uc
		}
		return nil
	}
	scanUserClient := func(userID string) deepscan.EpisodeReader {
		if uc := perUserClient(userID); uc != nil {
			return uc
		}
		return nil
	}
	ignorePolicy := ignore.New(ignore.Config{
		Reader:    client,
		Libraries: cfg.ignoreLibraries,
		Labels:    cfg.ignoreLabels,
	})
	syncer := tracksync.New(
		syncerConfig(&cfg, ignorePolicy),
		tracksync.Deps{
			Store:      learned,
			Users:      um,
			UserClient: syncUserClient,
			Metrics:    metrics,
		},
	)
	scan := deepscan.New(
		deepscan.Config{
			Interval: cfg.schedulerInterval,
			Enable:   cfg.schedulerEnabled,
			Ignore:   ignorePolicy,
		},
		&deepscan.Deps{
			Plex:       client,
			Seeded:     new(recent.Keys),
			Stamp:      stamp,
			UserClient: scanUserClient,
			UsersKnown: um.SharedUsersKnown,
			Sync:       syncer,
			Metrics:    metrics,
			Liveness:   live.deepScanBeater(),
		},
	)
	scans <- scan
	asked.Store(scan)

	// Join on RefreshLoop and deepscan.Run at shutdown, so work in flight ends
	// before the store closes.
	wg.Go(func() {
		defer close(refreshDone)
		um.RefreshLoop(ctx, client, identity.MachineIdentifier)
	})
	// Bounded wait: once Listen returns the background loops have up to
	// shutdownWaitBudget to end. The log names one that is still running.
	defer waitForBackgroundLoops(&wg, refreshDone, schedDone)

	// WebSocket listener (blocks until context cancelled), the websocket
	// loop's phase after the startup connect.
	// Nobody knows whether a save reached the disk: the app ends and starts anew,
	// which writes the store's log again.
	lost := endWhenLost(ctx, st.Stopped(), cancel)

	adapter := &notifyAdapter{
		syncer:        syncer,
		cfg:           &cfg,
		users:         um,
		client:        client,
		announced:     new(recent.Keys),
		retries:       new(seedRetries),
		ignore:        ignorePolicy,
		resolveStalls: &resolveStallCounter{},
		metrics:       metrics,
	}
	wg.Go(func() { adapter.retries.run(ctx, adapter.seedAnnounced) })

	wsCfg := notify.DefaultConfig()
	wsCfg.Loop = live.websocket
	notify.NewListener(client, wsCfg).Listen(ctx, adapter)
	live.drain() // before the deferred waits, so no probe calls a stopping app healthy

	if lost.Load() {
		return 1
	}
	slog.Info("shutting down", "cause", context.Cause(ctx))
	return 0
}

// runDeepScan runs the deep scan scans delivers until ctx ends, beating loop
// on each tick of its C until the scan arrives. A nil loop, the scan off, is
// not beaten.
func runDeepScan(ctx context.Context, scans <-chan *deepscan.Scheduler, loop *health.Loop) {
	var tick <-chan time.Time
	if loop != nil {
		tick = loop.C()
	}
	for {
		select {
		case sched := <-scans:
			sched.Run(ctx)
			return
		case <-ctx.Done():
			return
		case <-tick:
			loop.Beat()
		}
	}
}

// seedDeepScan sets the last complete scan from stamp, and the deadline one
// gap after it or after start, before /metrics serves, so no scrape after a
// restart reads 0; deepscan.Deps.Stamp owns what the stamp holds. gap is the
// deep-scan lease, 0 with the scan off.
func seedDeepScan(m *obs.Metrics, stamp *scheduler.Stamp, gap time.Duration, start time.Time) {
	if gap <= 0 {
		return
	}
	from := start
	if rec, known := stamp.Last(); known {
		m.DeepScanSeeded(rec.Time)
		from = rec.Time
	}
	m.DeepScanDue(gap, from)
}

// listenOps binds the opt-in ops listener before any work, so a bad address
// stops the container at once instead of leaving it running with no page. An
// empty METRICS_LISTEN_ADDR opens nothing.
func listenOps(ctx context.Context, cfg *config, m *obs.Metrics, live *liveness) (*httpserver.Ops, error) {
	return httpserver.ListenOps(ctx, httpserver.OpsConfig{
		Metrics:      m.Handler(),
		Healthz:      newHealthz(live),
		Readyz:       live.readyz(),
		Setting:      "METRICS_LISTEN_ADDR",
		Addr:         cfg.metricsListenAddr,
		HostsSetting: "ALLOWED_HOSTS",
		Hosts:        cfg.allowedHosts,
	})
}

// newHealthz is the listener's GET /healthz.
func newHealthz(live *liveness) http.Handler {
	return health.CheckHandler(live.checks()...)
}

// serveOps serves ops until ctx ends; done closes once the server has shut
// down.
func serveOps(ctx context.Context, ops *httpserver.Ops) (done <-chan struct{}) {
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		if err := httpserver.RunWithOps(ctx, ops); err != nil {
			slog.Warn("ops listener stopped", "error", err)
		}
	}()
	return stopped
}

// storeFaultEvery spaces the log lines of a store that keeps failing. Each
// failure is counted.
const storeFaultEvery = time.Minute

// storeFault counts and logs the failures of the store in the words the alert
// rule reads.
func storeFault(m *obs.Metrics) func(err error, save bool) {
	var mu sync.Mutex
	var logged time.Time
	return func(err error, save bool) {
		m.CacheFailed()
		mu.Lock()
		defer mu.Unlock()
		if time.Since(logged) < storeFaultEvery {
			return
		}
		logged = time.Now()
		if save {
			slog.Error("cache save failed", "error", err)
			return
		}
		slog.Error("cache read failed", "error", err)
	}
}

// openStore opens the store in dataDir. A nil store ends the start with code.
func openStore(ctx context.Context, nightly store.Nightly, m *obs.Metrics, drain func()) (st *store.Store, code int) {
	st, err := store.Open(ctx, dataDir, version, nightly, storeFault(m))
	if err == nil {
		return st, 0
	}
	drain()
	if ctx.Err() != nil {
		slog.Info("shutdown requested during startup", "cause", context.Cause(ctx))
		return nil, 0
	}
	slog.Error("store.open.refused", "error", err, "fix", store.Fix(err))
	return nil, 1
}

// endWhenLost calls end when nobody knows whether a save reached the disk, and
// lost is true from then on.
func endWhenLost(ctx context.Context, stopped <-chan struct{}, end func()) (lost *atomic.Bool) {
	lost = new(atomic.Bool)
	go func() {
		select {
		case <-stopped:
			lost.Store(true)
			slog.Error("the disk failed at the end of a save, starting again")
			end()
		case <-ctx.Done():
		}
	}()
	return lost
}

// closeStore drains liveness, so Docker stops passing its probe, and closes the
// store.
func closeStore(st *store.Store, drain func()) {
	drain()
	ctx, cancel := context.WithTimeout(context.Background(), storeCloseBudget)
	defer cancel()
	if err := st.Close(ctx); err != nil {
		slog.Warn("store.close.failed", "error", err)
	}
}

// removeOldTokens deletes the file an earlier version kept every shared user's
// Plex token in.
func removeOldTokens(dir string) {
	err := os.Remove(filepath.Join(dir, "tokens.json"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("cannot remove tokens.json, which the app no longer uses", "error", filesafe.ReduceOSError(err))
	}
}

// syncerConfig is the part of cfg the syncer reads. TRIGGER_ON_SCAN becomes
// SeedNewEpisodes, the one switch for every path that seeds new episodes.
func syncerConfig(cfg *config, policy *ignore.Policy) tracksync.Config {
	return tracksync.Config{
		UpdateLevel:      cfg.updateLevel,
		UpdateStrategy:   cfg.updateStrategy,
		Ignore:           policy,
		SubtitleFloor:    cfg.subtitleTier,
		LanguageProfiles: cfg.languageProfiles,
		SeedNewEpisodes:  cfg.triggerOnScan,
	}
}

// waitForBackgroundLoops blocks until the user-token-refresh and scheduler
// loops join, or until shutdownWaitBudget elapses, whichever comes first. On
// timeout it logs which loops are still running so a stuck shutdown points at
// the laggard before the store closes.
func waitForBackgroundLoops(wg *sync.WaitGroup, refreshDone, schedDone <-chan struct{}) {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(shutdownWaitBudget):
		var stuck []string
		select {
		case <-refreshDone:
		default:
			stuck = append(stuck, "user-token-refresh")
		}
		select {
		case <-schedDone:
		default:
			stuck = append(stuck, "scheduler")
		}
		if len(stuck) == 0 {
			stuck = append(stuck, "nightly-backup")
		}
		slog.Warn("shutdown wait budget exceeded, closing the store anyway",
			"budget", shutdownWaitBudget, "still_running", stuck)
	}
}

// ---------------------------------------------------------------------------
// Initial connection (degraded start)
// ---------------------------------------------------------------------------
//
// Every subsystem needs the Plex connection and the admin user, so a degraded
// start serves nothing: it marks the app healthy and retries Plex.

const (
	startupBaseBackoff = 1 * time.Second
	startupMaxBackoff  = 30 * time.Second
)

// connectAndResolveAdmin verifies the Plex connection and resolves the admin
// user, retrying transient failures with capped, jittered exponential backoff. On the
// first transient failure it starts live (a degraded start), then keeps
// retrying until Plex answers. It is the websocket loop's first phase: it
// beats live's websocket loop after each attempt and through each backoff
// wait. An error isFatalStartupError calls fatal returns immediately so the
// caller can exit non-zero. Returns ctx.Err() when shutdown is signalled
// mid-retry.
func connectAndResolveAdmin(ctx context.Context, client *plex.Client, live *liveness) (*plex.ServerIdentity, *plex.User, error) {
	var degradedSince time.Time
	for delay := startupBaseBackoff; ; delay = min(httpclient.SafeDouble(delay), startupMaxBackoff) {
		identity, admin, err := connectOnce(ctx, client)
		live.websocket.Beat()
		if err == nil {
			if !degradedSince.IsZero() {
				slog.Info("plex connection recovered; leaving degraded state",
					"duration", time.Since(degradedSince).Round(time.Second).String())
			}
			return identity, admin, nil
		}
		if isFatalStartupError(err) {
			return nil, nil, err
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if !degradedSince.IsZero() {
			slog.Warn("plex still unreachable; retrying", "error", err)
		} else {
			// First transient failure: start healthy so the restart policy does
			// not crash-loop the container while Plex is unreachable, then keep
			// retrying.
			live.start()
			degradedSince = time.Now()
			slog.Warn("initial plex connection failed; starting in degraded state and retrying", "error", err)
		}
		if !notify.Wait(ctx, live.websocket, httpclient.JitteredBackoff(delay)) {
			return nil, nil, ctx.Err()
		}
	}
}

// connectOnce performs a single connect + admin-resolve attempt.
func connectOnce(ctx context.Context, client *plex.Client) (*plex.ServerIdentity, *plex.User, error) {
	identity, err := client.Identity(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("connecting to plex server: %w", err)
	}
	admin, err := client.LoggedUser(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("resolving admin user: %w", err)
	}
	return identity, admin, nil
}

// logConnected records the server identity and admin account read from
// Plex at startup.
func logConnected(identity *plex.ServerIdentity, admin *plex.User) {
	slog.Info("connected to plex server",
		"name", textsafe.SanitizeSingleLine(identity.FriendlyName),
		"id", textsafe.SanitizeSingleLine(identity.MachineIdentifier),
		"version", textsafe.SanitizeSingleLine(identity.Version))
	slog.Info("authenticated as admin user",
		"name", textsafe.SanitizeSingleLine(admin.Name),
		"id", textsafe.SanitizeSingleLine(admin.ID))
}

// isFatalStartupError reports whether an initial Plex connect/admin-resolve
// error is a configuration problem that will not resolve without operator
// action (so run() should exit) rather than a transient connectivity
// failure (so run() should start degraded and keep retrying). Fatal: a
// status or an answer the library's IsTransient does not report (a bad
// token, a 404 nothing Plex answered, a 429, a repeating 5xx such as 501,
// an answer carrying no Plex envelope), a server not serving the identity
// route, and a TLS failure httpclient.CauseOf names.
func isFatalStartupError(err error) bool {
	if statusErr, ok := errors.AsType[*plex.HTTPStatusError](err); ok {
		return !statusErr.IsTransient()
	}
	// A startup read whose answer carried no MediaContainer: a non-Plex
	// origin or a wrong base URL answered, and the same origin answers the
	// same way, so the library reports it not transient.
	if answer, ok := errors.AsType[*plexapi.UnknownAnswerError](err); ok {
		return !answer.IsTransient()
	}
	// The identity route is GET /: a Plex server that does not serve it is
	// not one this app can read, which no retry changes.
	if errors.Is(err, plexapi.ErrRouteNotServed) {
		return true
	}
	// TLS misconfiguration (e.g. a self-signed cert without PLEX_CA_CERT_PATH)
	// will not recover without a config change; other transport errors
	// (connection refused, DNS failure, timeout) may come back.
	return httpclient.CauseOf(err) == httpclient.CauseTLS
}

// ---------------------------------------------------------------------------
// WebSocket listener (adapter)
// ---------------------------------------------------------------------------

type episodeSkipper interface {
	ShouldSkipEpisode(ctx context.Context, ref *streams.Episode) (bool, error)
}

// notifyAdapter joins the notify listener to the syncer. It gates play
// events on cfg.triggerOnPlay; the syncer owns the seeding switch that
// timeline events follow. The handlers live here, not in tracksync, because
// the events are notify types and the ignore and dedup rules mix state with
// config.
type notifyAdapter struct {
	syncer *tracksync.Syncer
	cfg    *config
	users  *users.Manager
	client *plex.Client
	// announced remembers the episodes handled lately.
	announced *recent.Keys
	// retries asks again for the announced episodes that could not be handled.
	retries *seedRetries
	ignore  episodeSkipper
	// resolveStalls carries the identity-resolution failure run across
	// events so the expected failures stay quiet and a real stall speaks
	// once. A nil counter counts nothing (see resolveStallCounter).
	resolveStalls *resolveStallCounter
	metrics       *obs.Metrics
}

func (n *notifyAdapter) OnPlay(ctx context.Context, ev notify.PlayEvent) {
	if !n.cfg.triggerOnPlay {
		return
	}
	n.handlePlayEvent(ctx, ev)
}

func (n *notifyAdapter) OnTimeline(ctx context.Context, entries []notify.TimelineEntry) {
	n.handleTimeline(ctx, entries)
}

// OnConnection records the stream state; every drop leads to one reconnect.
func (n *notifyAdapter) OnConnection(_ context.Context, connected bool) {
	n.metrics.WebSocketConnected(connected)
	if !connected {
		n.metrics.WebSocketReconnect()
	}
}

// handlePlayEvent processes a single play session state notification.
func (n *notifyAdapter) handlePlayEvent(ctx context.Context, ev notify.PlayEvent) {
	if !notify.IsRelevantPlayEvent(ev) {
		return
	}

	userID, username, ok := n.resolvePlayEventUser(ctx, ev)
	n.metrics.PlayEvent(ok)
	if !ok {
		return
	}

	userClient := n.users.ClientForUser(userID, n.client)
	if userClient == nil {
		slog.Warn("play event: no per-user client available, skipping",
			"user", username, "key", textsafe.SanitizeSingleLine(ev.RatingKey))
		return
	}
	episode, err := userClient.Episode(ctx, plex.RatingKey(ev.RatingKey))
	if err != nil {
		// WARN, like the nil-client skip above: the event is dropped, and an
		// answer without the episode says nothing about it, so an
		// unreachable server must not read as idle at the default level.
		slog.Warn("play event: failed to fetch episode",
			"key", textsafe.SanitizeSingleLine(ev.RatingKey), "user", username, "error", err)
		return
	}
	if episode.Type != plex.TypeEpisode {
		return
	}

	// Plex re-announces the play. The store logs its own failures.
	if err := n.syncer.Observe(ctx, userID, episode, "play"); err != nil {
		level := slog.LevelDebug
		if errors.Is(err, ignore.ErrUnread) && ctx.Err() == nil {
			level = slog.LevelWarn
		}
		slog.Log(ctx, level, "play event: stopped before the choice was applied",
			"key", textsafe.SanitizeSingleLine(ev.RatingKey), "user", username, "error", err)
	}
}

// resolvePlayEventUser resolves the user from a play event's client
// identifier. It fails closed: with no client identifier or no resolvable
// session it returns ok=false and the caller skips the event, because a write
// under the admin's identity records the choice against the wrong user and
// mis-learns their profile. Reconcile never recovers a skip, since it replays
// recorded intents and a skip records none; Plex re-announcing an active
// session about every 10s does.
func (n *notifyAdapter) resolvePlayEventUser(ctx context.Context, ev notify.PlayEvent) (userID, username string, ok bool) {
	if ev.ClientIdentifier == "" {
		n.skipUnattributedPlayEvent(ev, errUnattributedNoClient)
		return "", "", false
	}
	uid, uname, err := n.client.UserFromSession(ctx, ev.ClientIdentifier)
	if err != nil {
		n.skipUnattributedPlayEvent(ev, err)
		return "", "", false
	}
	if r := n.resolveStalls.success(); r.recovered {
		slog.Info("play event: user resolution recovered",
			"after_consecutive_failures", r.after,
			"duration", r.duration.Round(time.Second).String())
		n.metrics.ResolutionRecovered()
	}
	// The account holder chooses the name and callers only log it.
	return uid, textsafe.SanitizeSingleLine(uname), true
}

// errUnattributedNoClient is the cause recorded when Plex sends a play
// notification with no clientIdentifier at all, leaving nothing to join
// against /status/sessions.
var errUnattributedNoClient = errors.New("event carries no client identifier")

// skipUnattributedPlayEvent records one fail-closed skip and escalates only
// when the run of skips says resolution has stopped working. The skip logs at
// Debug because it is expected and heals itself: Plex can announce playback
// 30s before /status/sessions carries the session, and an idle Plex Web
// client re-announces its last item for days after the session ends.
// resolveStallCounter decides which runs are worth a Warn.
func (n *notifyAdapter) skipUnattributedPlayEvent(ev notify.PlayEvent, cause error) {
	slog.Debug("play event: skipping, user not attributed",
		"client", textsafe.SanitizeSingleLine(ev.ClientIdentifier),
		"key", textsafe.SanitizeSingleLine(ev.RatingKey),
		"state", textsafe.SanitizeSingleLine(string(ev.State)),
		"error", textsafe.SanitizeSingleLine(cause.Error()))

	// A skip is either an ABSENCE (the session list was read and did not
	// carry this client, or the notification named no client to look up)
	// or an UNREADABLE session list. Only the second is evidence about
	// resolution itself.
	absent := errors.Is(cause, errUnattributedNoClient) ||
		errors.Is(cause, plex.ErrNoSessionForClient)

	if v := n.resolveStalls.miss(ev, !absent); v.stalled {
		slog.Warn("play event: user resolution stalled; no playback has been attributed for a sustained run",
			"cause", string(v.cause),
			"consecutive_failures", v.consecutive,
			"absent_pairs", v.absentPairs,
			"last_client", textsafe.SanitizeSingleLine(ev.ClientIdentifier),
			"last_key", textsafe.SanitizeSingleLine(ev.RatingKey))
		n.metrics.ResolutionStalled(string(v.cause))
	}
}

// resolveStallThreshold is the number of consecutive skips on an unreadable
// session list that means the list has stopped answering. Over 30 days of
// production traffic the longest run of skips was 12, so twenty clears the
// expected races, while a list that answers nothing crosses it in about three
// minutes of playback at Plex's ~10s notification cadence.
const resolveStallThreshold = 20

// resolveAbsentPairThreshold is the number of distinct (client, item) pairs
// absent from a readable session list that means the join is failing. It
// counts pairs, not events, because a stale announcer repeats one pair forever
// while a failing join yields a new pair per client and item. Five clears a
// household of simultaneously stale devices; the worst false alert had three.
const resolveAbsentPairThreshold = 5

// stallCause names why a run of unattributed play events is reportable.
// It rides on the Warn line so the operator is told which of the two
// states to go and look at, because they have different remedies.
type stallCause string

const (
	// causeSessionsUnreadable: the active-session list itself could not
	// be read, so no client can be attributed whatever it is doing. The
	// operator-actionable state, and the one the published alert's
	// advice fits: a token that lost its rights, or Plex not answering.
	causeSessionsUnreadable stallCause = obs.StallSessionsUnreadable

	// causeAllClientsAbsent: the list was read every time and several
	// distinct (client, item) pairs in the run were missing from it. A
	// readable list that carries none of them is the join failing, while
	// one pair missing repeatedly is that one client or that one item.
	causeAllClientsAbsent stallCause = obs.StallAllClientsAbsent
)

// resolveStallCounter tracks a run of unattributed play events so a stall is
// reported once per run, and never on run length or client count alone: a
// client whose session Plex removed keeps announcing one paused item, and
// that raised false alerts while /status/sessions answered correctly. It
// locks its own fields because notify.Handler permits a handler to hand work
// to a goroutine, so serial dispatch is no contract. A nil counter counts
// nothing and never escalates.
type resolveStallCounter struct {
	// absentPairs holds the distinct (client, item) pairs missing from a
	// readable session list. A set, so one client repeating one item
	// contributes once however many notifications it sends.
	absentPairs map[absentPair]struct{}
	// stalledAt is when the warned stall was reported; zero when none is.
	stalledAt time.Time
	// mu guards every field of this struct.
	mu     sync.Mutex
	misses int
	// unreadableRun is the tail of the run that could not read the
	// session list. Reset by any readable miss, so a single transient
	// read failure inside an otherwise-benign run cannot escalate it.
	unreadableRun int
	warned        bool
}

// absentPair identifies one thing that could not be attributed. A struct
// key rather than a joined string, so no client identifier containing the
// separator can forge another pair's identity.
type absentPair struct {
	client    string
	ratingKey string
}

// stallVerdict is miss's answer: whether this event makes the run
// reportable, the ground for reporting it, and the two counts the log
// line carries so an operator can tell the arms apart.
type stallVerdict struct {
	cause       stallCause
	consecutive int
	absentPairs int
	stalled     bool
}

// miss records an unattributed event and reports whether this is the one
// that makes the run reportable. Stalled is true at most once per run.
func (c *resolveStallCounter) miss(ev notify.PlayEvent, sessionsUnreadable bool) stallVerdict {
	if c == nil {
		return stallVerdict{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	c.misses++
	switch {
	case sessionsUnreadable:
		c.unreadableRun++
	case notify.IsPausedPlayEvent(ev):
		c.unreadableRun = 0
	default:
		c.unreadableRun = 0
		if c.absentPairs == nil {
			c.absentPairs = make(map[absentPair]struct{})
		}
		c.absentPairs[absentPair{client: ev.ClientIdentifier, ratingKey: ev.RatingKey}] = struct{}{}
	}

	v := stallVerdict{consecutive: c.misses, absentPairs: len(c.absentPairs)}
	if c.warned {
		return v
	}
	switch {
	case c.unreadableRun >= resolveStallThreshold:
		c.warned, v.stalled, v.cause = true, true, causeSessionsUnreadable
	case len(c.absentPairs) >= resolveAbsentPairThreshold:
		c.warned, v.stalled, v.cause = true, true, causeAllClientsAbsent
	}
	if v.stalled {
		c.stalledAt = time.Now()
	}
	return v
}

// stallRecovery is success's answer: whether the success ended a warned
// stall, with the run's length and how long the stall stood since it was
// reported.
type stallRecovery struct {
	after     int
	duration  time.Duration
	recovered bool
}

// success clears the run and reports whether it ended a stall that was
// warned about, so recovery is a positive log line rather than the
// absence of one.
func (c *resolveStallCounter) success() stallRecovery {
	if c == nil {
		return stallRecovery{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	r := stallRecovery{after: c.misses, recovered: c.warned}
	if c.warned {
		r.duration = time.Since(c.stalledAt)
	}
	c.misses, c.unreadableRun = 0, 0
	clear(c.absentPairs)
	c.warned, c.stalledAt = false, time.Time{}
	return r
}

func (n *notifyAdapter) handleTimeline(ctx context.Context, entries []notify.TimelineEntry) {
	if !n.syncer.SeedsNewEpisodes() {
		return
	}
	for i := range entries {
		if notify.IsRelevantTimelineEntry(&entries[i]) && !n.seedAnnounced(ctx, &entries[i]) {
			n.retries.add(&entries[i])
		}
	}
}

// seedAnnounced seeds the episode that entry announces, unless it was seeded
// lately or is left out. It reports false when it could not tell or not finish,
// and entry is to be asked for again.
func (n *notifyAdapter) seedAnnounced(ctx context.Context, entry *notify.TimelineEntry) bool {
	// Marked only below, once the entry is a real episode that is not
	// ignored, so no other entry holds back a later event for the item.
	if n.announced.Seen(entry.ItemID) {
		return true
	}

	episode, err := n.client.Episode(ctx, plex.RatingKey(entry.ItemID))
	if err != nil {
		slog.Debug("timeline: failed to fetch episode",
			"id", textsafe.SanitizeSingleLine(entry.ItemID), "error", err)
		return false
	}
	if episode.Type != plex.TypeEpisode {
		return true
	}
	if n.ignore != nil {
		skip, err := n.ignore.ShouldSkipEpisode(ctx, episode)
		if err != nil {
			slog.Debug("timeline: episode left alone for now", "episode", episode.ShortName(), "error", err)
			return false
		}
		if skip {
			return true
		}
	}

	// A retry and a new announcement can meet here: the one that seeds asks
	// again itself when it fails.
	if !n.announced.Mark(entry.ItemID) {
		return true
	}

	action := notify.TimelineAction(entry)

	slog.Info("library scan event detected",
		"episode", episode.ShortName(),
		"action", action)

	if err := n.syncer.SeedEpisode(ctx, episode, action); err != nil {
		slog.Debug("timeline: stopped before every user was seeded", "episode", episode.ShortName(), "error", err)
		n.announced.Forget(entry.ItemID)
		return false
	}
	return true
}
