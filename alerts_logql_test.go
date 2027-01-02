package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/apptest/alertrules"
	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/core/slogx"
	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/sqlitestore/backup"
	"github.com/cplieger/go/sqlitestore/storecmd"
	"github.com/cplieger/plex-language-sync/internal/deepscan"
	"github.com/cplieger/plex-language-sync/internal/notify"
	"github.com/cplieger/plex-language-sync/internal/plex"
	"github.com/cplieger/plex-language-sync/internal/recent"
	"github.com/cplieger/plex-language-sync/internal/store"
	"github.com/cplieger/plex-language-sync/internal/testsupport/fakeapi"
	"github.com/cplieger/plex-language-sync/internal/testsupport/plexclient"
	"github.com/cplieger/plex-language-sync/internal/users"
)

// TestLogQLRules runs each path whose line alerts/logql.yaml reads and
// checks every rule against the lines the production handler writes. Not
// parallel: it swaps the process-global default logger.
func TestLogQLRules(t *testing.T) {
	lines := renderLines(t, func() {
		mgr := users.NewManager(nil)
		mgr.Init(&plex.User{ID: "1", Name: "admin"})
		runCompleteDeepScan(t, mgr)
		mgr.InitialRefresh(t.Context(), sharedUsersTV(t, false), "machine-id")
		stallResolution()
		storeFault(nil)(errors.New("the disk is full"), true)
		failBackup(t)
		makeBackup(t)
		damageStore(t)
		loseStore(t)
		fillDisk(t)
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
			"PlexLanguageSyncBackupLate":          "",
			"PlexLanguageSyncStoreDamaged":        "",
			"PlexLanguageSyncStoreGone":           "",
			"PlexLanguageSyncStoreSavesFailing":   "",
		},
	})
}

// The lines of a failed save and a failed read fire
// PlexLanguageSyncCacheSaveFailed, and nothing else does. Not parallel: it swaps
// the process-global default logger.
func TestCacheSaveFailedRuleMatchesEveryFailedSave(t *testing.T) {
	for _, tt := range []struct {
		run  func(t *testing.T)
		name string
		logs string
		want int
	}{
		{name: "a save fails", want: 1, run: func(*testing.T) { storeFault(nil)(errors.New("full"), true) }},
		{name: "a read fails", want: 1, run: func(*testing.T) { storeFault(nil)(errors.New("full"), false) }},
		{name: "a deep scan ends well", want: 0, logs: "deep analysis completed", run: func(t *testing.T) {
			runCompleteDeepScan(t, users.NewManager(nil))
		}},
		{name: "token refresh fails", logs: "failed to refresh shared user tokens", run: func(t *testing.T) {
			mgr := users.NewManager(nil)
			mgr.Init(&plex.User{ID: "1", Name: "admin"})
			mgr.InitialRefresh(t.Context(), sharedUsersTV(t, true), "machine-id")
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
	h, _, _ := slogx.NewHandler(slogx.Options{Output: &buf, Format: slogx.Text, Level: slog.LevelInfo})
	capture.SwapDefault(t, slog.New(h))
	run()
	return strings.Split(strings.TrimSpace(buf.String()), "\n")
}

// failBackup runs a nightly backup with a file where its folder goes.
func failBackup(t *testing.T) {
	t.Helper()
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, "backups"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	backups, err := backup.New(store.Backups(folder, "test", store.Nightly{}, func() *sqlitestore.Set { return nil }))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backups.Run(t.Context(), backup.Nightly, ""); err == nil {
		t.Error("the backup did not fail")
	}
}

// damageStore overwrites a page of a new store and waits for the night that finds it.
func damageStore(t *testing.T) {
	t.Helper()
	folder := t.TempDir()
	st, err := store.Open(t.Context(), folder, "test", store.Nightly{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(folder, "sqlite-live", "plex-language-sync.db"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteAt(bytes.Repeat([]byte{0xff}, 200), 9*4096)
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
	if st, err = store.Open(t.Context(), folder, "test", store.Nightly{}, nil); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	var night sync.WaitGroup
	night.Go(func() { st.Nights(ctx) })
	for damaged := false; !damaged && ctx.Err() == nil; time.Sleep(10 * time.Millisecond) {
		now, _, _ := st.Conditions(ctx)
		damaged = slices.ContainsFunc(now, func(c health.Condition) bool { return c.Code == "store_damaged" })
	}
	if ctx.Err() != nil {
		t.Error("no night has found the damage")
	}
	stop()
	night.Wait()
	if err := st.Close(t.Context()); err != nil {
		t.Error(err)
	}
}

// loseStore deletes the folder of an open store and waits for the line that says so.
func loseStore(t *testing.T) {
	t.Helper()
	folder := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		st, err := store.Open(t.Context(), folder, "test", store.Nightly{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(filepath.Join(folder, "sqlite-live")); err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithTimeout(t.Context(), 90*time.Second)
		defer stop()
		said, err := store.NewConditionLog()
		if err != nil {
			t.Fatal(err)
		}
		st.LogConditions(ctx, said, func() {})
		_ = st.Close(t.Context())
	})
}

// fillDisk writes what a look finds on a disk that takes nothing, and then on one that does.
func fillDisk(t *testing.T) {
	t.Helper()
	said, err := store.NewConditionLog()
	if err != nil {
		t.Fatal(err)
	}
	said.Record([]health.Condition{{Code: sqlitestore.CondFailing, ID: "plex-language-sync", Level: health.LevelProblem, Since: time.Now()}})
	said.Record(nil)
}

// makeBackup has the command make a backup of a new store, as a night does.
func makeBackup(t *testing.T) {
	t.Helper()
	folder := t.TempDir()
	st, err := store.Open(t.Context(), folder, "test", store.Nightly{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if code := storecmd.Run(t.Context(), store.Backups(folder, "test", store.Nightly{}, nil), []string{"backup"}, io.Discard, io.Discard); code != 0 {
		t.Errorf("store backup = %d", code)
	}
}

// runCompleteDeepScan runs one deep scan over an empty library; the stamp holds
// no record, so the pass starts at once.
func runCompleteDeepScan(t *testing.T, mgr *users.Manager) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	sched := deepscan.New(deepscan.Config{Enable: true, Interval: time.Hour}, &deepscan.Deps{
		Plex: &fakeapi.Plex{}, Seeded: new(recent.Keys), Stamp: scheduler.NewStamp(filepath.Join(t.TempDir(), "stamp")),
		UserClient: func(string) deepscan.EpisodeReader { return nil },
		Sync:       newTimelineSyncer(nil, mgr, false),
		Liveness:   &endAfterPass{end: cancel},
	})
	sched.Run(ctx)
}

// endAfterPass ends the scan with its third beat: Run beats once, and each pass
// when it starts and when it ends.
type endAfterPass struct {
	end   func()
	beats int
}

func (e *endAfterPass) Beat() {
	if e.beats++; e.beats == 3 {
		e.end()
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
