package store

import (
	"context"
	"database/sql"
	"math"
	"slices"
	"time"

	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/plex-language-sync/internal/streams"
)

const changes = `
create table changes(
	id integer primary key autoincrement,
	server integer not null references servers(id) on delete cascade,
	changed_at integer not null,
	user text not null,
	name text not null,
	show text not null,
	season integer not null,
	episode integer not null,
	audio_from text not null,
	audio_to text not null,
	subtitle_from text not null,
	subtitle_to text not null,
	source integer not null,
	from_name text not null
) strict;
create index changes_by_time on changes(changed_at, id);
create index changes_by_server on changes(server);`

const (
	// KeepChanges is how long a change can be looked up.
	KeepChanges = 90 * 24 * time.Hour
	// maxChanges is how many Changes returns at most.
	maxChanges = 10_000
)

// Change is one episode on which the app set other tracks for a user. The names are
// those of that day: Plex may know neither the user nor the file any more.
type Change struct {
	At           time.Time      `json:"at"`
	User         string         `json:"user"`
	Name         string         `json:"name"`
	Show         string         `json:"show"`
	AudioFrom    string         `json:"audio_from"`
	AudioTo      string         `json:"audio_to"`
	SubtitleFrom string         `json:"subtitle_from"`
	SubtitleTo   string         `json:"subtitle_to"`
	FromName     string         `json:"from_name"` // whose choice it was, for streams.SourceHousehold
	Season       int            `json:"season"`
	Episode      int            `json:"episode"`
	Source       streams.Source `json:"source"`
}

// Changes returns what the app changed since then on every Plex server, the oldest
// first, and of more than 10,000 changes the newest.
func (s *Store) Changes(ctx context.Context, since time.Time) (all []Change, err error) {
	err = s.read(ctx, func(ctx context.Context, tx *sqlitestore.Tx) (err error) {
		all, err = sqlitestore.All(ctx, tx, scanChange,
			`select changed_at, user, name, show, season, episode, audio_from, audio_to, subtitle_from, subtitle_to, source, from_name
			from changes where changed_at between ? and ? order by changed_at desc, id desc limit ?`,
			since.UnixMilli(), int64(math.MaxInt64), maxChanges)
		return err
	})
	slices.Reverse(all)
	return all, err
}

func scanChange(rows *sql.Rows) (c Change, err error) {
	var at int64
	err = rows.Scan(&at, &c.User, &c.Name, &c.Show, &c.Season, &c.Episode,
		&c.AudioFrom, &c.AudioTo, &c.SubtitleFrom, &c.SubtitleTo, &c.Source, &c.FromName)
	c.At = time.UnixMilli(at).UTC()
	return c, err
}

// saveChange keeps c, and lets go of what is older than KeepChanges, a piece at a
// time.
func saveChange(ctx context.Context, tx *sqlitestore.Tx, server int64, c *Change) error {
	_, err := tx.ExecContext(ctx, `insert into changes(server, changed_at, user, name, show, season, episode, audio_from, audio_to, subtitle_from, subtitle_to, source, from_name)
		values(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		server, c.At.UnixMilli(), c.User, c.Name, c.Show, c.Season, c.Episode,
		c.AudioFrom, c.AudioTo, c.SubtitleFrom, c.SubtitleTo, c.Source, c.FromName)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "delete from changes where id in (select id from changes where changed_at < ? order by changed_at limit 1000)",
		c.At.Add(-KeepChanges).UnixMilli())
	return err
}
