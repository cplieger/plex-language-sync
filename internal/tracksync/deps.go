package tracksync

import (
	"context"

	"github.com/cplieger/plex-language-sync/internal/plex"
	"github.com/cplieger/plex-language-sync/internal/store"
	"github.com/cplieger/plex-language-sync/internal/streams"
	"github.com/cplieger/plex-language-sync/internal/users"
	"github.com/cplieger/plexapi/v4"
)

// plexReader is the read half of the per-user client: resolve one episode,
// and enumerate a show's or a season's episodes to propagate across.
type plexReader interface {
	Episode(ctx context.Context, ratingKey plex.RatingKey) (*streams.Episode, error)
	ShowEpisodes(ctx context.Context, showRatingKey plex.RatingKey) ([]streams.Episode, error)
	SeasonEpisodes(ctx context.Context, seasonRatingKey plex.RatingKey) ([]streams.Episode, error)
}

// plexWriter is the stream-selection write surface. Plex records a selection
// against the requesting token's user, so these must be called on a per-user
// client and never on the admin client as a fallback.
type plexWriter interface {
	SetAudioStream(ctx context.Context, sel plexapi.StreamSelection) error
	SetSubtitleStream(ctx context.Context, sel plexapi.StreamSelection) error
	DisableSubtitles(ctx context.Context, partID int) error
}

// PlexReadWriter is a per-user client: it reads an episode's current state and
// writes the new selection through the same token. Exported because the
// composition root names it as the per-user client's result type.
type PlexReadWriter interface {
	plexReader
	plexWriter
}

// userClientFunc returns the per-user read+write Plex client for a userID, or
// nil when none can be built. Nil means skip the user: falling back to the
// admin client would record the selection against the admin's account and
// silently drop the target user's preference.
type userClientFunc func(userID string) PlexReadWriter

// memory is the knowledge this package creates and re-reads: each person's
// choices for a show, the subtitle language they take to an audio language, and
// what the app left on each episode for each of them. Every error is one of the
// store or of the context, and ends what the caller is doing.
type memory interface {
	Choices(ctx context.Context, userID, show string) ([]store.Choice, error)
	HouseholdChoices(ctx context.Context, show string) ([]store.Choice, error)
	// SaveChoice is for a pick that was seen in a play session, never for one
	// worked out later. profile is nil when the pick teaches no language.
	// learned says that it taught something new.
	SaveChoice(ctx context.Context, c *store.Choice, profile *streams.LanguageChoice) (learned bool, err error)
	SubtitleFor(ctx context.Context, userID, audioLang string) (string, bool, error)
	Applied(ctx context.Context, userID, episode string) (streams.Applied, bool, error)
	// change is nil when the app set nothing.
	SaveApplied(ctx context.Context, userID, episode string, a *streams.Applied, change *store.Change) error
}

// userLookup enumerates the users to fan out to and names them for logs.
type userLookup interface {
	All() []users.Account
	Name(userID string) string
}

// episodeSkipper is the ignore decision: should this episode be left alone.
type episodeSkipper interface {
	ShouldSkipEpisode(ctx context.Context, ref *streams.Episode) (bool, error)
}
