package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/slogx/capture"
	"github.com/cplieger/plex-language-sync/internal/deepscan"
	"github.com/cplieger/plex-language-sync/internal/notify"
	"github.com/cplieger/plex-language-sync/internal/obs"
	"github.com/cplieger/plex-language-sync/internal/plex"
)

// defaultConfig is the part of an install's config with every setting at its
// default that the liveness reads.
func defaultConfig() *config {
	return &config{schedulerEnabled: true, schedulerInterval: 24 * time.Hour}
}

// mustLiveness is newLiveness with its marker at path.
func mustLiveness(t testing.TB, path string, cfg *config) *liveness {
	t.Helper()
	live, err := newLiveness(path, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return live
}

// registered is live's loops by the id each was added under.
func (l *liveness) registered() map[string]*health.Loop {
	loops := map[string]*health.Loop{"websocket": l.websocket}
	if l.deepScan != nil {
		loops["deep_scan"] = l.deepScan
	}
	return loops
}

// healthProbeEnv names the marker path when probe runs this test binary as
// the health subcommand.
const healthProbeEnv = "PLEX_LANGUAGE_SYNC_TEST_HEALTH_MARKER"

// TestHealthSubcommandProcess is the health subcommand when probe runs this
// binary with healthProbeEnv set, and does nothing otherwise.
func TestHealthSubcommandProcess(t *testing.T) {
	if path := os.Getenv(healthProbeEnv); path != "" {
		runHealthProbe(path)
	}
}

// probe is the exit code of the image's health subcommand on the marker at
// path, run in a process of its own as Docker runs it. The subcommand measures
// the marker's age on the wall clock, which a synctest bubble does not move.
func probe(t testing.TB, path string) int {
	t.Helper()
	var stderr bytes.Buffer
	cmd := exec.Command(os.Args[0], "-test.run=^TestHealthSubcommandProcess$", "-test.count=1")
	// atexit_sleep_ms=0: under -race the child would otherwise sleep a
	// second at exit, once per probe.
	cmd.Env = append(os.Environ(), healthProbeEnv+"="+path, "GORACE=atexit_sleep_ms=0")
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return 0
	}
	if exitErr, ok := errors.AsType[*exec.ExitError](err); ok && strings.HasPrefix(stderr.String(), "unhealthy: ") {
		return exitErr.ExitCode()
	}
	t.Fatalf("health subcommand: %v, stderr %q", err, stderr.String())
	return -1
}

// beatEvery beats each loop every minute until ctx ends, standing in for
// loops that keep working.
func beatEvery(ctx context.Context, loops ...*health.Loop) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			for _, lp := range loops {
				lp.Beat()
			}
		}
	}
}

// The image's healthcheck reads the marker the app writes, in a folder a
// read-only root filesystem leaves writable, and fails it 30 seconds after
// the last refresh, the lease of the owner that sets the verdict.
func TestHealthMarker(t *testing.T) {
	t.Parallel()
	if want := "/dev/shm/plex-language-sync.healthy"; healthMarkerPath != want {
		t.Errorf("health marker = %q, want %q", healthMarkerPath, want)
	}
	if d := markerLease.Duration(); d != 30*time.Second {
		t.Errorf("marker lease = %v, want 30s", d)
	}
	live := mustLiveness(t, filepath.Join(t.TempDir(), "healthy"), defaultConfig())
	if d := live.loops.Lease().Duration(); d != markerLease.Duration() {
		t.Errorf("the owner's own lease = %v, want the marker lease %v", d, markerLease.Duration())
	}
}

func TestLeases(t *testing.T) {
	t.Parallel()
	// One two-minute beat interval plus one five-minute connect attempt.
	if d := websocketLease.Duration(); d != 7*time.Minute {
		t.Errorf("websocket lease = %v, want 7m", d)
	}
	tests := []struct {
		name     string
		cfg      config
		deepScan time.Duration
	}{
		// Two intervals plus the two hours one pass may take.
		{"default interval", config{schedulerEnabled: true, schedulerInterval: 24 * time.Hour}, 50 * time.Hour},
		{"six hours", config{schedulerEnabled: true, schedulerInterval: 6 * time.Hour}, 14 * time.Hour},
		{"scan off", config{schedulerEnabled: false}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if d := deepScanLease(&tt.cfg).Duration(); d != tt.deepScan {
				t.Errorf("deep scan lease = %v, want %v", d, tt.deepScan)
			}
		})
	}
}

