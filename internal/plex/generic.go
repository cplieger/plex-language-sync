package plex

import (
	"context"
	"errors"
	"log/slog"

	"github.com/cplieger/plex-language-sync/internal/streams"
	"github.com/cplieger/plexapi/v3"
)

// fetchMetadata decodes GET <path> into T via the library's generic
// FetchMetadata, adding this app's over-cap WARN. Generic methods can't
// satisfy an interface, so this non-generic wrapper is the app's seam
// over the Plex read path.
func (c *Client) fetchMetadata[T any](ctx context.Context, path plexapi.Path) ([]T, error) {
	items, err := c.FetchMetadata[T](ctx, path)
	return items, warnIfOverCap(err)
}

// fetchByKey decodes the one row carrying rk into T via the library's
// generic FetchMetadataByKey, adding this app's over-cap WARN. The library
// builds and validates the by-key path and checks the answer holds rk, so
// an answer that does not is its *plexapi.UnknownAnswerError and this app
// never reads a row count as a verdict about the item.
func (c *Client) fetchByKey[T any](ctx context.Context, rk RatingKey) (*T, error) {
	item, err := c.FetchMetadataByKey[T](ctx, rk)
	return item, warnIfOverCap(err)
}

// fetchEpisodeList is fetchMetadata under the library's large-listing
// read cap. Concrete, not generic: streams.Episode is its only
// instantiation.
func (c *Client) fetchEpisodeList(ctx context.Context, path plexapi.ListPath) ([]streams.Episode, error) {
	items, err := c.FetchMetadataList[streams.Episode](ctx, path)
	return items, warnIfOverCap(err)
}

// fetchSections is fetchMetadata for responses whose container field is
// named "Directory" (library sections).
func (c *Client) fetchSections(ctx context.Context, path plexapi.Path) ([]Section, error) {
	items, err := c.FetchDirectory[Section](ctx, path)
	return items, warnIfOverCap(err)
}

// warnIfOverCap emits this app's operator-facing WARN when a read blew
// the library's response cap. The path comes off the error, so a read
// whose path the library built itself reports the one it sent. Returns
// err unchanged.
func warnIfOverCap(err error) error {
	if tooLarge, ok := errors.AsType[*plexapi.ResponseTooLargeError](err); ok {
		slog.Warn("plex API response exceeded read cap; body truncated, likely an unfiltered or oversized response",
			"path", tooLarge.Path, "cap_bytes", tooLarge.Limit)
	}
	return err
}
