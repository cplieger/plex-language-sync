package store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/health/v2/healthtest"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/sqlitestore/backup"
	"github.com/cplieger/go/sqlitestore/storecmd"
	"github.com/cplieger/go/sqlitestore/storetest"
	"github.com/cplieger/plex-language-sync/internal/streams"
)

func open(t *testing.T, folder string) *Store {
	t.Helper()
	s, err := Open(t.Context(), folder, "test", Nightly{}, nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

func shut(t *testing.T, s *Store) {
	t.Helper()
	if err := s.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func server(t *testing.T, s *Store, machine string) *Learned {
	t.Helper()
	l, err := s.Server(t.Context(), machine)
	if err != nil {
		t.Fatalf("Server: %v", err)
	}
	return l
}

func pick(show string, season int, user, audio string, at int64) *Choice {
	anchor := streams.Anchor{RatingKey: "2001", Season: 1, Index: 3, AudioID: 9001, SubtitleID: 9002}
	return &Choice{
		User: user, Show: show, Season: season,
		Intent: *streams.NewIntent(streams.Pair{Audio: &streams.Stream{LanguageCode: audio}, Subtitle: &streams.Stream{LanguageCode: "eng"}}, anchor, at),
	}
}

func save(t *testing.T, l *Learned, c *Choice, profile *streams.LanguageChoice) (learned bool) {
	t.Helper()
	learned, err := l.SaveChoice(t.Context(), c, profile)
	if err != nil {
		t.Fatalf("SaveChoice: %v", err)
	}
	return learned
}

func choices(t *testing.T, l *Learned, user, show string) []Choice {
	t.Helper()
	got, err := l.Choices(t.Context(), user, show)
	if err != nil {
		t.Fatalf("Choices: %v", err)
	}
	return got
}

func TestWhatWasLearnedIsThereAfterARestart(t *testing.T) {
	logs := capture.Default(t)
	folder := t.TempDir()
	s := open(t, folder)
	if got := logs.CountExact("store.created"); got != 1 {
		t.Errorf("%d lines store.created at a first start, want 1", got)
	}
	l := server(t, s, "plex-a")
	show := pick("1001", WholeShow, "1", "jpn", 1700000000)
	if !save(t, l, show, &streams.LanguageChoice{Audio: "jpn", Subtitle: "eng"}) {
		t.Error("a new pairing of languages is not told as learned")
	}
	if save(t, l, pick("1001", 0, "1", "fra", 1700000005), &streams.LanguageChoice{Audio: "jpn", Subtitle: "eng"}) {
		t.Error("the same pairing is told as learned again")
	}
	left := streams.Applied{
		Basis: streams.Basis{From: "2", Version: 1700000000, Source: streams.SourceHousehold},
		At:    1700000100, PartID: 5001, AudioID: 9001, SubtitleUnknown: true,
	}
	if err := l.SaveApplied(t.Context(), "1", "2001", &left, nil); err != nil {
		t.Fatal(err)
	}
	shut(t, s)

	s = open(t, folder)
	defer shut(t, s)
	if got := logs.CountExact("store.created"); got != 1 {
		t.Errorf("%d lines store.created after a restart, want the one of the first start", got)
	}
	l = server(t, s, "plex-a")
	got := choices(t, l, "1", "1001")
	if len(got) != 2 || !reflect.DeepEqual(got[0], *show) || got[1].Season != 0 {
		t.Errorf("choices = %+v, want %+v and the specials", got, *show)
	}
	if a, known, err := l.Applied(t.Context(), "1", "2001"); err != nil || !known || a != left {
		t.Errorf("applied = %+v, %v, %v, want %+v", a, known, err, left)
	}
	if a, known, err := l.Applied(t.Context(), "2", "2001"); err != nil || known {
		t.Errorf("another person has what was left for the first: %+v, %v, %v", a, known, err)
	}
	if sub, known, err := l.SubtitleFor(t.Context(), "1", "ja"); err != nil || !known || sub != "eng" {
		t.Errorf("subtitle for Japanese = %q, %v, %v, want eng under every code of the language", sub, known, err)
	}
	if _, known, err := l.SubtitleFor(t.Context(), "2", "jpn"); err != nil || known {
		t.Errorf("another person knows the pairing: %v, %v", known, err)
	}
}

func TestANewPickTakesThePlaceOfTheOld(t *testing.T) {
	s := open(t, t.TempDir())
	defer shut(t, s)
	l := server(t, s, "plex-a")
	save(t, l, pick("1001", WholeShow, "1", "jpn", 100), nil)
	save(t, l, pick("1001", WholeShow, "1", "eng", 200), nil)
	save(t, l, pick("1001", WholeShow, "2", "fra", 150), nil)
	save(t, l, pick("10011", WholeShow, "1", "deu", 300), nil)
	if got := choices(t, l, "1", "1001"); len(got) != 1 || got[0].Intent.Audio.LanguageCode != "eng" || got[0].Intent.ObservedAt != 200 {
		t.Errorf("choices = %+v, want the English one of 200 alone", got)
	}
	all, err := l.HouseholdChoices(t.Context(), "1001")
	if err != nil || len(all) != 2 {
		t.Errorf("household = %+v, %v, want one choice of each person", all, err)
	}
}

func TestAnotherPlexServerStartsEmptyAndTheOldOneIsKept(t *testing.T) {
	s := open(t, t.TempDir())
	defer shut(t, s)
	a := server(t, s, "plex-a")
	save(t, a, pick("1001", WholeShow, "1", "jpn", 100), nil)
	b := server(t, s, "plex-b")
	if got := choices(t, b, "1", "1001"); len(got) != 0 {
		t.Errorf("the new server knows %+v, want nothing: its show 1001 is another one", got)
	}
	save(t, b, pick("1001", WholeShow, "1", "eng", 200), nil)
	if got := choices(t, server(t, s, "plex-a"), "1", "1001"); len(got) != 1 || got[0].Intent.Audio.LanguageCode != "jpn" {
		t.Errorf("the old server knows %+v, want its own choice", got)
	}
}

// Only an empty folder is a first start. Everything else would throw away what a
// household has taught the app.
func TestAMissingFileIsNoFirstStart(t *testing.T) {
	for name, tt := range map[string]struct {
		want   error
		change func(t *testing.T, folder string)
	}{
		"the file is gone and its log is there": {sqlitestore.ErrLogAlone, func(t *testing.T, folder string) {
			live := filepath.Join(folder, liveFolder)
			if err := os.WriteFile(filepath.Join(live, fileName+".db-wal"), []byte("log"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(live, fileName+".db")); err != nil {
				t.Fatal(err)
			}
		}},
		"the live folder is gone and backups are there": {sqlitestore.ErrLost, func(t *testing.T, folder string) {
			if err := os.RemoveAll(filepath.Join(folder, liveFolder)); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(folder, backupFolder), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(folder, backupFolder, app+"-20261228T010000Z.db"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		"only a copy of the backups is there": {sqlitestore.ErrLost, func(t *testing.T, folder string) {
			if err := os.RemoveAll(filepath.Join(folder, liveFolder)); err != nil {
				t.Fatal(err)
			}
			kept := filepath.Join(folder, backupFolder, "before the update")
			if err := os.MkdirAll(kept, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(kept, app+"-20261228T010000Z.db"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		"only the shared memory of the file is there": {sqlitestore.ErrMissing, func(t *testing.T, folder string) {
			live := filepath.Join(folder, liveFolder)
			if err := os.WriteFile(filepath.Join(live, fileName+".db-shm"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(live, fileName+".db")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			folder := t.TempDir()
			shut(t, open(t, folder))
			tt.change(t, folder)
			s, err := Open(t.Context(), folder, "test", Nightly{}, nil)
			if err == nil {
				shut(t, s)
				t.Fatal("Open made a new store, want a refusal")
			}
			if !errors.Is(err, tt.want) || Fix(err) == "" {
				t.Errorf("Open = %v with the fix %q, want %v and what to do", err, Fix(err), tt.want)
			}
		})
	}
}

// The way back a person has: the file is lost or damaged, the app refuses to
// start, and the command that Fix names takes the last night's backup back.
func TestABackupComesBackByTheCommand(t *testing.T) {
	for name, lose := range map[string]func(live string) error{
		"the folder is lost": os.RemoveAll,
		"the file is damaged": func(live string) error {
			return os.WriteFile(filepath.Join(live, fileName+".db"), []byte("no database"), 0o600)
		},
	} {
		t.Run(name, func(t *testing.T) {
			folder := t.TempDir()
			s := open(t, folder)
			l := server(t, s, "plex")
			choice := pick("show", 1, "ann", "jpn", 100)
			save(t, l, choice, &streams.LanguageChoice{Audio: "jpn", Subtitle: "eng"})
			left := streams.Applied{Basis: streams.Basis{Source: 1, Version: 2, From: "ann"}, PartID: 7, AudioID: 8, SubtitleID: 9, At: 100}
			if err := l.SaveApplied(t.Context(), "ann", "2002", &left, nil); err != nil {
				t.Fatal(err)
			}
			made, err := s.backups.Run(t.Context(), backup.Nightly, "")
			if err != nil || len(made) != 1 {
				t.Fatalf("Run = %d backups, %v, want one", len(made), err)
			}
			shut(t, s)
			if err := lose(filepath.Join(folder, liveFolder)); err != nil {
				t.Fatal(err)
			}
			_, err = Open(t.Context(), folder, "test", Nightly{}, nil)
			var out, wrong bytes.Buffer
			if err == nil || !strings.Contains(Fix(err), app+" store backups") {
				t.Fatalf("Open = %v with the fix %q, want a refusal and the command", err, Fix(err))
			}
			if code := storecmd.Run(t.Context(), Backups(folder, "test", Nightly{}, nil), []string{"check"}, &out, &wrong); code == 0 || !strings.Contains(out.String()+wrong.String(), "ake a backup back") {
				t.Errorf("store check = %d: %s%s, want the way out", code, &out, &wrong)
			}
			if code := storecmd.Run(t.Context(), Backups(folder, "test", Nightly{}, nil), []string{"restore", made[0].Name, "--without-today=" + fileName}, &out, &wrong); code != 0 {
				t.Fatalf("store restore = %d: %s%s", code, &out, &wrong)
			}
			s = open(t, folder)
			defer shut(t, s)
			l = server(t, s, "plex")
			if got := choices(t, l, "ann", "show"); len(got) != 1 || !reflect.DeepEqual(got[0], *choice) {
				t.Errorf("choices after the restore = %+v, want %+v", got, *choice)
			}
			if got, known, err := l.SubtitleFor(t.Context(), "ann", "jpn"); got != "eng" || !known || err != nil {
				t.Errorf("habit after the restore = %q, %v, %v, want eng", got, known, err)
			}
			if got, known, err := l.Applied(t.Context(), "ann", "2002"); got != left || !known || err != nil {
				t.Errorf("what the app left, after the restore = %+v, %v, %v, want %+v", got, known, err, left)
			}
		})
	}
}

func TestTheBackupsGoWhereAFolderIsMounted(t *testing.T) {
	folder, shares := t.TempDir(), t.TempDir()
	n := Nightly{Shared: filepath.Join(shares, "backups"), Keep: 2}
	if got, want := Backups(folder, "test", n, nil).Dir, filepath.Join(folder, "backups"); got != want {
		t.Errorf("with nothing mounted the backups go to %s, want %s", got, want)
	}
	if err := os.Mkdir(n.Shared, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(n.Shared, "another-app-20261230T010000Z.db"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(t.Context(), folder, "test", n, nil)
	if err != nil {
		t.Fatalf("Open beside the backups of another app: %v", err)
	}
	made, err := s.backups.Run(t.Context(), backup.Nightly, "")
	shut(t, s)
	if err != nil || len(made) != 1 || !strings.HasPrefix(made[0].Name, "plex-language-sync-2") {
		t.Fatalf("Run = %+v, %v, want one backup named after the app and its time", made, err)
	}
	if _, err := os.Stat(filepath.Join(n.Shared, made[0].Name)); err != nil {
		t.Errorf("the backup is not in the mounted folder: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(folder, liveFolder)); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), folder, "test", n, nil); !errors.Is(err, sqlitestore.ErrLost) {
		t.Errorf("Open with a lost store and its backup in the mounted folder = %v, want ErrLost", err)
	}
}

func TestTheNightlyBackupHasItsHourAndNumber(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		folder := t.TempDir()
		s, err := Open(t.Context(), folder, "test", Nightly{Hour: 5, Keep: 2}, nil)
		if err != nil {
			t.Fatal(err)
		}
		l := server(t, s, "plex")
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.Nights(ctx) }()
		for night := range int64(4) { // an unchanged store replaces its last backup
			save(t, l, pick("show", 1, "ann", "jpn", 100+night), nil)
			time.Sleep(24 * time.Hour)
		}
		stop()
		<-done
		shut(t, s)
		made, err := os.ReadDir(filepath.Join(folder, backupFolder))
		if err != nil || len(made) != 2 {
			t.Fatalf("after four nights there are %d backups, %v, want 2", len(made), err)
		}
		for _, e := range made {
			at, err := time.Parse(app+"-20060102T150405Z.db", e.Name())
			if err != nil || at.Local().Hour() != 5 {
				t.Errorf("a backup is named %s (%v), want one made at 5 by the local clock", e.Name(), err)
			}
		}
	})
}

func isLate(t *testing.T, s *Store) bool {
	t.Helper()
	now, _, err := s.Conditions(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(now, func(c health.Condition) bool { return c.Code == backup.CondLate })
}

func TestEachConditionHasASentence(t *testing.T) {
	if err := Codes.Validate(); err != nil {
		t.Error(err)
	}
	healthtest.CheckDetail(t, Codes, detail)
}

// TestAFolderThatGoesAwayIsTold is a folder deleted on the host, or a disk that is no
// longer there. A disk with little room was told before, and nobody can say now that it
// has more.
func TestAFolderThatGoesAwayIsTold(t *testing.T) {
	folder := t.TempDir()
	s := open(t, folder)
	defer func() { _ = s.Close(t.Context()) }()
	l := server(t, s, "plex")
	save(t, l, pick("show", 1, "ann", "jpn", 100), nil)
	s.known.Fill([]health.Condition{{Code: sqlitestore.CondDiskLow, ID: fileName}})
	if err := os.RemoveAll(filepath.Join(folder, liveFolder)); err != nil {
		t.Fatal(err)
	}
	if _, err := l.SaveChoice(t.Context(), pick("show", 1, "ann", "eng", 200), nil); !errors.Is(err, sqlitestore.ErrGone) {
		t.Errorf("a choice saved into nothing = %v, want ErrGone", err)
	}
	now, files, err := s.Conditions(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range Codes.Series(now, files) {
		if c.Active {
			got = append(got, c.Code+" "+c.ID)
		}
	}
	if want := []string{sqlitestore.CondDiskLow + " " + fileName, sqlitestore.CondGone + " " + fileName}; !slices.Equal(got, want) {
		t.Errorf("conditions = %v, want %v", got, want)
	}
	said, err := NewConditionLog()
	if err != nil {
		t.Fatal(err)
	}
	said.Record(now)
	var red []string
	for _, c := range said.Checks() {
		if !c.Signal.Healthy() {
			code, _, _ := strings.Cut(c.Reason, ":")
			red = append(red, code)
		}
	}
	if want := []string{sqlitestore.CondGone}; !slices.Equal(red, want) {
		t.Errorf("red by %v, want %v", red, want)
	}
}

func TestConditionsStandInTheLog(t *testing.T) {
	logs := capture.Default(t)
	synctest.Test(t, func(t *testing.T) {
		folder := t.TempDir()
		s := open(t, folder)
		if err := os.WriteFile(filepath.Join(folder, backupFolder), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(t.Context())
		var loops sync.WaitGroup
		loops.Go(func() { s.Nights(ctx) })
		said, err := NewConditionLog()
		if err != nil {
			t.Fatal(err)
		}
		looks := 0
		loops.Go(func() { s.LogConditions(ctx, said, func() { looks++ }) })
		time.Sleep(5*time.Hour + 30*time.Second)
		if err := os.Remove(filepath.Join(folder, backupFolder)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Hour)
		stop()
		loops.Wait()
		shut(t, s)
		if looks != 7*60 {
			t.Errorf("%d looks in seven hours, want one each minute", looks)
		}
	})
	for line, want := range map[string]int{"condition.state.began": 2, "condition.state.ended": 2} {
		if got := logs.CountExact(line); got != want {
			t.Errorf("%d lines %s, want %d, for %s and %s:\n%q", got, line, want, backup.CondFailed, backup.CondLate, logs.Messages())
		}
	}
	if got := logs.CountExact("condition.state.stands"); got < 24 {
		t.Errorf("%d lines condition.state.stands in five hours, want one every ten minutes for each", got)
	}
}

// A file whose first page is damaged cannot say its size, and is the one that has
// to be told.
func TestAFileThatCannotBeReadIsToldAsDamaged(t *testing.T) {
	folder := t.TempDir()
	s := open(t, folder)
	f, err := os.OpenFile(filepath.Join(folder, liveFolder, fileName+".db"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteAt(make([]byte, 100), 0)
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
	save(t, server(t, s, "plex"), pick("show", 1, "ann", "jpn", 100), nil)
	if state, err := s.db.State(t.Context()); err != nil || state.Why == nil {
		t.Fatalf("State = %v, and cannot ask because of %v, want the damaged page there, or this test shows nothing", err, state.Why)
	}
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	var night sync.WaitGroup
	night.Go(func() { s.Nights(ctx) })
	var codes []string
	for !slices.Contains(codes, sqlitestore.CondDamaged) && ctx.Err() == nil {
		time.Sleep(10 * time.Millisecond)
		now, _, err := s.Conditions(ctx)
		if err != nil {
			t.Fatal(err)
		}
		codes = nil
		for _, c := range now {
			codes = append(codes, c.Code)
		}
	}
	stop()
	night.Wait()
	if !slices.Contains(codes, sqlitestore.CondDamaged) || slices.Contains(codes, sqlitestore.CondDiskLow) {
		t.Errorf("conditions = %v, want %s and nothing on the disk", codes, sqlitestore.CondDamaged)
	}
	_ = s.Close(t.Context())
}

func TestNoNightlyBackupIsLateWhenOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		folder := t.TempDir()
		s, err := Open(t.Context(), folder, "test", Nightly{Off: true}, nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.Nights(ctx) }()
		time.Sleep(72 * time.Hour)
		late := isLate(t, s)
		stop()
		<-done
		shut(t, s)
		if made, _ := os.ReadDir(filepath.Join(folder, backupFolder)); late || len(made) != 0 {
			t.Errorf("three days with the backup off: late %v, %d files, want neither", late, len(made))
		}
	})
}

func TestALateBackupIsTold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		folder := t.TempDir()
		s := open(t, folder)
		if err := os.WriteFile(filepath.Join(folder, backupFolder), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.Nights(ctx) }()
		time.Sleep(time.Hour)
		if isLate(t, s) {
			t.Error("late an hour after the start")
		}
		time.Sleep(3 * time.Hour)
		if !isLate(t, s) {
			t.Error("a backup that fails for four hours is not late")
		}
		first, _, _ := s.Conditions(t.Context())
		time.Sleep(time.Minute)
		if again, _, _ := s.Conditions(t.Context()); !reflect.DeepEqual(first, again) {
			t.Errorf("a minute later the conditions are %v, want still %v with the time they began", again, first)
		}
		if err := os.Remove(filepath.Join(folder, backupFolder)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(90 * time.Minute)
		if isLate(t, s) {
			t.Error("still late after a good backup")
		}
		stop()
		<-done
		shut(t, s)
	})
}

func TestWhatCouldNotBeSavedIsKnownAndSavedLater(t *testing.T) {
	folder := t.TempDir()
	s := open(t, folder)
	l := server(t, s, "plex")
	first, second := streams.Applied{PartID: 1, AudioID: 2, At: 100}, streams.Applied{PartID: 3, AudioID: 4, At: 200}
	stop := storetest.RefuseSaves(t, s.db, errors.New("the disk is full"))
	if err := l.SaveApplied(t.Context(), "ann", "2001", &first, nil); err == nil {
		t.Fatal("the save did not fail")
	}
	if got, known, err := l.Applied(t.Context(), "ann", "2001"); got != first || !known || err != nil {
		t.Errorf("Applied = %+v, %v, %v, want what the app left", got, known, err)
	}
	stop()
	if err := l.SaveApplied(t.Context(), "ann", "2002", &second, nil); err != nil {
		t.Fatal(err)
	}
	shut(t, s)
	s = open(t, folder)
	defer shut(t, s)
	l = server(t, s, "plex")
	for episode, want := range map[string]streams.Applied{"2001": first, "2002": second} {
		if got, known, err := l.Applied(t.Context(), "ann", episode); got != want || !known || err != nil {
			t.Errorf("Applied(%s) after a restart = %+v, %v, %v, want %+v", episode, got, known, err, want)
		}
	}
}

func TestAChangeCanBeLookedUpForNinetyDays(t *testing.T) {
	folder := t.TempDir()
	s := open(t, folder)
	l := server(t, s, "plex")
	day := func(n int) time.Time { return time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC).AddDate(0, 0, n) }
	change := func(n int) *Change {
		return &Change{
			At: day(n), User: "1", Name: "Ann", Show: "Dragon Ball", Season: 1, Episode: n,
			AudioFrom: "eng", AudioTo: "jpn", SubtitleFrom: "none", SubtitleTo: "eng", Source: streams.SourceHousehold, FromName: "Bob",
		}
	}
	keep := func(l *Learned, n int) error {
		return l.SaveApplied(t.Context(), "1", strconv.Itoa(n), &streams.Applied{PartID: n}, change(n))
	}
	if err := keep(l, 0); err != nil {
		t.Fatal(err)
	}
	// On another server, and at first on a full disk.
	other := server(t, s, "another")
	stop := storetest.RefuseSaves(t, s.db, errors.New("the disk is full"))
	if err := keep(other, 30); err == nil {
		t.Fatal("the save did not fail")
	}
	// The same episode again, before the disk has room.
	if err := other.SaveApplied(t.Context(), "1", "30", &streams.Applied{PartID: 30}, change(31)); err == nil {
		t.Fatal("the save did not fail")
	}
	stop()
	if err := keep(other, 60); err != nil {
		t.Fatal(err)
	}
	shut(t, s)
	s = open(t, folder)
	defer shut(t, s)

	look := func(since time.Time) (episodes []int) {
		t.Helper()
		all, err := s.Changes(t.Context(), since)
		if err != nil {
			t.Fatal(err)
		}
		for i := range all {
			if want := *change(all[i].Episode); all[i] != want {
				t.Errorf("change = %+v, want %+v", all[i], want)
			}
			episodes = append(episodes, all[i].Episode)
		}
		return episodes
	}
	if got := look(day(0)); !slices.Equal(got, []int{0, 30, 31, 60}) {
		t.Errorf("changes = %v, want all four, the oldest first", got)
	}
	if got := look(day(32)); !slices.Equal(got, []int{60}) {
		t.Errorf("changes since day 32 = %v, want the last", got)
	}
	s.forgetChanges(t.Context(), day(30))
	if got := look(day(0)); !slices.Equal(got, []int{30, 31, 60}) {
		t.Errorf("changes = %v, want the one before day 30 gone", got)
	}
}

// TestOldChangesGoWithoutANewOne is a server on which nothing changes any more.
func TestOldChangesGoWithoutANewOne(t *testing.T) {
	folder := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		s := open(t, folder)
		l := server(t, s, "plex")
		c := &Change{At: time.Now(), User: "1", Name: "Ann", Show: "Lost", Source: streams.SourceIntent}
		if err := l.SaveApplied(t.Context(), "1", "2001", &streams.Applied{PartID: 1}, c); err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.ForgetChanges(ctx) }()
		kept := func() int {
			t.Helper()
			all, err := s.Changes(t.Context(), time.Unix(0, 0))
			if err != nil {
				t.Fatal(err)
			}
			return len(all)
		}
		time.Sleep((ChangeDays - 1) * 24 * time.Hour)
		if kept() != 1 {
			t.Error("a change was gone before its time")
		}
		// Not at the instant of the store's own look, which would run beside this one.
		time.Sleep(49 * time.Hour)
		if kept() != 0 {
			t.Error("a change was there after its time")
		}
		stop()
		<-done
		shut(t, s)
	})
}

// TestAFileFromBeforeTheListOfChangesOpens is the update of an app that has learned
// something already.
func TestAFileFromBeforeTheListOfChangesOpens(t *testing.T) {
	folder := t.TempDir()
	before := config(folder, "before", Nightly{})
	before.Files[0].Parts = []sqlitestore.Part{{Name: part.Name, Steps: part.Steps[:1]}}
	set, err := sqlitestore.Create(t.Context(), before)
	if err != nil {
		t.Fatal(err)
	}
	db, err := set.DB(fileName)
	if err != nil {
		t.Fatal(err)
	}
	err = db.Save(t.Context(), func(ctx context.Context, tx *sqlitestore.Tx) error {
		_, err := tx.ExecContext(ctx, `insert into servers(machine) values('plex'); insert into profiles values(1, 'ann', ?, 'eng')`, streams.ProfileKey("jpn"))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := set.Close(t.Context()); err != nil {
		t.Fatal(err)
	}

	s := open(t, folder)
	defer shut(t, s)
	l := server(t, s, "plex")
	if got, known, err := l.SubtitleFor(t.Context(), "ann", "jpn"); got != "eng" || !known || err != nil {
		t.Errorf("SubtitleFor = %q, %v, %v, want what was learned before", got, known, err)
	}
	c := &Change{At: time.Now(), User: "1", Name: "Ann", Show: "Lost", Source: streams.SourceIntent}
	if err := l.SaveApplied(t.Context(), "1", "2001", &streams.Applied{PartID: 1}, c); err != nil {
		t.Errorf("no change can be kept in it: %v", err)
	}
}

func TestAFailedSaveIsToldAndKeepsTheOld(t *testing.T) {
	var saves, reads int
	s, err := Open(t.Context(), t.TempDir(), "test", Nightly{}, func(_ error, save bool) {
		if save {
			saves++
		} else {
			reads++
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer shut(t, s)
	l := server(t, s, "plex-a")
	save(t, l, pick("1001", WholeShow, "1", "jpn", 100), nil)

	stop := storetest.RefuseSaves(t, s.db, sqlitestore.ErrFull)
	learned, err := l.SaveChoice(t.Context(), pick("1001", WholeShow, "1", "eng", 200), &streams.LanguageChoice{Audio: "eng"})
	if !errors.Is(err, sqlitestore.ErrFull) || learned || saves != 1 {
		t.Errorf("SaveChoice = %v, %v with %d told, want the full disk told once and nothing learned", learned, err, saves)
	}
	stop()
	if got := choices(t, l, "1", "1001"); len(got) != 1 || got[0].Intent.Audio.LanguageCode != "jpn" {
		t.Errorf("choices = %+v, want the old one", got)
	}
	if _, known, err := l.SubtitleFor(t.Context(), "1", "eng"); err != nil || known {
		t.Errorf("half of the failed save is there: %v, %v", known, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := l.Choices(ctx, "1", "1001"); !errors.Is(err, context.Canceled) || reads != 0 {
		t.Errorf("Choices of an ended context = %v with %d told, want the context's error and none", err, reads)
	}
}

func TestTheAppStopsWhenNobodyKnowsHowASaveEnded(t *testing.T) {
	s := open(t, t.TempDir())
	defer func() { _ = s.Close(context.Background()) }()
	l := server(t, s, "plex-a")
	storetest.LoseTrack(t, s.db, storetest.Stored)
	if _, err := l.SaveChoice(t.Context(), pick("1001", WholeShow, "1", "jpn", 100), nil); !errors.Is(err, sqlitestore.ErrUnknown) {
		t.Errorf("SaveChoice = %v, want ErrUnknown", err)
	}
	select {
	case <-s.Stopped():
	default:
		t.Error("Stopped is open, so the app would go on with a store that takes nothing")
	}
}

func TestTablesAndQueries(t *testing.T) {
	storetest.Rules(t, part)
	db := storetest.DB(t, part)
	storetest.Schema(t, db, "testdata/schema.sql")
	storetest.Queries(t, db, ".")
	storetest.NoScan(t, db, "choices", "select user, season, picked_at, choice from choices where server = ? and show = ? and user = ?")
	storetest.NoScan(t, db, "choices", "select user, season, picked_at, choice from choices where server = ? and show = ?")
	storetest.NoScan(t, db, "applied", "select part from applied where server = ? and user = ? and episode = ?")
	storetest.NoScan(t, db, "changes", "select name from changes where changed_at between ? and ? order by changed_at desc, id desc limit ?")

	err := db.Save(t.Context(), func(ctx context.Context, tx *sqlitestore.Tx) error {
		_, err := tx.ExecContext(ctx, `insert into servers(machine) values('plex');
			insert into choices values(1, '1001', 'ann', 1, 100000, '{}');
			insert into profiles values(1, 'ann', 'jpn', 'eng');
			insert into applied values(1, 'ann', '2001', 100000, 1, 2, 'bob', 7, 8, 9, 0);
			insert into changes(server, changed_at, user, name, show, season, episode, audio_from, audio_to, subtitle_from, subtitle_to, source, from_name)
				values(1, 100000, '1', 'Ann', 'Dragon Ball', 1, 2, 'eng', 'jpn', 'none', 'eng', 2, 'Bob')`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	storetest.Backup(t, db, "testdata/backup.txt")
}
