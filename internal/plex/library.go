package plex

import (
	"context"

	"github.com/cplieger/plex-language-sync/internal/streams"
	"github.com/cplieger/plexapi/v3"
)

// ShowSections returns the TV-show library sections.
func (c *Client) ShowSections(ctx context.Context) ([]Section, error) {
	sections, err := c.fetchSections(ctx, plexapi.SectionsPath())
	if err != nil {
		return nil, err
	}
	shows := sections[:0]
	for _, s := range sections {
		if s.Type == plexapi.SectionTypeShow {
			shows = append(shows, s)
		}
	}
	return shows, nil
}

// Episode fetches episode (or any library item) metadata by rating key.
// The library validates the key, builds the single-item path and returns
// the row carrying that key; an answer that does not hold it is its
// *plexapi.UnknownAnswerError, which says this server did not answer for
// the key, never that the item is gone.
func (c *Client) Episode(ctx context.Context, rk RatingKey) (*streams.Episode, error) {
	return c.fetchByKey[streams.Episode](ctx, rk)
}

// ShowEpisodes returns every episode in a show (allLeaves).
func (c *Client) ShowEpisodes(ctx context.Context, rk RatingKey) ([]streams.Episode, error) {
	path, err := plexapi.AllLeavesPath(rk)
	if err != nil {
		return nil, err
	}
	return c.fetchMetadata[streams.Episode](ctx, path)
}

// SeasonEpisodes returns the episodes of a single season (children).
func (c *Client) SeasonEpisodes(ctx context.Context, rk RatingKey) ([]streams.Episode, error) {
	path, err := plexapi.ChildrenPath(rk)
	if err != nil {
		return nil, err
	}
	return c.fetchMetadata[streams.Episode](ctx, path)
}

// ShowMetadata fetches the show-level metadata (labels) for a show.
// /library/metadata/{key} returns whatever type the key points to, so this
// is Episode's read decoded into *Show: a show response has no
// Media/Part/Stream, and its one consumer reads only Label.
func (c *Client) ShowMetadata(ctx context.Context, rk RatingKey) (*Show, error) {
	return c.fetchByKey[Show](ctx, rk)
}

// RecentlyAdded fetches recently added episodes from a library section,
// filtered server-side by addedAt >= sinceUnix. The path — including the
// literal single-char `addedAt>=` operator — is the library's
// RecentlyAddedPath builder; this app owns only the Episode decode shape.
// The builder returns a ListPath, so the read rides the large-listing cap
// like the library's own typed method (this call site once sat under the
// 10 MB general cap while plexapi's RecentlyAdded used 40 MB — the
// cap-class drift the typed builders now close at compile time).
func (c *Client) RecentlyAdded(ctx context.Context, sectionKey RatingKey, sinceUnix int64) ([]streams.Episode, error) {
	path, err := plexapi.RecentlyAddedPath(sectionKey, MetadataTypeEpisode, sinceUnix)
	if err != nil {
		return nil, err
	}
	return c.fetchEpisodeList(ctx, path)
}