// Each registered loop wedged in turn while the other keeps beating: it holds
// its lease, reads stale within a tick of the lease running out, fails the
// probe within the marker lease after that, and the log names it.
func TestLivenessWedgedLoopGoesStaleWithinOneLease(t *testing.T) {
	leases := map[string]time.Duration{
		"websocket": websocketLease.Duration(),
		"deep_scan": deepScanLease(defaultConfig()).Duration(),
	}
	for name, lease := range leases {
		t.Run(name, func(t *testing.T) {
			rec := capture.Default(t)
			synctest.Test(t, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "healthy")
				live := mustLiveness(t, path, defaultConfig())
				loops := live.registered()
				wedged := loops[name]
				var others []*health.Loop
				for id, lp := range loops {
					lp.Beat()
					if id != name {
						others = append(others, lp)
					}
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go live.loops.Run(ctx)
				go beatEvery(ctx, others...)
				live.start()

				time.Sleep(lease - livenessTick)
				synctest.Wait()
				if !wedged.Healthy() {
					t.Fatalf("%s read stale a tick before its lease ran out", name)
				}
				if got := probe(t, path); got != 0 {
					t.Fatalf("probe before the %s lease ran out = %d, want 0", name, got)
				}
				time.Sleep(2 * livenessTick)
				synctest.Wait()
				if wedged.Healthy() {
					t.Errorf("%s still healthy a tick after its lease ran out", name)
				}
				time.Sleep(markerLease.Duration())
				synctest.Wait()
				if got := probe(t, path); got != 1 {
					t.Errorf("probe one marker lease after the %s lease ran out = %d, want 1", name, got)
				}
			})
			if !rec.HasAttr("health.loop.stalled", "loop_id", name) {
				t.Errorf("no stall line naming loop %q; got %v", name, rec.Messages())
			}
		})
	}
}

// With DEEP_SCAN_INTERVAL=off no deep-scan loop is registered: /healthz has
// no deep-scan check, and the verdict follows the websocket loop alone.
func TestLivenessScanOffIsNotRegistered(t *testing.T) {
	t.Setenv("DEEP_SCAN_INTERVAL", "off")
	var cfg config
	cfg.schedulerInterval, cfg.schedulerEnabled = loadSchedulerInterval()
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "healthy")
		live := mustLiveness(t, path, &cfg)
		if live.deepScan != nil {
			t.Fatal("a deep-scan loop is registered with the scan off")
		}
		for _, c := range live.checks() {
			if c.Reason == reasonDeepScan {
				t.Errorf("/healthz checks the deep scan with the scan off")
			}
		}
		live.websocket.Beat()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go live.loops.Run(ctx)
		go beatEvery(ctx, live.websocket)
		live.start()

		time.Sleep(100 * time.Hour)
		synctest.Wait()
		if got := probe(t, path); got != 0 {
			t.Errorf("probe after 100h with the scan off = %d, want 0", got)
		}
	})
}

// The marker turns healthy only once the app can serve, and turns unhealthy
// for good at the drain, whatever the loops report.
func TestLivenessStartAndDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "healthy")
		live := mustLiveness(t, path, defaultConfig())
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go beatEvery(ctx, live.websocket, live.deepScan)
		go live.loops.Run(ctx)

		time.Sleep(time.Minute)
		synctest.Wait()
		if got := probe(t, path); got != 1 {
			t.Errorf("probe before start = %d, want 1", got)
		}
		live.start()
		time.Sleep(livenessTick)
		synctest.Wait()
		if got := probe(t, path); got != 0 {
			t.Errorf("probe a tick after start = %d, want 0", got)
		}
		live.drain()
		if got := probe(t, path); got != 1 {
			t.Errorf("probe right after the drain = %d, want 1", got)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if got := probe(t, path); got != 1 {
			t.Errorf("probe a minute after the drain = %d, want 1 (a tick must not restore it)", got)
		}
	})
}

