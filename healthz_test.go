package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/plex-language-sync/internal/obs"
)

// The reasons /healthz and /readyz list, one fixed sentence per check.
const (
	reasonServing   = "the app is starting or shutting down"
	reasonWebSocket = "the Plex listener has stopped"
	reasonDeepScan  = "the deep scan stopped making progress"
	reasonLook      = "the app stopped looking at its data"
	reasonTicker    = "the app stopped updating its health state"
	reasonNotReady  = "the app has not opened /data or is shutting down"
)

// markerTime is the marker's modification time, the time of its last write.
func markerTime(t *testing.T, path string) time.Time {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime()
}

// backdate dates the marker age before written, its last write.
func backdate(t *testing.T, path string, written time.Time, age time.Duration) {
	t.Helper()
	at := written.Add(-age)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// healthz is one answer of the listener's GET /healthz or GET /readyz.
type healthz struct {
	Status  string   `json:"status"`
	Reasons []string `json:"reasons"`
	code    int
}

func getHealthz(t *testing.T, h http.Handler) healthz {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/healthz", http.NoBody))
	got := healthz{code: rec.Code}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("GET /healthz body %q: %v", rec.Body.String(), err)
	}
	return got
}

// TestHealthzRoute reads /healthz on the served listener. Not parallel: the
// liveness logs its verdict changes through the default logger.
func TestHealthzRoute(t *testing.T) {
	live := newTestLiveness(t)
	live.websocket.Beat()
	live.conditions.Beat()
	live.deepScan.Beat()
	base, _ := serveTestMetrics(t, obs.New("test"), live)
	url := base + "/healthz"

	read := func(when string) healthz {
		code, body, _ := get(t, http.MethodGet, url)
		got := healthz{code: code}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("GET /healthz %s, body %q: %v", when, body, err)
		}
		return got
	}
	if got := read("before start"); got.code != http.StatusServiceUnavailable || got.Status != "unhealthy" || !slices.Equal(got.Reasons, []string{reasonServing}) {
		t.Errorf("GET /healthz before start = %d %+v, want 503 unhealthy [%q]", got.code, got, reasonServing)
	}

	live.start()
	live.ownerRead() // the owner's tick, which this test does not run
	if got := read("once serving"); got.code != http.StatusOK || got.Status != "ok" || got.Reasons != nil {
		t.Errorf("GET /healthz once serving = %d %+v, want 200 ok with no reasons", got.code, got)
	}
	_, _, header := get(t, http.MethodGet, url)
	for name, want := range map[string]string{
		"Content-Type": "application/json", "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff",
	} {
		if v := header.Get(name); v != want {
			t.Errorf("GET /healthz %s = %q, want %q", name, v, want)
		}
	}
	if code, _, _ := get(t, http.MethodHead, url); code != http.StatusOK {
		t.Errorf("HEAD /healthz = %d, want 200", code)
	}
	if code, _, _ := get(t, http.MethodPost, url); code != http.StatusMethodNotAllowed {
		t.Errorf("POST /healthz = %d, want 405", code)
	}
}

// TestReadyzRoute reads /readyz on the served listener: 503 until the cache
// is open, 200 while the app is ready, and 503 from the drain.
func TestReadyzRoute(t *testing.T) {
	live := newTestLiveness(t)
	base, _ := serveTestMetrics(t, obs.New("test"), live)
	url := base + "/readyz"

	read := func(when string) healthz {
		code, body, _ := get(t, http.MethodGet, url)
		got := healthz{code: code}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("GET /readyz %s, body %q: %v", when, body, err)
		}
		return got
	}
	notReady := func(when string) {
		t.Helper()
		if got := read(when); got.code != http.StatusServiceUnavailable || got.Status != "unhealthy" || !slices.Equal(got.Reasons, []string{reasonNotReady}) {
			t.Errorf("GET /readyz %s = %d %+v, want 503 unhealthy [%q]", when, got.code, got, reasonNotReady)
		}
		if code, _, _ := get(t, http.MethodHead, url); code != http.StatusServiceUnavailable {
			t.Errorf("HEAD /readyz %s = %d, want 503", when, code)
		}
	}
	notReady("before the cache opens")
	live.ready()
	if got := read("once ready"); got.code != http.StatusOK || got.Status != "ok" || got.Reasons != nil {
		t.Errorf("GET /readyz once ready = %d %+v, want 200 ok with no reasons", got.code, got)
	}
	_, _, header := get(t, http.MethodGet, url)
	for name, want := range map[string]string{
		"Content-Type": "application/json", "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff",
	} {
		if v := header.Get(name); v != want {
			t.Errorf("GET /readyz %s = %q, want %q", name, v, want)
		}
	}
	if code, _, _ := get(t, http.MethodHead, url); code != http.StatusOK {
		t.Errorf("HEAD /readyz = %d, want 200", code)
	}
	live.drain()
	notReady("after the drain")
}

