package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/plex-language-sync/internal/streams"
)

// Learned is what was learned on one Plex server.
type Learned struct {
	store  *Store
	server int64

	mu sync.Mutex
	// unsaved holds what the app left on episodes and could not save, as on a
	// full disk, or the next play would read it as the user's pick.
	unsaved map[mark]left
}

// left is the last state of an episode, and every change that led there.
type left struct {
	changes []*Change
	applied streams.Applied
}

type mark struct{ user, episode string }

// Server returns what was learned on the server Plex names machine, nothing yet
// for one the store does not know.
func (s *Store) Server(ctx context.Context, machine string) (*Learned, error) {
	l := &Learned{store: s, unsaved: map[mark]left{}}
	err := s.save(ctx, func(ctx context.Context, tx *sqlitestore.Tx) error {
		const add = "insert into servers(machine) values(?) on conflict(machine) do nothing"
		if _, err := tx.ExecContext(ctx, add, machine); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, "select id from servers where machine = ?", machine).Scan(&l.server)
	})
	if err != nil {
		return nil, err
	}
	return l, nil
}

// WholeShow is the Season of a choice for a whole show. It cannot be 0, which is
// Plex's season of specials.
const WholeShow = -1

// Choice is the tracks a person picked last for a show or for one season of it.
type Choice struct {
	User   string
	Show   string
	Intent streams.Intent
	Season int
}

// Choices returns every choice of user for show.
func (l *Learned) Choices(ctx context.Context, user, show string) ([]Choice, error) {
	return l.choices(ctx, "select user, season, picked_at, choice from choices where server = ? and show = ? and user = ?",
		show, l.server, show, user)
}

// HouseholdChoices returns every person's choices for show.
func (l *Learned) HouseholdChoices(ctx context.Context, show string) ([]Choice, error) {
	return l.choices(ctx, "select user, season, picked_at, choice from choices where server = ? and show = ?",
		show, l.server, show)
}

func (l *Learned) choices(ctx context.Context, query, show string, args ...any) (all []Choice, err error) {
	err = l.store.read(ctx, func(ctx context.Context, tx *sqlitestore.Tx) (err error) {
		all, err = sqlitestore.All(ctx, tx, scanChoice, query, args...)
		return err
	})
	for i := range all {
		all[i].Show = show
	}
	return all, err
}

func scanChoice(rows *sql.Rows) (c Choice, err error) {
	var pickedAt int64
	var text []byte
	err = rows.Scan(&c.User, &c.Season, &pickedAt, &text)
	if err != nil {
		return c, err
	}
	err = json.Unmarshal(text, &c.Intent)
	if err != nil {
		return c, fmt.Errorf("reading a stored choice: %w", err)
	}
	c.Intent.ObservedAt = pickedAt / 1000
	return c, nil
}

// SaveChoice keeps c in place of the choice its person had for the same show or
// season, and with it the subtitle language they take to an audio language, when
// profile is not nil. Both come from one pick, so they are one save. learned says
// that the language is new or another than before.
func (l *Learned) SaveChoice(ctx context.Context, c *Choice, profile *streams.LanguageChoice) (learned bool, err error) {
	text, err := json.Marshal(c.Intent)
	if err != nil {
		return false, err
	}
	err = l.store.save(ctx, func(ctx context.Context, tx *sqlitestore.Tx) (err error) {
		const keep = `insert into choices(server, show, user, season, picked_at, choice) values(?, ?, ?, ?, ?, ?)
			on conflict(server, show, user, season) do update set picked_at = excluded.picked_at, choice = excluded.choice`
		if _, err = tx.ExecContext(ctx, keep, l.server, c.Show, c.User, c.Season, c.Intent.ObservedAt*1000, string(text)); err != nil {
			return err
		}
		if profile == nil {
			return nil
		}
		const learn = `insert into profiles(server, user, audio, subtitle) values(?, ?, ?, ?)
			on conflict(server, user, audio) do update set subtitle = excluded.subtitle where subtitle <> excluded.subtitle`
		done, err := tx.ExecContext(ctx, learn, l.server, c.User, streams.ProfileKey(profile.Audio), profile.Subtitle)
		if err != nil {
			return err
		}
		changed, err := done.RowsAffected()
		learned = changed > 0
		return err
	})
	return learned && err == nil, err
}

// SubtitleFor returns the subtitle language user takes to an audio language, ""
// for none, and false when they never picked one with it.
func (l *Learned) SubtitleFor(ctx context.Context, user, audio string) (subtitle string, known bool, err error) {
	err = l.store.read(ctx, func(ctx context.Context, tx *sqlitestore.Tx) error {
		subtitle, known, err = sqlitestore.One(ctx, tx, func(rows *sql.Rows) (s string, err error) {
			err = rows.Scan(&s)
			return s, err
		}, "select subtitle from profiles where server = ? and user = ? and audio = ?", l.server, user, streams.ProfileKey(audio))
		return err
	})
	return subtitle, known, err
}

// Applied returns what the app last left on an episode for user.
func (l *Learned) Applied(ctx context.Context, user, episode string) (a streams.Applied, known bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if last, waits := l.unsaved[mark{user, episode}]; waits {
		return last.applied, true, nil
	}
	err = l.store.read(ctx, func(ctx context.Context, tx *sqlitestore.Tx) error {
		a, known, err = sqlitestore.One(ctx, tx, scanApplied,
			`select written_at, source, version, from_user, part, audio, subtitle, subtitle_unknown
			from applied where server = ? and user = ? and episode = ?`, l.server, user, episode)
		return err
	})
	return a, known, err
}

func scanApplied(rows *sql.Rows) (a streams.Applied, err error) {
	err = rows.Scan(&a.At, &a.Basis.Source, &a.Basis.Version, &a.Basis.From, &a.PartID, &a.AudioID, &a.SubtitleID, &a.SubtitleUnknown)
	a.At /= 1000
	return a, err
}

// SaveApplied keeps what the app left on an episode for user, with the change that
// led there, nil for none, and what earlier saves could not keep.
func (l *Learned) SaveApplied(ctx context.Context, user, episode string, a *streams.Applied, change *Change) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	last := left{applied: *a, changes: l.unsaved[mark{user, episode}].changes}
	if change != nil {
		last.changes = append(last.changes, change)
	}
	l.unsaved[mark{user, episode}] = last
	err := l.store.save(ctx, func(ctx context.Context, tx *sqlitestore.Tx) error {
		for m, last := range l.unsaved {
			if err := saveApplied(ctx, tx, l.server, m, &last.applied); err != nil {
				return err
			}
			for _, c := range last.changes {
				if err := saveChange(ctx, tx, l.server, c); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err == nil {
		clear(l.unsaved)
	}
	return err
}

func saveApplied(ctx context.Context, tx *sqlitestore.Tx, server int64, m mark, a *streams.Applied) error {
	_, err := tx.ExecContext(ctx, `insert into applied(server, user, episode, written_at, source, version, from_user, part, audio, subtitle, subtitle_unknown)
			values(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			on conflict(server, user, episode) do update set written_at = excluded.written_at, source = excluded.source,
				version = excluded.version, from_user = excluded.from_user, part = excluded.part, audio = excluded.audio,
				subtitle = excluded.subtitle, subtitle_unknown = excluded.subtitle_unknown`,
		server, m.user, m.episode, a.At*1000, a.Basis.Source, a.Basis.Version, a.Basis.From, a.PartID, a.AudioID, a.SubtitleID, a.SubtitleUnknown)
	return err
}
