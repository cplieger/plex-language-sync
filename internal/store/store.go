// Package store keeps what the app has learned in one SQLite file: each
// person's choice for a show, the subtitle language that goes with an audio
// language, what the app itself left on each episode, and for some time what it
// changed there. All of it belongs to
// the Plex server it was learned on, so another server starts empty and the
// first one finds its own again.
package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/sqlitestore/backup"
	"github.com/cplieger/go/sqlitestore/storecmd"
)

const (
	app          = "plex-language-sync"
	liveFolder   = "sqlite-live"
	backupFolder = "backups"
	fileName     = app
)

// tables is a published step from the app's first version with it on: a change
// is a new step. Times are milliseconds in UTC. choice holds what no query asks
// for, a streams.Intent.
const tables = `
create table servers(
	id integer primary key autoincrement,
	machine text not null unique
) strict;
create table choices(
	server integer not null references servers(id) on delete cascade,
	show text not null,
	user text not null,
	season integer not null,
	picked_at integer not null,
	choice text not null,
	primary key(server, show, user, season)
) strict, without rowid;
create table profiles(
	server integer not null references servers(id) on delete cascade,
	user text not null,
	audio text not null,
	subtitle text not null,
	primary key(server, user, audio)
) strict, without rowid;
create table applied(
	server integer not null references servers(id) on delete cascade,
	user text not null,
	episode text not null,
	written_at integer not null,
	source integer not null,
	version integer not null,
	from_user text not null,
	part integer not null,
	audio integer not null,
	subtitle integer not null,
	subtitle_unknown integer not null check(subtitle_unknown in (0, 1)),
	primary key(server, user, episode)
) strict, without rowid;`

var part = sqlitestore.Part{Name: "app", Steps: []sqlitestore.Step{{SQL: tables}, {SQL: changes}}}

// Store is the open file.
type Store struct {
	set     *sqlitestore.Set
	db      *sqlitestore.DB
	backups *backup.Backups
	known   health.LastKnown
	hour    int
	// failed hears of every read and save that failed for another reason than the
	// end of its context.
	failed func(err error, save bool)
}

func config(folder, version string) sqlitestore.Config {
	return sqlitestore.Config{
		Dir: filepath.Join(folder, liveFolder), Version: version,
		Files: []sqlitestore.File{{Name: fileName, Parts: []sqlitestore.Part{part}}},
	}
}

// Nightly says when the nightly backup is made, how many stay and where.
type Nightly struct {
	Shared string // the folder for them when it is there, else one beside the store
	Hour   int    // by the container's clock
	Keep   int    // 0 is the library's number
	Off    bool
}

// folder looks for Shared in the folder above it, since a share that does not answer
// would hold up a look at itself.
func (n *Nightly) folder(own string) string {
	entries, _ := os.ReadDir(filepath.Dir(n.Shared))
	if slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == filepath.Base(n.Shared) }) {
		return n.Shared
	}
	return filepath.Join(own, backupFolder)
}

// Backups describes the backups of the store in folder, for the nights and for
// the command "store". open may be nil for the command.
func Backups(folder, version string, n Nightly, open func() *sqlitestore.Set) backup.Config {
	keep := n.Keep
	if n.Off {
		keep = backup.None
	}
	return backup.Config{
		Store: config(folder, version), Open: open,
		App: app, Dir: n.folder(folder), Keep: map[string]backup.Keep{fileName: {Nightly: keep}},
	}
}

// Open opens the store in folder, and makes it at a first start. version is the
// app's own. failed may be nil.
func Open(ctx context.Context, folder, version string, n Nightly, failed func(err error, save bool)) (*Store, error) {
	c := config(folder, version)
	set, err := sqlitestore.Open(ctx, c)
	if errors.Is(err, sqlitestore.ErrMissing) && !errors.Is(err, sqlitestore.ErrLogAlone) {
		first, readErr := firstStart(folder, n.folder(folder))
		if readErr != nil {
			return nil, readErr
		}
		if first {
			if set, err = sqlitestore.Create(ctx, c); err == nil {
				slog.Info("store.created", "folder", liveFolder)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	db, err := set.DB(fileName)
	if err != nil {
		return nil, errors.Join(err, set.Close(ctx))
	}
	backups, err := backup.New(Backups(folder, version, n, func() *sqlitestore.Set { return set }))
	if err != nil {
		return nil, errors.Join(err, set.Close(ctx))
	}
	if failed == nil {
		failed = func(error, bool) {}
	}
	return &Store{set: set, db: db, backups: backups, hour: n.Hour, failed: failed}, nil
}

// firstStart reports whether folder never had a store. A store that is gone is
// no first start: beside it lie its log, its folders or its backups. Other apps may
// have theirs in backups.
func firstStart(folder, backups string) (bool, error) {
	own := filepath.Join(folder, backupFolder)
	for _, dir := range []string{filepath.Join(folder, liveFolder), own, backups} {
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, fmt.Errorf("reading the folder %s: %w", filepath.Base(dir), filesafe.ReduceOSError(err))
		}
		for _, e := range entries {
			if e.Name() != "lock" && (dir != backups || dir == own || strings.HasPrefix(e.Name(), app+"-")) {
				return false, nil
			}
		}
	}
	return true, nil
}

// Fix is what the operator can do about an error of Open, or "" when the error
// says it.
func Fix(err error) string {
	switch {
	case errors.Is(err, sqlitestore.ErrNotMounted): // the library names the folder below
		return "mount a folder of the machine or a named volume at /data. Only to try the app, mount a tmpfs there"
	case errors.Is(err, sqlitestore.ErrLocked):
		return "stop the other container that uses this /data"
	}
	if fix := storecmd.Explain(app, err); fix != err.Error() {
		return fix
	}
	return ""
}

// Nights makes a backup every night until ctx ends. A failed one is logged and
// tried again after a quarter of an hour. The hour is that of the container's clock.
func (s *Store) Nights(ctx context.Context) {
	s.backups.Nights(ctx, func() (int, *time.Location) { return s.hour, nil })
}

// Stopped is closed when nobody knows whether a save reached the disk. Nothing
// is read or saved after that, so the app has to end and start again.
func (s *Store) Stopped() <-chan struct{} { return s.db.Stopped() }

// Close waits for the save that runs and closes the file.
func (s *Store) Close(ctx context.Context) error { return s.set.Close(ctx) }

func (s *Store) save(ctx context.Context, fn func(context.Context, *sqlitestore.Tx) error) error {
	return s.told(ctx, s.db.Save(ctx, fn), true)
}

func (s *Store) read(ctx context.Context, fn func(context.Context, *sqlitestore.Tx) error) error {
	return s.told(ctx, s.db.Read(ctx, fn), false)
}

func (s *Store) told(ctx context.Context, err error, save bool) error {
	if err != nil && ctx.Err() == nil {
		s.failed(err, save)
	}
	return err
}