// verdicts reads /healthz and the health subcommand at one instant.
func verdicts(t *testing.T, h http.Handler, path string) (healthz, int) {
	t.Helper()
	return getHealthz(t, h), probe(t, path)
}

// agree fails unless /healthz and the probe give the same verdict, and
// /healthz lists exactly reasons.
func agree(t *testing.T, when string, h http.Handler, path string, reasons ...string) {
	t.Helper()
	got, code := verdicts(t, h, path)
	wantCode, wantProbe := http.StatusOK, 0
	if len(reasons) > 0 {
		wantCode, wantProbe = http.StatusServiceUnavailable, 1
	}
	if got.code != wantCode || !slices.Equal(got.Reasons, reasons) {
		t.Errorf("%s: GET /healthz = %d %q, want %d %q", when, got.code, got.Reasons, wantCode, reasons)
	}
	if code != wantProbe {
		t.Errorf("%s: probe = %d, want %d", when, code, wantProbe)
	}
}

// newAgreement wires a liveness, its owner and the listener's /healthz
// handler, every loop beaten once; stop ends the owner.
func newAgreement(t *testing.T) (live *liveness, h http.Handler, path string, stop context.CancelFunc) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "healthy")
	live = mustLiveness(t, path, defaultConfig())
	live.websocket.Beat()
	live.conditions.Beat()
	live.deepScan.Beat()
	ctx, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)
	go live.loops.Run(ctx)
	return live, newHealthz(live), path, stop
}

