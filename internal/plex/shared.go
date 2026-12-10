package plex

import (
	"context"

	"github.com/cplieger/plexapi/v4"
)

// SharedUserTokens fetches shared user tokens from the plex.tv
// shared_servers endpoint. This calls the plex.tv API (not the local
// server) through the library's TV client, which never skips TLS
// verification and never follows redirects — the admin token must not be
// forwarded anywhere but plex.tv. The TV client sends through the proxy
// NewClient was given, unless TVClient replaces it.
func (c *Client) SharedUserTokens(ctx context.Context, machineIdentifier string) ([]SharedServerXML, error) {
	opt := plexapi.WithTVProxy(c.proxy)
	if c.TVClient != nil {
		opt = plexapi.WithTVHTTPClient(c.TVClient)
	}
	tv, err := plexapi.NewTV(c.Token(), opt)
	if err != nil {
		return nil, err
	}
	return tv.SharedServers(ctx, machineIdentifier)
}
