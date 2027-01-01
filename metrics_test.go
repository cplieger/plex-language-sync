package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/plex-language-sync/internal/notify"
	"github.com/cplieger/plex-language-sync/internal/obs"
	"github.com/cplieger/plex-language-sync/internal/store"
	"github.com/cplieger/plex-language-sync/internal/testsupport/metrictest"
	"github.com/cplieger/plexapi/v4/plextest"
)

func TestLoadMetricsListenAddr(t *testing.T) {
	tests := []struct{ name, raw, want string }{
		{name: "unset", raw: "", want: ""},
		{name: "plain", raw: "127.0.0.1:9471", want: "127.0.0.1:9471"},
		{name: "invisible edge bytes", raw: " \u200b127.0.0.1:9471\t\u00a0", want: "127.0.0.1:9471"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("METRICS_LISTEN_ADDR", tt.raw)
			if got := loadMetricsListenAddr(); got != tt.want {
				t.Errorf("loadMetricsListenAddr() with %q = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}

// Not parallel at the top: one case sets the environment.
func TestListenOps(t *testing.T) {
	t.Run("unset binds nothing", func(t *testing.T) {
		t.Parallel()
		ms, err := listenOps(t.Context(), &config{}, obs.New("test"), newTestLiveness(t))
		if err != nil || ms.Addr() != nil {
			t.Errorf("listenOps(\"\") = %v, %v; want no listener and no error", ms.Addr(), err)
		}
	})
	t.Run("a trimmed address binds", func(t *testing.T) {
		t.Setenv("METRICS_LISTEN_ADDR", " 127.0.0.1:0\t")
		ms, err := listenOps(t.Context(), &config{metricsListenAddr: loadMetricsListenAddr()}, obs.New("test"), newTestLiveness(t))
		if err != nil {
			t.Fatalf("listenOps: %v", err)
		}
		if host, _, _ := net.SplitHostPort(ms.Addr().String()); host != "127.0.0.1" {
			t.Errorf("bound %s, want 127.0.0.1", ms.Addr())
		}
	})
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { taken.Close() })
	// Each refusal names the setting and its reason, never the address, which
	// a miswired Compose entry can fill with the token.
	for addr, tc := range map[string]struct{ secret, reason string }{
		"sentinel-bind-token":       {"sentinel-bind-token", "missing port in address"},
		"tok:sentinel-bind-token:1": {"sentinel-bind-token", "too many colons in address"},
		":sentinel-bind-token":      {"sentinel-bind-token", "the host or port does not resolve"},
		taken.Addr().String():       {taken.Addr().String(), "port already in use"},
	} {
		t.Run(addr, func(t *testing.T) {
			t.Parallel()
			ms, err := listenOps(t.Context(), &config{metricsListenAddr: addr}, obs.New("test"), newTestLiveness(t))
			if err == nil {
				t.Fatalf("listenOps(%q) bound %s, want an error", addr, ms.Addr())
			}
			assertBindError(t, err, tc.secret, tc.reason)
		})
	}
	t.Run("a stop during the in-use retry", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(300*time.Millisecond, cancel)
		addr := taken.Addr().String()
		ms, err := listenOps(ctx, &config{metricsListenAddr: addr}, obs.New("test"), newTestLiveness(t))
		if err == nil {
			t.Fatalf("listenOps(%q) bound %s, want an error", addr, ms.Addr())
		}
		assertBindError(t, err, addr, "interrupted before the listener was bound")
	})
}

// assertBindError checks err is the bind refusal for reason, and that no
// rendering of it carries secret.
func assertBindError(t *testing.T, err error, secret, reason string) {
	t.Helper()
	if want := "httpserver: cannot listen on METRICS_LISTEN_ADDR: " + reason; err.Error() != want {
		t.Errorf("error %q, want %q", err, want)
	}
	if shown := fmt.Sprintf("%v %+v %#v", err, err, err); strings.Contains(shown, secret) {
		t.Errorf("error renders %q, which carries %q from the address", shown, secret)
	}
}

// newTestLiveness is a liveness with its marker in a test folder.
func newTestLiveness(t *testing.T) *liveness {
	t.Helper()
	return mustLiveness(t, filepath.Join(t.TempDir(), "healthy"), defaultConfig())
}

// serveTestMetrics serves the metrics listener on a free loopback port and
// returns its base URL; stop shuts it down and waits, and runs at cleanup.
func serveTestMetrics(t *testing.T, m *obs.Metrics, live *liveness) (base string, stop func()) {
	t.Helper()
	ms, err := listenOps(t.Context(), &config{metricsListenAddr: "127.0.0.1:0"}, m, live)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := serveOps(ctx, ms)
	stop = sync.OnceFunc(func() { cancel(); <-done })
	t.Cleanup(stop)
	return "http://" + ms.Addr().String(), stop
}

// get sends method to url and returns the status and body.
func get(t *testing.T, method, url string) (code int, body []byte, header http.Header) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: read body: %v", method, url, err)
	}
	return resp.StatusCode, body, resp.Header
}

// Scrapes and probes log at Debug, any other request at INFO, so a scrape
// every few seconds adds no INFO line. Not parallel: it reads the default
// logger.
func TestServeMetricsLogsStraysButNotScrapes(t *testing.T) {
	rec := capture.Default(t)
	base, stop := serveTestMetrics(t, obs.New("test"), newTestLiveness(t))
	for _, path := range []string{"/metrics", "/healthz", "/stray"} {
		get(t, http.MethodGet, base+path)
	}
	// The shutdown waits for every handler, so each access line is written.
	stop()

	lines := map[slog.Level][]string{}
	for _, r := range rec.Records() {
		if r.Message != "httpserver.request.answered" {
			continue
		}
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "path" {
				lines[r.Level] = append(lines[r.Level], a.Value.String())
			}
			return true
		})
	}
	if got, want := lines[slog.LevelDebug], []string{"/metrics", "/healthz"}; !slices.Equal(got, want) {
		t.Errorf("Debug access lines = %q, want %q", got, want)
	}
	if got, want := lines[slog.LevelInfo], []string{"/stray"}; !slices.Equal(got, want) {
		t.Errorf("INFO access lines = %q, want %q", got, want)
	}
}

