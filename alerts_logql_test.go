package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/go/apptest/alertrules"
	"github.com/cplieger/go/masked"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/slogx"
	"github.com/cplieger/go/slogx/capture"
	"github.com/cplieger/plex-language-sync/internal/cache"
	"github.com/cplieger/plex-language-sync/internal/deepscan"
	"github.com/cplieger/plex-language-sync/internal/notify"
	"github.com/cplieger/plex-language-sync/internal/plex"
	"github.com/cplieger/plex-language-sync/internal/testsupport/fakeapi"
	"github.com/cplieger/plex-language-sync/internal/testsupport/plexclient"
	"github.com/cplieger/plex-language-sync/internal/users"
)

// TestLogQLRules runs each path whose line alerts/logql.yaml reads and
// checks every rule against the lines the production handler writes. Not
// parallel: it swaps the process-global default logger.
func TestLogQLRules(t *testing.T) {
	lines := renderLines(t, func() {
		c := cache.New()
		mgr := users.NewManager(c, nil)
		mgr.Init(&plex.User{ID: "1", Name: "admin"})
		runCompleteDeepScan(t, c, mgr, failingSave(t))
		mgr.InitialRefreshWithRetry(t.Context(), sharedUsersTV(t, false), "machine-id", users.DefaultRefreshConfig())
		stallResolution()
		saveOnShutdown(func() {}, failingSave(t))
		logCacheRefusal(&cache.FileError{Name: "state.json", Err: errors.New("not a JSON object")})
	})
	for _, line := range lines {
		if alertrules.Matches(t, "alerts/logql.yaml", "PlexLanguageSyncErrorLog", line) && !strings.Contains(line, "level=ERROR") {
			t.Errorf("PlexLanguageSyncErrorLog selects a line that is not an ERROR: %s", line)
		}
	}
	alertrules.CheckLogQL(t, "alerts", alertrules.LogQL{
		Lines:       lines,
		Alternative: true,
		Unpaired: map[string]string{
			"PlexLanguageSyncErrorLog":      "PlexLanguageSyncWebSocketDown",
			"PlexLanguageSyncDown":          "PlexLanguageSyncErrorLog",
			"PlexLanguageSyncWebSocketDown": "PlexLanguageSyncErrorLog",
		},
		Released: map[string]string{
			"PlexLanguageSyncDeepScanStalled":     "",
			"PlexLanguageSyncTokenRefreshStalled": "",
			"PlexLanguageSyncErrorLog":            "",
			"PlexLanguageSyncResolutionStalled":   "",
			"PlexLanguageSyncCacheSaveFailed":     "",
		},
	})
}

// The start's refusal of a cache file is one ERROR line the ErrorLog rule
// selects. Not parallel: it swaps the process-global default logger.
func TestErrorLogRuleSelectsTheCacheRefusal(t *testing.T) {
	lines := renderLines(t, func() {
		logCacheRefusal(&cache.FileError{Name: "state.json", Err: errors.New("not a JSON object")})
	})
	if len(lines) != 1 || !strings.Contains(lines[0], "cache.file.refused") {
		t.Fatalf("the refusal wrote %q, want one cache.file.refused line", lines)
	}
	if !alertrules.Matches(t, "alerts/logql.yaml", "PlexLanguageSyncErrorLog", lines[0]) {
		t.Errorf("PlexLanguageSyncErrorLog does not select the cache refusal: %s", lines[0])
	}
}

