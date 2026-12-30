// Package store keeps what the app has learned in one SQLite file: each
// person's choice for a show, the subtitle language that goes with an audio
// language, and what the app itself left on each episode. All of it belongs to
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
	"time"

	"github.com/cplieger/go/core/filesafe"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/sqlitestore/backup"
)

const (
	liveFolder   = "sqlite-live"
	backupFolder = "backups"
	fileName     = "learned"
	backupHour   = 4 // by the container's clock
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

var part = sqlitestore.Part{Name: "app", Steps: []sqlitestore.Step{{SQL: tables}}}

// Store is the open file.
type Store struct {
	set     *sqlitestore.Set
	db      *sqlitestore.DB
	backups *backup.Backups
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

// Backups describes the backups of the store in folder, for the nights and for
// the command "store". open may be nil for the command.
func Backups(folder, version string, open func() *sqlitestore.Set) backup.Config {
	return backup.Config{
		Store: config(folder, version), Open: open,
		App: "plex-language-sync", Dir: filepath.Join(folder, backupFolder),
	}
}

// Open opens the store in folder, and makes it at a first start. version is the
// app's own. failed may be nil.
func Open(ctx context.Context, folder, version string, failed func(err error, save bool)) (*Store, error) {
	c := config(folder, version)
	set, err := sqlitestore.Open(ctx, c)
	if errors.Is(err, sqlitestore.ErrMissing) && !errors.Is(err, sqlitestore.ErrLogAlone) {
		first, readErr := firstStart(folder)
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
	backups, err := backup.New(Backups(folder, version, func() *sqlitestore.Set { return set }))
	if err != nil {
		return nil, errors.Join(err, set.Close(ctx))
	}
	if failed == nil {
		failed = func(error, bool) {}
	}
	return &Store{set: set, db: db, backups: backups, failed: failed}, nil
}

// errNoFolder means that nothing is mounted. A folder made here would be gone, with
// all that was learned, at the next new container.
var errNoFolder = errors.New("the folder is missing")

// firstStart reports whether folder never had a store. A store that is gone is
// no first start: beside it lie its log, its folders or its backups.
func firstStart(folder string) (bool, error) {
	if _, err := os.Stat(folder); errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("%w: %s", errNoFolder, folder)
	}
	for _, name := range []string{liveFolder, backupFolder} {
		entries, err := os.ReadDir(filepath.Join(folder, name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, fmt.Errorf("reading the folder %s: %w", name, filesafe.ReduceOSError(err))
		}
		for _, e := range entries {
			if e.Name() != "lock" {
				return false, nil
			}
		}
	}
	return true, nil
}

// Fix is what the operator can do about an error of Open, or "" when the error
// says it. The command knows each state of the file and what helps in it.
func Fix(err error) string {
	switch {
	case errors.Is(err, errNoFolder):
		return "mount a folder of the host at /config, as the README shows. Without it, what the app learns is lost with the container"
	case errors.Is(err, sqlitestore.ErrLocked):
		return "stop the other container that uses this /config"
	case errors.Is(err, sqlitestore.ErrNetworkFolder):
		return "put /config on a local disk"
	case errors.Is(err, sqlitestore.ErrMissing), errors.Is(err, sqlitestore.ErrLogMissing), errors.Is(err, sqlitestore.ErrCopied),
		errors.Is(err, sqlitestore.ErrDamaged), errors.Is(err, sqlitestore.ErrNewer):
		return "stop the container and run the command \"store check\". It says what is wrong and what to do"
	default:
		return ""
	}
}

// Nights makes a backup every night until ctx ends. A failed one is logged and
// tried again an hour later.
func (s *Store) Nights(ctx context.Context) {
	s.backups.Nights(ctx, func() int { return backupHour })
}

// BackupLate reports whether a nightly backup is two hours late.
func (s *Store) BackupLate() bool {
	return slices.Contains(s.backups.State(time.Now()).Conditions, backup.CondLate)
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
