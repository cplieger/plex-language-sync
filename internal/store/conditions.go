package store

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/sqlitestore/backup"
)

// Codes are what can be wrong with the file and its backups: the codes that the
// library has, with what they mean.
var Codes = health.Codes{
	{Name: sqlitestore.CondUnknown, Level: health.LevelProblem, Meaning: "Nobody knows whether a save reached the disk, so the app ends and starts again."},
	{Name: sqlitestore.CondDamaged, Level: health.LevelProblem, Meaning: "The nightly check found damage in the file."},
	{Name: sqlitestore.CondFailing, Level: health.LevelProblem, Meaning: "The disk has refused every save for two minutes."},
	{Name: sqlitestore.CondFull, Level: health.LevelProblem, Meaning: "The file has reached its limit."},
	{Name: sqlitestore.CondNearFull, Level: health.LevelWarning, Meaning: "The file is over four fifths of its limit."},
	{Name: sqlitestore.CondDiskLow, Level: health.LevelWarning, Meaning: "The disk has less than 256 MB left, or less than the file is large."},
	{Name: sqlitestore.CondLogLong, Level: health.LevelWarning, Meaning: "The log beside the file is over 64 MB."},
	{Name: backup.CondLate, Level: health.LevelWarning, Meaning: "A nightly backup is two hours late."},
	{Name: backup.CondFailed, Level: health.LevelWarning, Meaning: "The last try of a backup failed."},
	{Name: backup.CondFolderGone, Level: health.LevelWarning, Meaning: "The folder for the backups was not there at the last try."},
	{Name: backup.CondOldStay, Level: health.LevelWarning, Meaning: "A backup that is too old could not be removed."},
}

// sizeCodes are those of Codes that come from the size of the file or the disk.
var sizeCodes = []string{sqlitestore.CondFull, sqlitestore.CondNearFull, sqlitestore.CondDiskLow, sqlitestore.CondLogLong}

// began is when each condition was first read since it last ended.
type began struct {
	at map[string]time.Time
	mu sync.Mutex
}

// Conditions are what is wrong now, in the order of Codes. No code has an
// instance, so the configured ones are nil.
func (s *Store) Conditions(ctx context.Context) ([]health.Condition, map[string][]string, error) {
	state, err := s.db.State(ctx)
	if err != nil && (errors.Is(err, sqlitestore.ErrClosed) || ctx.Err() != nil) {
		return nil, nil, err
	}
	now := time.Now().UTC().Truncate(time.Second)
	holds := state.Conditions()
	if err != nil {
		// A file too damaged to say its size: what was found out before stands.
		holds = slices.DeleteFunc(holds, func(c string) bool { return slices.Contains(sizeCodes, c) })
	}
	holds = append(holds, s.backups.State(now).Conditions...)
	s.began.mu.Lock()
	defer s.began.mu.Unlock()
	at := make(map[string]time.Time, len(holds))
	var out []health.Condition
	for _, c := range Codes {
		if !slices.Contains(holds, c.Name) {
			continue
		}
		at[c.Name] = now
		if since, ok := s.began.at[c.Name]; ok {
			at[c.Name] = since
		}
		out = append(out, health.Condition{Code: c.Name, Level: c.Level, Since: at[c.Name]})
	}
	s.began.at = at
	return out, nil, nil
}