// Each save path's failure line fires PlexLanguageSyncCacheSaveFailed, and a
// save that succeeds or another failure writes none. Not parallel: it swaps
// the process-global default logger.
func TestCacheSaveFailedRuleMatchesEveryFailedSave(t *testing.T) {
	for _, tt := range []struct {
		run  func(t *testing.T)
		name string
		logs string
		want int
	}{
		{name: "deep scan save fails", want: 1, run: func(t *testing.T) {
			c := cache.New()
			runCompleteDeepScan(t, c, users.NewManager(c, nil), failingSave(t))
		}},
		{name: "deep scan save succeeds", want: 0, run: func(t *testing.T) {
			c := cache.New()
			runCompleteDeepScan(t, c, users.NewManager(c, nil), (&persister{cache: c, dir: t.TempDir()}).save)
		}},
		{name: "shutdown save fails", want: 1, run: func(t *testing.T) { saveOnShutdown(func() {}, failingSave(t)) }},
		{name: "token refresh fails", logs: "failed to refresh shared user tokens", run: func(t *testing.T) {
			mgr := users.NewManager(cache.New(), nil)
			mgr.Init(&plex.User{ID: "1", Name: "admin"})
			mgr.InitialRefreshWithRetry(t.Context(), sharedUsersTV(t, true), "machine-id", users.RefreshConfig{MaxAttempts: 1})
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lines := renderLines(t, func() { tt.run(t) })
			if !strings.Contains(strings.Join(lines, "\n"), tt.logs) {
				t.Fatalf("the log lacks %q:\n%s", tt.logs, strings.Join(lines, "\n"))
			}
			got := 0
			for _, line := range lines {
				if alertrules.Matches(t, "alerts/logql.yaml", "PlexLanguageSyncCacheSaveFailed", line) {
					got++
				}
			}
			if got != tt.want {
				t.Errorf("%d lines match the rule, want %d; log:\n%s", got, tt.want, strings.Join(lines, "\n"))
			}
		})
	}
}

// renderLines returns the lines run writes through the production handler at
// LOG_LEVEL=info, the level the LogQL rules need.
func renderLines(t *testing.T, run func()) []string {
	t.Helper()
	var buf bytes.Buffer
	h, _ := slogx.NewHandler(slogx.Options{Output: &buf, Level: slog.LevelInfo})
	capture.SwapDefault(t, slog.New(h))
	run()
	return strings.Split(strings.TrimSpace(buf.String()), "\n")
}

// runCompleteDeepScan runs one deep scan over an empty library that ends
// with save; the stamp holds no record, so the pass starts at once.
func runCompleteDeepScan(t *testing.T, c *cache.Cache, mgr *users.Manager, save func() error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	saved := false
	sched := deepscan.New(deepscan.Config{Enable: true, Interval: time.Hour}, &deepscan.Deps{
		Plex: &fakeapi.Plex{}, Cache: c, Stamp: scheduler.NewStamp(filepath.Join(t.TempDir(), "stamp")),
		UserClient: func(string) deepscan.EpisodeReader { return nil },
		Sync:       newTimelineSyncer(c, mgr, false),
		SaveCache:  func() error { saved = true; cancel(); return save() },
	})
	sched.Run(ctx)
	if !saved {
		t.Fatal("the deep scan pass did not reach its cache save")
	}
}

// sharedUsersTV is an admin client whose plex.tv answers one shared user, or
// 500 when failing.
func sharedUsersTV(t *testing.T, failing bool) *plex.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if failing {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<MediaContainer><SharedServer id="1" username="friend1" userID="100" accessToken="token-100"/></MediaContainer>`))
	}))
	t.Cleanup(srv.Close)
	base, _ := url.Parse("http://plex:32400")
	return plexclient.NewFromHTTP(base, masked.NewSecret("admin-token"), plexclient.Options{TV: plexclient.TVClient(srv)})
}

func stallResolution() {
	adapter := &notifyAdapter{cfg: &config{}, resolveStalls: &resolveStallCounter{}}
	ev := notify.PlayEvent{State: "playing", RatingKey: "100", ClientIdentifier: "client-A"}
	for range resolveStallThreshold {
		adapter.skipUnattributedPlayEvent(ev, errSessionsUnreadable)
	}
}

// failingSave is the app's save into a cache directory that is a file.
func failingSave(t *testing.T) func() error {
	return (&persister{cache: cache.New(), dir: fileAsDir(t)}).save
}

func fileAsDir(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
