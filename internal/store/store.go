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

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/sqlitestore"
)

const (
	liveFolder   = "sqlite-live"
	backupFolder = "backups"
	fileName     = "learned"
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
	set *sqlitestore.Set
	db  *sqlitestore.DB
	// failed hears of every read and save that failed for another reason than the
	// end of its context.
	failed func(err error, save bool)
}

// Open opens the store in folder, and makes it at a first start. version is the
// app's own. failed may be nil.
func Open(ctx context.Context, folder, version string, failed func(err error, save bool)) (*Store, error) {
	c := sqlitestore.Config{
		Dir: filepath.Join(folder, liveFolder), Version: version,
		Files: []sqlitestore.File{{Name: fileName, Parts: []sqlitestore.Part{part}}},
	}
	set, err := sqlitestore.Open(ctx, c)
	if errors.Is(err, sqlitestore.ErrMissing) && !errors.Is(err, sqlitestore.ErrLogAlone) {
		first, readErr := firstStart(folder)
		if readErr != nil {
			return nil, readErr
		}
		if first {
			slog.Info("store.created", "folder", liveFolder)
			set, err = sqlitestore.Create(ctx, c)
		}
	}
	if err != nil {
		return nil, err
	}
	db, err := set.DB(fileName)
	if err != nil {
		return nil, errors.Join(err, set.Close(ctx))
	}
	if failed == nil {
		failed = func(error, bool) {}
	}
	return &Store{set: set, db: db, failed: failed}, nil
}

// firstStart reports whether folder never had a store. A store that is gone is
// no first start: beside it lie its log, its folders or its backups.
func firstStart(folder string) (bool, error) {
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
// says it.
func Fix(err error) string {
	switch {
	case errors.Is(err, sqlitestore.ErrMissing), errors.Is(err, sqlitestore.ErrLogMissing),
		errors.Is(err, sqlitestore.ErrCopied), errors.Is(err, sqlitestore.ErrDamaged):
		return "stop the container, then put the whole folder sqlite-live back as it was, or move it out of /config to learn the languages again"
	case errors.Is(err, sqlitestore.ErrLocked):
		return "stop the other container that uses this /config"
	case errors.Is(err, sqlitestore.ErrNetworkFolder):
		return "put /config on a local disk"
	case errors.Is(err, sqlitestore.ErrNewer):
		return "start the newer version of the app again"
	default:
		return ""
	}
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