func TestHealthzAgreesWithTheProbe(t *testing.T) {
	t.Run("starting, serving and draining", func(t *testing.T) {
		capture.Default(t)
		synctest.Test(t, func(t *testing.T) {
			live, h, path, _ := newAgreement(t)
			synctest.Wait()
			agree(t, "before start", h, path, reasonServing)
			live.start()
			agree(t, "right after start, before the owner's next tick", h, path, reasonServing)
			time.Sleep(livenessTick)
			synctest.Wait()
			agree(t, "serving", h, path)
			live.drain()
			agree(t, "draining", h, path, reasonServing)
		})
	})

	for name, wedge := range map[string]struct {
		reason string
		lease  time.Duration
	}{
		"websocket":  {reasonWebSocket, websocketLease.Duration()},
		"deep_scan":  {reasonDeepScan, deepScanLease(defaultConfig()).Duration()},
		"conditions": {reasonLook, conditionsLease.Duration()},
	} {
		t.Run("wedged "+name, func(t *testing.T) {
			capture.Default(t)
			synctest.Test(t, func(t *testing.T) {
				live, h, path, _ := newAgreement(t)
				var others []*health.Loop
				for id, lp := range live.registered() {
					if id != name {
						others = append(others, lp)
					}
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go beatEvery(ctx, others...)
				live.start()

				time.Sleep(wedge.lease - livenessTick)
				synctest.Wait()
				agree(t, "before the "+name+" lease ran out", h, path)
				time.Sleep(livenessTick + markerLease.Duration())
				synctest.Wait()
				agree(t, "one marker lease after the "+name+" lease ran out", h, path, wedge.reason)
			})
		})
	}

	t.Run("ticker stopped", func(t *testing.T) {
		capture.Default(t)
		synctest.Test(t, func(t *testing.T) {
			live, h, path, stop := newAgreement(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go beatEvery(ctx, live.websocket, live.conditions, live.deepScan)
			live.start()
			time.Sleep(livenessTick)
			synctest.Wait()
			agree(t, "ticker running", h, path)

			stop()
			synctest.Wait()
			stopped, written := time.Now(), markerTime(t, path)
			for _, step := range []struct {
				when    string
				reasons []string
				age     time.Duration
			}{
				{"a tick inside the marker lease after the ticker stopped", nil, markerLease.Duration() - livenessTick},
				{"a tick past the marker lease after the ticker stopped", []string{reasonTicker}, markerLease.Duration() + livenessTick},
			} {
				time.Sleep(step.age - time.Since(stopped))
				synctest.Wait()
				// The bubble moves /healthz's clock only: age the file by as much.
				// A tick of margin covers the probe process's own start-up.
				backdate(t, path, written, step.age)
				agree(t, step.when, h, path, step.reasons...)
			}
		})
	})

	// A symlink planted at the marker path after the start fails every
	// refresh. The marker is never followed: the probe reads degraded mode and
	// /healthz keeps the verdict in memory, so a restart is not asked for, and
	// the failed write is logged once.
	for name, target := range map[string]func(path string) string{
		"marker unreadable":                      filepath.Base,
		"marker absent while the app is healthy": func(path string) string { return filepath.Join(filepath.Dir(path), "missing", "x") },
	} {
		t.Run(name, func(t *testing.T) {
			rec := capture.Default(t)
			synctest.Test(t, func(t *testing.T) {
				live, h, path, _ := newAgreement(t)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				go beatEvery(ctx, live.websocket, live.conditions, live.deepScan)
				live.start()
				time.Sleep(livenessTick)
				synctest.Wait()
				agree(t, "marker written", h, path)

				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target(path), path); err != nil {
					t.Fatal(err)
				}
				time.Sleep(3 * livenessTick)
				synctest.Wait()
				agree(t, "three ticks after a symlink took the marker's place", h, path)
			})
			if n := rec.CountExact("failed to create health marker"); n != 1 {
				t.Errorf("logged the failed marker write %d times, want once; got %v", n, rec.Messages())
			}
		})
	}

	t.Run("ticker stopped while the marker is absent", func(t *testing.T) {
		capture.Default(t)
		synctest.Test(t, func(t *testing.T) {
			live, h, path, stop := newAgreement(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go beatEvery(ctx, live.conditions)
			live.start()
			time.Sleep(websocketLease.Duration() + 2*livenessTick)
			synctest.Wait()
			live.deepScan.Beat()
			agree(t, "websocket loop stale", h, path, reasonWebSocket)

			stop()
			synctest.Wait()
			live.websocket.Beat()
			time.Sleep(markerLease.Duration() + time.Second)
			synctest.Wait()
			agree(t, "loops recovered with the ticker stopped", h, path, reasonTicker)
		})
	})
}

// What is wrong with the store turns the app red, by the name of its code, only when
// the library says that the app cannot write, and for as long as it stands.
func TestHealthzNamesWhatKeepsTheAppFromWriting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		live, h, path, stop := newAgreement(t)
		defer stop()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go beatEvery(ctx, live.websocket, live.conditions, live.deepScan)
		live.start()
		look := func(when string, found []health.Condition, reasons ...string) {
			t.Helper()
			live.wrong.Record(found)
			time.Sleep(livenessTick)
			synctest.Wait()
			agree(t, when, h, path, reasons...)
		}
		gone := health.Condition{Code: sqlitestore.CondGone, ID: "plex-language-sync", Level: health.LevelProblem, Since: time.Now()}
		damaged := gone
		damaged.Code = sqlitestore.CondDamaged
		look("with nothing wrong", nil)
		look("with a fault the app can write beside", []health.Condition{damaged})
		gone.Unhealthy = true
		look("with the folder gone", []health.Condition{damaged, gone},
			"store_gone: The file is no longer in its place, so nothing can be saved. Bring the disk or the folder back.")
		look("with the folder back", nil)
	})
}