// swap sets a package variable for the length of the test.
func swap(t *testing.T, at *string, to string) {
	t.Helper()
	was := *at
	*at = to
	t.Cleanup(func() { *at = was })
}

// Not parallel: run installs its own default logger, restored at cleanup.
func TestRunExitsOnAnUnbindableOpsAddr(t *testing.T) {
	capture.Default(t)
	folder := t.TempDir()
	swap(t, &dataDir, folder)
	swap(t, &healthMarkerPath, filepath.Join(t.TempDir(), "healthy"))
	setPlexEnv(t, plextest.New(t).URL()) // refuses the token, so a start that goes on ends there
	t.Setenv("METRICS_LISTEN_ADDR", "not an address")
	if got := run(); got != 1 {
		t.Errorf("run() = %d with an unbindable METRICS_LISTEN_ADDR, want 1", got)
	}
	if left, err := os.ReadDir(folder); err != nil || len(left) != 0 {
		t.Errorf("run() went on past the listener: its folder holds %v (error %v), want nothing", left, err)
	}
}

// stampAt returns a Stamp holding one complete run dated at. Record always
// stamps the current time, so backdating writes the file format directly.
func stampAt(t *testing.T, at time.Time) *scheduler.Stamp {
	t.Helper()
	path := filepath.Join(t.TempDir(), "last-run")
	if err := os.WriteFile(path, []byte(at.UTC().Format(time.RFC3339Nano)+" ok\n"), 0o600); err != nil {
		t.Fatalf("seed stamp: %v", err)
	}
	return scheduler.NewStamp(path)
}

func TestSeedDeepScanFromTheStamp(t *testing.T) {
	t.Parallel()
	const lastSuccess = "plex_language_sync_deep_scan_last_success_timestamp_seconds"
	const deadline = "plex_language_sync_deep_scan_deadline_timestamp_seconds"
	const runs = "plex_language_sync_deep_scan_runs_total"
	// The default 24h interval: two intervals plus the 2h a pass may take.
	gap := deepScanLease(defaultConfig()).Duration()
	if gap != 50*time.Hour {
		t.Fatalf("default deep-scan gap = %v, want 50h", gap)
	}
	start := time.Now().Truncate(time.Second)
	for _, age := range []time.Duration{time.Hour, 72 * time.Hour} {
		t.Run(age.String()+" old", func(t *testing.T) {
			t.Parallel()
			at := start.Add(-age)
			m := obs.New("test")
			seedDeepScan(m, stampAt(t, at), gap, start)
			if got := metrictest.Value(t, m, lastSuccess); got != float64(at.Unix()) {
				t.Errorf("the last complete scan = %v, want the record's %d", got, at.Unix())
			}
			if got, want := metrictest.Value(t, m, deadline), float64(at.Add(gap).Unix()); got != want {
				t.Errorf("the deadline = %v, want %v, 50h after the record", got, want)
			}
			for _, outcome := range []string{"complete", "incomplete"} {
				if got := metrictest.Value(t, m, runs, outcome); got != 0 {
					t.Errorf("seeding counted %v %s runs, want 0", got, outcome)
				}
			}
		})
	}
	t.Run("no record", func(t *testing.T) {
		t.Parallel()
		m := obs.New("test")
		seedDeepScan(m, scheduler.NewStamp(filepath.Join(t.TempDir(), "last-run")), gap, start)
		if got := metrictest.Value(t, m, lastSuccess); got != 0 {
			t.Errorf("the last complete scan = %v with no record, want 0", got)
		}
		if got, want := metrictest.Value(t, m, deadline), float64(start.Add(gap).Unix()); got != want {
			t.Errorf("the deadline with no record = %v, want %v, 50h after the start", got, want)
		}
	})
	t.Run("scan off", func(t *testing.T) {
		t.Parallel()
		m := obs.New("test")
		seedDeepScan(m, stampAt(t, start.Add(-time.Hour)), 0, start)
		if got := metrictest.Value(t, m, lastSuccess); got != 0 {
			t.Errorf("the last complete scan = %v with the scan off, want 0", got)
		}
		if got := metrictest.Value(t, m, deadline); got != 0 {
			t.Errorf("the deadline with the scan off = %v, want 0", got)
		}
	})
}

