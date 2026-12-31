package store

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/sqlitestore"
	"github.com/cplieger/go/sqlitestore/backup"
)

// Codes are what can be wrong with the file and its backups.
var Codes = slices.Concat(sqlitestore.ConditionCodes(), backup.ConditionCodes())

// Detail is what the condition with this code means for whoever runs the app.
func Detail(code string) string {
	i := slices.IndexFunc(Codes, func(c health.Code) bool { return c.Name == code })
	if i < 0 {
		return ""
	}
	return Codes[i].Meaning
}

// Conditions are what is wrong now, and each one that nobody can judge now as it was
// last. The second value is the one file that the codes of the store speak of.
func (s *Store) Conditions(ctx context.Context) ([]health.Condition, map[string][]string, error) {
	state, err := s.db.State(ctx)
	if err != nil && (errors.Is(err, sqlitestore.ErrClosed) || ctx.Err() != nil) {
		return nil, nil, err
	}
	now := slices.Concat(state.Conditions, s.backups.State(time.Now()).Conditions)
	return s.known.Fill(now, state.Unasked...), map[string][]string{Codes[0].Subject: {fileName}}, nil
}

const (
	lookEvery = time.Minute
	// repeatEvery keeps the rules over the log firing, whose range is over twice as
	// long. A disk that is low can stay so for months.
	repeatEvery = time.Hour
)

// LogConditions writes a line when a condition begins and when it ends, and one every
// hour between, until ctx ends. The first look is a minute after the start, since a
// store that has just opened knows little of its backups.
func (s *Store) LogConditions(ctx context.Context) {
	said, err := health.NewConditionLog(Codes, health.ConditionLogOptions{Detail: Detail, Repeat: repeatEvery})
	if err != nil {
		slog.Error("store.conditions.no_log", "error", err)
		return
	}
	look := time.NewTicker(lookEvery)
	defer look.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-look.C:
		}
		if now, _, err := s.Conditions(ctx); err == nil {
			said.Record(now)
		}
	}
}
