package plex

import (
	"context"

	"github.com/cplieger/plex-language-sync/internal/streams"
	"github.com/cplieger/plexapi/v3"
)

// fetchMetadata decodes GET <path> into T via the library's generic
// FetchMetadata. Generic methods can't satisfy an interface, so this
// non-generic wrapper is the app's seam over the Plex read path.
func (c *Client) fetchMetadata[T any](ctx context.Context, path plexapi.Path) ([]T, error) {
	return c.FetchMetadata[T](ctx, path)
}

// fetchByKey decodes the one row carrying rk into T via the library's
// generic FetchMetadataByKey. The library builds and validates the by-key
// path and checks the answer holds rk, so an answer that does not is its
// *plexapi.UnknownAnswerError and this app never reads a row count as a
// verdict about the item.
func (c *Client) fetchByKey[T any](ctx context.Context, rk RatingKey) (*T, error) {
	return c.FetchMetadataByKey[T](ctx, rk)
}

// fetchEpisodeList is fetchMetadata under the library's large-listing
// read cap. Concrete, not generic: streams.Episode is its only
// instantiation.
func (c *Client) fetchEpisodeList(ctx context.Context, path plexapi.ListPath) ([]streams.Episode, error) {
	return c.FetchMetadataList[streams.Episode](ctx, path)
}

// fetchSections is fetchMetadata for responses whose container field is
// named "Directory" (library sections).
func (c *Client) fetchSections(ctx context.Context, path plexapi.Path) ([]Section, error) {
	return c.FetchDirectory[Section](ctx, path)
}
