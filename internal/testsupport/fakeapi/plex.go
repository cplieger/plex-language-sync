package fakeapi

import (
	"context"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/cplieger/plex-language-sync/internal/plex"
	"github.com/cplieger/plex-language-sync/internal/streams"
	"github.com/cplieger/plexapi/v4"
)

// Plex is the test stand-in for the Plex client. All methods are
// concurrency-safe. Fields are exported for direct test setup.
type Plex struct {
	EpisodeErr          error
	SetAudioErr         error
	SetSubtitleErr      error
	DisableErr          error
	ShowEpisodesErr     error
	ShowEpisodesByShow  map[string][]streams.Episode
	EpisodeByKey        map[string]*streams.Episode
	SeasonEpisodesByKey map[string][]streams.Episode
	ShowMetadataByKey   map[string]*plex.Show
	RecentlyAddedBySec  map[string][]streams.Episode
	HistoryItems        []plex.HistoryItem
	Sections            []plex.Section
	callNames           []string
	writes              []Write
	Calls               atomic.Int64
	mu                  sync.Mutex
}

// CallNames returns a copy of the ordered call log.
func (f *Plex) CallNames() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.callNames))
	copy(out, f.callNames)
	return out
}

// Write is one stream-selection write the fake accepted. StreamID is 0 for a
// subtitle disable.
type Write struct {
	Kind     string // "audio", "subtitle" or "subtitle-off"
	PartID   int
	StreamID int
}

// Writes returns a copy of the accepted writes in the order they arrived; a
// write answered with a configured error is not one.
func (f *Plex) Writes() []Write {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.writes)
}

// Episode returns the episode identified by key, or the unknown-answer
// error of a by-key read whose answer did not carry it if EpisodeByKey has
// no matching entry, modelling the real client. Set EpisodeErr for any
// other failure.
func (f *Plex) Episode(_ context.Context, key plex.RatingKey) (*streams.Episode, error) {
	f.record("Episode:" + key.String())
	if f.EpisodeErr != nil {
		return nil, f.EpisodeErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ep, ok := f.EpisodeByKey[key.String()]
	if !ok {
		return nil, unknownAnswer(key)
	}
	return ep, nil
}

// unknownAnswer is what the real client returns when a by-key answer does
// not hold the asked key: the library's *UnknownAnswerError with code 200,
// which says this server did not answer for the key and nothing about
// whether the item exists.
func unknownAnswer(key plex.RatingKey) error {
	return &plexapi.UnknownAnswerError{
		Method: http.MethodGet,
		Path:   "/library/metadata/" + key.String(),
		Code:   http.StatusOK,
	}
}

// ShowEpisodes returns all episodes stored under showRatingKey in ShowEpisodesByShow.
func (f *Plex) ShowEpisodes(_ context.Context, showRatingKey plex.RatingKey) ([]streams.Episode, error) {
	f.record("ShowEpisodes:" + showRatingKey.String())
	if f.ShowEpisodesErr != nil {
		return nil, f.ShowEpisodesErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ShowEpisodesByShow[showRatingKey.String()], nil
}

// SeasonEpisodes returns all episodes stored under key in SeasonEpisodesByKey.
func (f *Plex) SeasonEpisodes(_ context.Context, key plex.RatingKey) ([]streams.Episode, error) {
	f.record("SeasonEpisodes:" + key.String())
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.SeasonEpisodesByKey[key.String()], nil
}

// ShowMetadata returns the show metadata stored under key in ShowMetadataByKey,
// or the unknown-answer error of a by-key read whose answer did not carry
// the key if no entry exists, modelling the real client.
func (f *Plex) ShowMetadata(_ context.Context, key plex.RatingKey) (*plex.Show, error) {
	f.record("ShowMetadata:" + key.String())
	f.mu.Lock()
	defer f.mu.Unlock()
	show, ok := f.ShowMetadataByKey[key.String()]
	if !ok {
		return nil, unknownAnswer(key)
	}
	return show, nil
}

// RecentlyAdded returns the recently-added episodes stored under sectionKey in RecentlyAddedBySec.
func (f *Plex) RecentlyAdded(_ context.Context, sectionKey plex.RatingKey, _ int64) ([]streams.Episode, error) {
	f.record("RecentlyAdded:" + sectionKey.String())
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.RecentlyAddedBySec[sectionKey.String()], nil
}

// History returns the HistoryItems slice configured on the fake.
func (f *Plex) History(_ context.Context, _ int64) ([]plex.HistoryItem, error) {
	f.record("History")
	return f.HistoryItems, nil
}

// ShowSections returns the Sections slice configured on the fake.
func (f *Plex) ShowSections(_ context.Context) ([]plex.Section, error) {
	f.record("ShowSections")
	return f.Sections, nil
}

// SetAudioStream records the call and returns SetAudioErr.
func (f *Plex) SetAudioStream(_ context.Context, sel plexapi.StreamSelection) error {
	f.record("SetAudio")
	return f.accept(f.SetAudioErr, Write{Kind: "audio", PartID: sel.PartID, StreamID: sel.StreamID})
}

// SetSubtitleStream records the call and returns SetSubtitleErr.
func (f *Plex) SetSubtitleStream(_ context.Context, sel plexapi.StreamSelection) error {
	f.record("SetSubtitle")
	return f.accept(f.SetSubtitleErr, Write{Kind: "subtitle", PartID: sel.PartID, StreamID: sel.StreamID})
}

// DisableSubtitles records the call and returns DisableErr.
func (f *Plex) DisableSubtitles(_ context.Context, partID int) error {
	f.record("DisableSubtitle")
	return f.accept(f.DisableErr, Write{Kind: "subtitle-off", PartID: partID})
}

func (f *Plex) accept(err error, w Write) error {
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.writes = append(f.writes, w)
	f.mu.Unlock()
	return nil
}

func (f *Plex) record(name string) {
	f.Calls.Add(1)
	f.mu.Lock()
	f.callNames = append(f.callNames, name)
	f.mu.Unlock()
}

// Compile-time assertion that the fake covers every method any consumer
// declares for the Plex client. Spelled out rather than referencing a shared
// interface: consumers each declare their own 1-, 3- or 4-method subset, and
// this is the union those subsets are drawn from. A consumer adding a method it
// needs will fail to compile against the fake until it is added here too.
var _ interface {
	Episode(ctx context.Context, ratingKey plex.RatingKey) (*streams.Episode, error)
	ShowEpisodes(ctx context.Context, showRatingKey plex.RatingKey) ([]streams.Episode, error)
	SeasonEpisodes(ctx context.Context, seasonRatingKey plex.RatingKey) ([]streams.Episode, error)
	ShowMetadata(ctx context.Context, showRatingKey plex.RatingKey) (*plex.Show, error)
	RecentlyAdded(ctx context.Context, sectionKey plex.RatingKey, sinceUnix int64) ([]streams.Episode, error)
	History(ctx context.Context, sinceUnix int64) ([]plex.HistoryItem, error)
	ShowSections(ctx context.Context) ([]plex.Section, error)
	SetAudioStream(ctx context.Context, sel plexapi.StreamSelection) error
	SetSubtitleStream(ctx context.Context, sel plexapi.StreamSelection) error
	DisableSubtitles(ctx context.Context, partID int) error
} = (*Plex)(nil)