func TestServeMetrics(t *testing.T) {
	t.Parallel()
	base, _ := serveTestMetrics(t, obs.New("test"), newTestLiveness(t))

	if code, _, _ := get(t, http.MethodGet, base+"/healthz"); code != http.StatusServiceUnavailable {
		t.Errorf("GET /healthz before the app serves = %d, want 503", code)
	}
	code, body, _ := get(t, http.MethodGet, base+"/metrics")
	if code != http.StatusOK {
		t.Errorf("GET /metrics = %d, want 200", code)
	}
	for _, family := range []string{"plex_language_sync_websocket_connected", "process_start_time_seconds"} {
		if !strings.Contains(string(body), "# TYPE "+family+" ") {
			t.Errorf("/metrics carries no %s family", family)
		}
	}
	if sample := "\nplex_language_sync_build_info{version=\"test\"} 1\n"; !strings.Contains(string(body), sample) {
		t.Errorf("/metrics carries no sample %q", strings.TrimSpace(sample))
	}
	if code, _, _ := get(t, http.MethodPost, base+"/metrics"); code != http.StatusMethodNotAllowed {
		t.Errorf("POST /metrics = %d, want 405", code)
	}
	if code, _, _ := get(t, http.MethodGet, base+"/"); code != http.StatusNotFound {
		t.Errorf("GET / = %d, want 404: the listener serves only /metrics and /healthz", code)
	}
}

func TestNotifyAdapterRecordsConnectionState(t *testing.T) {
	t.Parallel()
	m := obs.New("test")
	adapter := &notifyAdapter{metrics: m}
	adapter.OnConnection(t.Context(), true)
	if got := metrictest.Value(t, m, "plex_language_sync_websocket_connected"); got != 1 {
		t.Errorf("connected = %v after the handshake, want 1", got)
	}
	adapter.OnConnection(t.Context(), false)
	if got := metrictest.Value(t, m, "plex_language_sync_websocket_connected"); got != 0 {
		t.Errorf("connected = %v after a drop, want 0", got)
	}
	if got := metrictest.Value(t, m, "plex_language_sync_websocket_reconnects_total"); got != 1 {
		t.Errorf("reconnects = %v after one drop, want 1", got)
	}
}

func TestPlayEventsCountedByOutcome(t *testing.T) {
	t.Parallel()
	m := obs.New("test")
	_, client := newPlayServer(t)
	adapter, _ := newPlayAdapter(t, client)
	adapter.metrics = m

	adapter.OnPlay(t.Context(), playOfFirst)
	adapter.OnPlay(t.Context(), notify.PlayEvent{State: "playing", RatingKey: "2001"})
	adapter.OnPlay(t.Context(), notify.PlayEvent{State: "stopped", RatingKey: "2001", ClientIdentifier: "mac-A"})

	if got := metrictest.Value(t, m, "plex_language_sync_play_events_total", "attributed"); got != 1 {
		t.Errorf("attributed = %v, want 1", got)
	}
	if got := metrictest.Value(t, m, "plex_language_sync_play_events_total", "skipped"); got != 1 {
		t.Errorf("skipped = %v, want 1 (an irrelevant event is not a play event)", got)
	}
}

// Not parallel: skipUnattributedPlayEvent logs through the default logger.
func TestResolutionStallGaugeHoldsUntilRecovery(t *testing.T) {
	rec := capture.Default(t)
	m := obs.New("test")
	_, client := newPlayServer(t)
	adapter, _ := newPlayAdapter(t, client)
	adapter.metrics, adapter.resolveStalls = m, &resolveStallCounter{}
	const family = "plex_language_sync_user_resolution_stalled"

	ev := notify.PlayEvent{State: "playing", RatingKey: "2001", ClientIdentifier: "mac-A"}
	for range resolveStallThreshold {
		adapter.skipUnattributedPlayEvent(ev, errSessionsUnreadable)
	}
	if got := metrictest.Value(t, m, family, obs.StallSessionsUnreadable); got != 1 {
		t.Errorf("stalled{sessions_unreadable} = %v after the stall, want 1", got)
	}
	adapter.OnPlay(t.Context(), playOfFirst)
	if got := metrictest.Value(t, m, family, obs.StallSessionsUnreadable); got != 0 {
		t.Errorf("stalled{sessions_unreadable} = %v after an attributed play, want 0", got)
	}
	if _, ok := rec.AttrValue("user resolution recovered", "duration"); !ok {
		t.Errorf("the recovery line carries no duration; got %v", rec.Messages())
	}
}

