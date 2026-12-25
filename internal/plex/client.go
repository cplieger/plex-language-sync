// Package plex adapts the shared github.com/cplieger/plexapi/v4 client
// for plex-language-sync. The library owns the requests (redirects, retries,
// bounded reads); this package owns the http.Clients that carry them (proxy,
// CA pinning, time limits), decode types (internal/streams), and the
// app-facing method vocabulary.
package plex

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/outbound/httpclient"
	"github.com/cplieger/go/outbound/rest"
	"github.com/cplieger/plexapi/v4"
)

const (
	// requestTimeout bounds one try of a request to the Plex server, its
	// answer included, and answerTimeout the wait for Plex to begin that
	// answer.
	requestTimeout = 2 * time.Minute
	answerTimeout  = 15 * time.Second
	// rateLimitWait is the longest wait before a request Plex answered with 429
	// is sent again.
	rateLimitWait = 5 * time.Second
	// tvTimeout bounds one request to plex.tv.
	tvTimeout = 30 * time.Second
)

// Client is an HTTP client for a single Plex Media Server base URL + auth
// token. Build one with NewClient; derive per-user clients with ForToken.
type Client struct {
	*plexapi.Client
	// TVClient carries the plex.tv (shared-server) lookups. Tests point it
	// at a local server.
	TVClient *http.Client

	address   *url.URL
	transport *http.Transport
}

// Options configures NewClient. Field order is govet fieldalignment's,
// not editorial.
type Options struct {
	// Proxy picks the proxy for each request to the Plex server, the
	// WebSocket upgrade and plex.tv: a nil URL dials direct. Nil dials every
	// request direct.
	Proxy func(*http.Request) (*url.URL, error)
	// ServerURL is the Plex server base URL. Required.
	ServerURL string
	// Token authenticates every request.
	Token masked.Secret
	// CACertPath, when non-empty, pins the PEM file at that path as the
	// sole TLS trust anchor (verification stays ON). Empty uses the OS
	// trust store.
	CACertPath string
}

// NewClient validates opts and returns a Client. An error names the setting to
// fix and never holds its value.
func NewClient(opts Options) (*Client, error) {
	way := []httpclient.TransportOption{httpclient.WithProxy(opts.Proxy), httpclient.WithHeaderTimeout(answerTimeout)}
	transport := httpclient.Transport(way...)
	if opts.CACertPath != "" {
		pem, err := httpclient.ReadCAFile("PLEX_CA_CERT_PATH", opts.CACertPath)
		if err != nil {
			return nil, err
		}
		if transport, err = httpclient.CATransport(pem, way...); err != nil {
			return nil, err
		}
	}

	api, err := plexapi.New(opts.ServerURL, opts.Token, &http.Client{Transport: transport, Timeout: requestTimeout},
		httpclient.WithRateLimitRetry(rateLimitWait),
		httpclient.WithExhaustedLevel(slog.LevelDebug)) // the caller logs a failed read
	switch {
	case errors.Is(err, rest.ErrAddress):
		return nil, fmt.Errorf("invalid PLEX_URL: %w", err)
	case err != nil:
		return nil, fmt.Errorf("invalid PLEX_TOKEN: %w", err)
	}
	address, err := url.Parse(opts.ServerURL)
	if err != nil {
		return nil, errors.New("invalid PLEX_URL") // the cause quotes the address
	}
	if api.Unencrypted() {
		slog.Warn(rest.InTheClear, "service", "plex")
	}
	return &Client{
		Client:    api,
		TVClient:  httpclient.New(tvTimeout, httpclient.WithProxy(opts.Proxy)),
		address:   address,
		transport: transport,
	}, nil
}

// ForToken derives a same-server Client for a different (user-scoped)
// token, sharing the transport and connection pool. Plex records
// stream-selection writes against the requesting token's user, so
// per-user writes must go through a per-user client. It refuses a token that
// cannot be one, such as an empty one.
func (c *Client) ForToken(token masked.Secret) (*Client, error) {
	api, err := c.Client.ForToken(token)
	if err != nil {
		return nil, err
	}
	user := *c
	user.Client = api
	return &user, nil
}

// BaseURL returns the Plex server's address.
func (c *Client) BaseURL() *url.URL { return c.address }

// BaseTransport returns a copy of the transport to the Plex server (CA trust,
// proxy and time limit included), for the WebSocket upgrade.
func (c *Client) BaseTransport() *http.Transport { return c.transport.Clone() }

// DisableSubtitles turns the subtitles of a media part off.
func (c *Client) DisableSubtitles(ctx context.Context, partID int) error {
	return c.SetSubtitleStream(ctx, plexapi.StreamSelection{PartID: partID})
}
