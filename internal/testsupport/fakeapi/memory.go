// Package fakeapi has a fake Plex client and a real store for the tests of the
// packages that use both. Import it from _test.go files only.
package fakeapi

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/cplieger/plex-language-sync/internal/store"
	"github.com/cplieger/plex-language-sync/internal/streams"
)

// Memory is a real store in a folder of the test, with calls that need no
// context and fail the test on an error.
type Memory struct {
	*store.Learned
	t testing.TB
}

// NewMemory returns an empty Memory that is closed when the test ends.
func NewMemory(t testing.TB) *Memory {
	t.Helper()
	st, err := store.Open(t.Context(), t.TempDir(), "test", store.Nightly{}, nil)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := st.Close(context.Background()); closeErr != nil {
			t.Errorf("closing the store: %v", closeErr)
		}
	})
	learned, err := st.Server(t.Context(), "server-1")
	if err != nil {
		t.Fatalf("Server: %v", err)
	}
	return &Memory{Learned: learned, t: t}
}

// scope splits "1001" and "1001/s2" into the show and the season of a choice.
func (m *Memory) scope(key string) (show string, season int) {
	m.t.Helper()
	show, number, found := strings.Cut(key, "/s")
	if !found {
		return show, store.WholeShow
	}
	season, err := strconv.Atoi(number)
	if err != nil {
		m.t.Fatalf("key %q: %v", key, err)
	}
	return show, season
}

// RecordIntent keeps in as user's choice under key.
func (m *Memory) RecordIntent(user, key string, in *streams.Intent) {
	m.t.Helper()
	show, season := m.scope(key)
	if _, err := m.SaveChoice(context.Background(), &store.Choice{User: user, Show: show, Season: season, Intent: *in}, nil); err != nil {
		m.t.Fatalf("SaveChoice: %v", err)
	}
}

// IntentFor returns user's choice under exactly key.
func (m *Memory) IntentFor(user, key string) (streams.Intent, bool) {
	m.t.Helper()
	show, season := m.scope(key)
	choices, err := m.Choices(context.Background(), user, show)
	if err != nil {
		m.t.Fatalf("Choices: %v", err)
	}
	for i := range choices {
		if choices[i].Season == season {
			return choices[i].Intent, true
		}
	}
	return streams.Intent{}, false
}

// LearnLanguageProfile keeps a pairing by way of a choice for a show no test has.
func (m *Memory) LearnLanguageProfile(user string, pair streams.LanguageChoice) {
	m.t.Helper()
	if _, err := m.SaveChoice(context.Background(), &store.Choice{User: user, Show: "profile", Season: store.WholeShow}, &pair); err != nil {
		m.t.Fatalf("SaveChoice: %v", err)
	}
}

// SubtitleLangForAudio returns the subtitle language learned for an audio one.
func (m *Memory) SubtitleLangForAudio(user, audio string) (string, bool) {
	m.t.Helper()
	subtitle, known, err := m.SubtitleFor(context.Background(), user, audio)
	if err != nil {
		m.t.Fatalf("SubtitleFor: %v", err)
	}
	return subtitle, known
}

// RecordApplied keeps a as what the app left on an episode.
func (m *Memory) RecordApplied(user, episode string, a streams.Applied) {
	m.t.Helper()
	if err := m.SaveApplied(context.Background(), user, episode, &a, nil); err != nil {
		m.t.Fatalf("SaveApplied: %v", err)
	}
}

// AppliedFor returns what the app left on an episode.
func (m *Memory) AppliedFor(user, episode string) (streams.Applied, bool) {
	m.t.Helper()
	a, known, err := m.Applied(context.Background(), user, episode)
	if err != nil {
		m.t.Fatalf("Applied: %v", err)
	}
	return a, known
}
