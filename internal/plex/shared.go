package plex

import (
	"context"

	"github.com/cplieger/go/outbound/httpclient"
	"github.com/cplieger/plexapi/v4"
)

// SharedUserTokens fetches shared user tokens from the plex.tv
// shared_servers endpoint. This calls the plex.tv API (not the local
// server) through TVClient, once: users.Manager.RefreshLoop asks again.
func (c *Client) SharedUserTokens(ctx context.Context, machineIdentifier string) ([]SharedServerXML, error) {
	tv, err := plexapi.NewTV(c.Token(), c.TVClient, httpclient.WithMaxAttempts(1))
	if err != nil {
		return nil, err
	}
	return tv.SharedServers(ctx, machineIdentifier)
}
