package deepscan

import (
	"context"

	"github.com/cplieger/plex-language-sync/internal/plex"
	"github.com/cplieger/plex-language-sync/internal/streams"
)

// plexReader is the admin-scoped read surface the sweep needs: enumerate
// sections, replay recent history, list recently-added episodes, and resolve
// one episode.
type plexReader interface {
	Episode(ctx context.Context, ratingKey plex.RatingKey) (*streams.Episode, error)
	RecentlyAdded(ctx context.Context, sectionKey plex.RatingKey, sinceUnix int64) ([]streams.Episode, error)
	History(ctx context.Context, sinceUnix int64) ([]plex.HistoryItem, error)
	ShowSections(ctx context.Context) ([]plex.Section, error)
}

// EpisodeReader is the one thing the deep scan asks of a per-user client:
// resolve an episode under that user's token. Exported because the
// composition root names it as the per-user client's result type.
//
// One method, because tracksync derives its own client from the userID
// rather than taking one — the mismatch between "whose client" and "whose
// intent" cannot be constructed.
type EpisodeReader interface {
	Episode(ctx context.Context, ratingKey plex.RatingKey) (*streams.Episode, error)
}

// userClientFunc returns the per-user client for a userID, or nil when none can
// be built. Nil means skip the history item for that user.
type userClientFunc func(userID string) EpisodeReader

// runLedger keeps a recently added episode from being seeded twice: Mark is false
// for a key that was marked lately.
type runLedger interface {
	Mark(key string) bool
	// Forget lets an episode be seeded again after a failure.
	Forget(key string)
}

// skipChecker is the ignore decision. Two methods: the library-only check for
// the recently-added loop (only a section title in hand) and the full
// episode check once a reference exists.
type skipChecker interface {
	IgnoreLibrary(title string) bool
	ShouldSkipEpisode(ctx context.Context, ref *streams.Episode) (bool, error)
}

// syncer is the propagation this pass drives, declared here so deepscan does
// not import internal/tracksync.
type syncer interface {
	Reconcile(ctx context.Context, userID string, episode *streams.Episode, trigger string) error
	SeedEpisode(ctx context.Context, episode *streams.Episode, trigger string) error
	SeedsNewEpisodes() bool
}

// beater is the deep-scan loop's liveness entry.
type beater interface {
	Beat()
}

// noBeat is the beater of Deps that name none.
type noBeat struct{}

func (noBeat) Beat() {}
