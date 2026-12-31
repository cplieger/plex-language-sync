package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/plex-language-sync/internal/deepscan"
	"github.com/cplieger/plex-language-sync/internal/recent"
	"github.com/cplieger/plex-language-sync/internal/store"
	"github.com/cplieger/plex-language-sync/internal/streams"
	"github.com/cplieger/plex-language-sync/internal/testsupport/fakeapi"
)

// socketFolder puts the socket into a folder whose path is short enough for Linux,
// which t.TempDir's is not for a long test name.
func socketFolder(t *testing.T) (dir string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "pls")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ADMIN_SOCKET", filepath.Join(dir, "admin", "admin.sock"))
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	return dir
}

// serve answers the commands until the test ends.
func serve(t *testing.T, changes func(context.Context, time.Time) ([]store.Change, error), scan *deepscan.Scheduler) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var scans atomic.Pointer[deepscan.Scheduler]
	scans.Store(scan)
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveAdmin(ctx, changes, &scans)
	}()
	t.Cleanup(func() { cancel(); <-done })
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(adminSocket()); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no socket after 10 seconds")
		}
	}
}

func command(name string, args ...string) (code int, out, errOut string) {
	var o, e strings.Builder
	code = runAdminCommand(name, args, &o, &e)
	return code, o.String(), e.String()
}

func TestChangesTellsWhatTheAppSetAndWhy(t *testing.T) {
	socketFolder(t)
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	pick := func(episode int, late time.Duration) store.Change {
		return store.Change{
			At: at.Add(late), User: "1", Name: "Ann", Show: "Dragon Ball", Season: 1, Episode: episode,
			AudioFrom: "English", AudioTo: "Japanese", SubtitleFrom: "none", SubtitleTo: "English", Source: streams.SourceIntent,
		}
	}
	seeded := store.Change{
		At: at, User: "2", Name: "Bob", Show: "Lost", Season: 3, Episode: 4,
		AudioFrom: "English", AudioTo: "English", SubtitleFrom: "none", SubtitleTo: "French",
		Source: streams.SourceHousehold, FromName: "Ann",
	}
	seededNext := seeded
	seededNext.Episode = 5
	habit := seeded
	habit.Source, habit.FromName = streams.SourceProfile, ""
	var asked time.Time
	serve(t, func(_ context.Context, since time.Time) ([]store.Change, error) {
		asked = since
		return []store.Change{pick(2, 0), seeded, pick(3, 0), seededNext, habit, pick(4, 2*time.Second), pick(5, 2*time.Minute), pick(5, 2*time.Minute)}, nil
	}, nil)

	code, out, errOut := command("changes", "--days", "2")
	when := at.Local().Format("2006-01-02 15:04 MST")
	want := when + "  Ann  'Dragon Ball' S01E02 and 2 more  audio: from English to Japanese  subtitles: from none to English  because they picked it\n" +
		when + "  Bob  'Lost' S03E04 and 1 more  subtitles: from none to French  because Ann watches the show this way\n" +
		when + "  Bob  'Lost' S03E04  subtitles: from none to French  because of their language preferences\n" +
		strings.Repeat(at.Add(2*time.Minute).Local().Format("2006-01-02 15:04 MST")+"  Ann  'Dragon Ball' S01E05  audio: from English to Japanese  subtitles: from none to English  because they picked it\n", 2)
	if code != 0 || out != want || errOut != "" {
		t.Errorf("changes = %d\n%s%s\nwant 0\n%s", code, out, errOut, want)
	}
	if got := time.Since(asked); got < 47*time.Hour || got > 50*time.Hour {
		t.Errorf("asked for the changes since %s ago, want two days", got)
	}
}

func TestChangesSaysWhenThereAreNoneOrNoAnswer(t *testing.T) {
	socketFolder(t)
	if code, out, errOut := command("changes"); code != 1 || out != "" || !strings.Contains(errOut, "/run/plex-language-sync") {
		t.Errorf("without a running app: %d, %q, %q, want 1 and a reason", code, out, errOut)
	}
	var fault error
	serve(t, func(context.Context, time.Time) ([]store.Change, error) { return nil, fault }, nil)
	if code, out, _ := command("changes"); code != 0 || out != "The app has changed nothing in the last 7 days.\n" {
		t.Errorf("with no change: %d, %q", code, out)
	}
	fault = errors.New("sentinel")
	code, _, errOut := command("changes")
	if code != 1 || !strings.Contains(errOut, "cannot read its store") || strings.Contains(errOut, "sentinel") {
		t.Errorf("with a store that cannot be read: %d, %q", code, errOut)
	}
}

// noSync is a scan's syncer on a server that has nothing to sync.
type noSync struct{}

func (noSync) Reconcile(context.Context, string, *streams.Episode, string) error { return nil }
func (noSync) SeedEpisode(context.Context, *streams.Episode, string) error       { return nil }
func (noSync) SeedsNewEpisodes() bool                                            { return false }

func TestScanAnswersByItsExitCode(t *testing.T) {
	for name, tc := range map[string]struct {
		scan *deepscan.Scheduler
		code int
		want string
	}{
		"done": {
			scan: deepscan.New(deepscan.Config{}, &deepscan.Deps{
				Plex: &fakeapi.Plex{}, Sync: noSync{}, Seeded: new(recent.Keys), Stamp: scheduler.NewStamp(filepath.Join(t.TempDir(), "stamp")),
			}),
			want: "Done.",
		},
		"the shared users are not known yet": {
			scan: deepscan.New(deepscan.Config{}, &deepscan.Deps{
				Plex: &fakeapi.Plex{}, Sync: noSync{}, Seeded: new(recent.Keys), Stamp: scheduler.NewStamp(filepath.Join(t.TempDir(), "stamp")),
				UsersKnown: func() bool { return false },
			}),
			code: 1, want: "before it had seen everything",
		},
		"Plex has not answered": {code: 1, want: "Plex has not answered since the app started"},
	} {
		t.Run(name, func(t *testing.T) {
			socketFolder(t)
			serve(t, nil, tc.scan)
			code, out, errOut := command("scan")
			if code != tc.code || !strings.Contains(out+errOut, tc.want) {
				t.Errorf("scan = %d, %q, %q, want %d and %q", code, out, errOut, tc.code, tc.want)
			}
		})
	}
}

func TestAdminCommandsRefuseWhatTheyDoNotKnow(t *testing.T) {
	for _, args := range [][]string{{"changes", "yesterday"}, {"changes", "--days", "0"}, {"changes", "--days", "91"}, {"changes", "--user"}, {"scan", "now"}, {"scan", "--days", "2"}} {
		if code, out, errOut := command(args[0], args[1:]...); code != 2 || out != "" || errOut == "" {
			t.Errorf("%v = %d, %q, %q, want 2 and how it is used", args, code, out, errOut)
		}
	}
}

// TestASocketThatCannotBeMadeStopsNothing: the app syncs without its commands.
func TestASocketThatCannotBeMadeStopsNothing(t *testing.T) {
	if err := os.WriteFile(filepath.Join(socketFolder(t), "admin"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	logs := captureLogs(t, slog.LevelInfo)
	serveAdmin(t.Context(), nil, new(atomic.Pointer[deepscan.Scheduler]))
	if out := logs.String(); !strings.Contains(out, "level=WARN msg=admin.socket.unusable") {
		t.Errorf("log = %q, want one warning", out)
	}
}