// unreachablePlex is a client of a Plex nothing answers: every attempt is
// refused at once.
func unreachablePlex(t *testing.T) *plex.Client {
	t.Helper()
	client, err := plex.NewClient(plex.Options{ServerURL: "http://127.0.0.1:1", Token: masked.NewSecret("test-token")})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// An unreachable Plex at boot is the websocket loop's first phase, not a
// fault: the connect retry starts the app degraded and keeps the loop beating,
// and the deep scan, waiting for Plex, beats its own. A hundred hours of
// outage, past both leases, stay healthy.
func TestConnectAndResolveAdminLongOutageStaysHealthy(t *testing.T) {
	capture.Default(t)
	synctest.Test(t, func(t *testing.T) {
		client := unreachablePlex(t)
		path := filepath.Join(t.TempDir(), "healthy")
		live := mustLiveness(t, path, defaultConfig())
		h := newHealthz(live)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go live.loops.Run(ctx)
		go runDeepScan(ctx, make(chan *deepscan.Scheduler), live.deepScan)
		errc := make(chan error, 1)
		go func() {
			_, _, err := connectAndResolveAdmin(ctx, client, live)
			errc <- err
		}()

		time.Sleep(100 * time.Hour)
		synctest.Wait()
		agree(t, "a hundred hours into a Plex outage at boot", h, path)
		cancel()
		if err := <-errc; !errors.Is(err, context.Canceled) {
			t.Errorf("connectAndResolveAdmin after cancel = %v, want context.Canceled", err)
		}
	})
}

// A Plex that goes away after the start is the listener's reconnect phase:
// ten hours of failed dials, far past the websocket lease, stay healthy.
func TestListenLongOutageStaysHealthy(t *testing.T) {
	capture.Default(t)
	synctest.Test(t, func(t *testing.T) {
		client := unreachablePlex(t)
		path := filepath.Join(t.TempDir(), "healthy")
		live := mustLiveness(t, path, defaultConfig())
		h := newHealthz(live)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go live.loops.Run(ctx)
		go beatEvery(ctx, live.deepScan)
		live.start()
		cfg := notify.DefaultConfig()
		cfg.Loop = live.websocket
		done := make(chan struct{})
		go func() {
			defer close(done)
			notify.NewListener(client, cfg).Listen(ctx, &notifyAdapter{metrics: obs.New("test")})
		}()

		time.Sleep(10 * time.Hour)
		synctest.Wait()
		agree(t, "ten hours into a Plex outage while serving", h, path)
		cancel()
		<-done
	})
}

// A degraded start that ends logs the recovery with how long Plex was
// unreachable, measured from the first failed attempt. Plex answers only once
// the app has started degraded, so every try of the first attempt fails.
func TestConnectAndResolveAdminRecoveryLogsTheOutageDuration(t *testing.T) {
	rec := capture.Default(t)
	live := mustLiveness(t, filepath.Join(t.TempDir(), "healthy"), defaultConfig())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case !live.serving.Load():
			w.WriteHeader(http.StatusServiceUnavailable)
		case r.URL.Path == "/":
			_, _ = w.Write([]byte(`{"MediaContainer":{"friendlyName":"Plex","machineIdentifier":"abc","version":"1.40"}}`))
		case r.URL.Path == "/myplex/account":
			_, _ = w.Write([]byte(`{"username":"admin"}`))
		case r.URL.Path == "/accounts":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Account":[{"name":"admin","id":1}]}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	client, err := plex.NewClient(plex.Options{ServerURL: srv.URL, Token: masked.NewSecret("test-token")})
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	if _, _, err := connectAndResolveAdmin(t.Context(), client, live); err != nil {
		t.Fatalf("connectAndResolveAdmin = %v, want success on the retry", err)
	}
	elapsed := time.Since(start)
	raw, ok := rec.AttrValue("plex connection recovered; leaving degraded state", "duration")
	if !ok {
		t.Fatalf("no recovery line with a duration; got %v", rec.Messages())
	}
	got, err := time.ParseDuration(raw)
	if err != nil || got < startupBaseBackoff || got > elapsed.Round(time.Second) {
		t.Errorf("recovery duration = %q, want between %v and %v", raw, startupBaseBackoff, elapsed.Round(time.Second))
	}
}