// Every failure counts, and the log has one line a minute. Not parallel: it
// swaps the default logger.
func TestStoreFaultCountsEachSaveAndLogsOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := capture.Default(t)
		m := obs.New("test")
		fault := storeFault(m)
		full := errors.New("the disk is full")
		fault(full, true)
		fault(full, true)
		fault(full, false)
		if got := metrictest.Value(t, m, "plex_language_sync_cache_save_failures_total"); got != 3 {
			t.Errorf("cache failures = %v, want 3", got)
		}
		if got := rec.CountLevel(slog.LevelError, "cache save failed"); got != 1 {
			t.Errorf("%d lines within a minute, want 1", got)
		}
		time.Sleep(storeFaultEvery)
		fault(full, true)
		if got := rec.CountLevel(slog.LevelError, "cache save failed"); got != 2 {
			t.Errorf("%d lines after a minute, want 2", got)
		}
		time.Sleep(storeFaultEvery)
		fault(full, false)
		if got := rec.CountLevel(slog.LevelError, "cache read failed"); got != 1 {
			t.Errorf("%d lines of a failed read, want 1", got)
		}
	})
}

func TestTheAppEndsWhenTheStoreLosesTrack(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	lost := endWhenLost(ctx, stopped, cancel)
	if lost.Load() || ctx.Err() != nil {
		t.Fatal("the app ends without a reason")
	}
	close(stopped)
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the app goes on with a store that takes nothing")
	}
	if !lost.Load() {
		t.Error("run would answer 0, so a restart policy on-failure does not start the app again")
	}
}

// A store that cannot be opened stops the start with an ERROR line, and a stop
// that comes meanwhile is no fault. Not parallel: it swaps the default logger.
func TestAStoreThatDoesNotOpenEndsTheStart(t *testing.T) {
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for name, tc := range map[string]struct {
		ctx          context.Context
		code, errors int
	}{
		"a damaged file":            {ctx: t.Context(), code: 1, errors: 1},
		"a stop during the opening": {ctx: ended, code: 0, errors: 0},
	} {
		t.Run(name, func(t *testing.T) {
			rec := capture.Default(t)
			swap(t, &dataDir, t.TempDir())
			live := filepath.Join(dataDir, "sqlite-live")
			if err := os.Mkdir(live, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(live, "plex-language-sync.db"), []byte("no database"), 0o600); err != nil {
				t.Fatal(err)
			}
			st, code := openStore(tc.ctx, store.Nightly{}, nil, func() {})
			if st != nil || code != tc.code {
				t.Errorf("openStore = %v, %d, want no store and %d", st, code, tc.code)
			}
			if got := rec.CountLevel(slog.LevelError, ""); got != tc.errors {
				t.Errorf("%d ERROR lines, want %d: %q", got, tc.errors, rec.Messages())
			}
			if got := rec.CountLevel(slog.LevelError, "store.open.refused"); got != tc.errors {
				t.Errorf("%d lines store.open.refused, want %d: %q", got, tc.errors, rec.Messages())
			}
		})
	}
}

func TestTheOldTokenFileGoes(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "tokens.json")
	if err := os.WriteFile(old, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	removeOldTokens(dir)
	if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("tokens.json is still there: %v", err)
	}
}

func TestListenOpsAppliesAllowedHosts(t *testing.T) {
	setPlexEnv(t, "http://plex.invalid:32400")
	t.Setenv("METRICS_LISTEN_ADDR", "127.0.0.1:0")
	t.Setenv("ALLOWED_HOSTS", "other.example, plex-language-sync")
	cfg := loadConfig()
	ctx, cancel := context.WithCancel(t.Context())
	ops, err := listenOps(ctx, &cfg, obs.New("test"), newTestLiveness(t))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := serveOps(ctx, ops)
	t.Cleanup(func() { cancel(); <-done })
	for host, want := range map[string]int{
		"plex-language-sync:9471": http.StatusOK,
		"192.0.2.10:9471":         http.StatusOK,
		"attacker.example":        http.StatusForbidden,
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ops.Addr().String()+"/metrics", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("Host %q = %d, want %d", host, resp.StatusCode, want)
		}
	}
}
