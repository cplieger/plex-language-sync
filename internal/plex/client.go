// Package plex adapts the shared github.com/cplieger/plexapi/v4 client
// for plex-language-sync. Transport hardening (redirects, CA pinning,
// retry, bounded reads) is the library's; this package owns construction
// shapes, decode types (internal/streams), and the app-facing method
// vocabulary.
package plex

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/plexapi/v4"
)

// HTTPStatusError is the library's non-200 error, aliased so the startup
// fatal-vs-transient classifier matches it with errors.As.
type HTTPStatusError = plexapi.StatusError

// Client is an HTTP client for a single Plex Media Server base URL + auth
// token. Build one with NewClient; derive per-user clients with ForToken.
type Client struct {
	*plexapi.Client
	// TVClient overrides the HTTP client for plex.tv (shared-server)
	// lookups; nil leaves the library's hardened default. Carried on the
	// value rather than a package global, which forced serial tests for
	// a seam production never used. ForToken propagates it.
	TVClient *http.Client
	// proxy is the outbound proxy NewClient was given, kept for the plex.tv
	// client SharedUserTokens builds. ForToken propagates it.
	proxy func(*http.Request) (*url.URL, error)
}

// Options configures NewClient. Field order is govet fieldalignment's,
// not editorial.
type Options struct {
	// TVClient overrides the HTTP client for plex.tv (shared-server)
	// lookups. Nil leaves the library's hardened default; set only by
	// tests pointing those lookups at a local httptest server.
	TVClient *http.Client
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

// errInvalidServerURL names the setting of an address plexapi.New refused.
var errInvalidServerURL = errors.New("invalid PLEX_URL")

// NewClient validates opts.ServerURL and returns a Client. A refused address is
// an errInvalidServerURL with the reason, and never carries the address.
func NewClient(opts Options) (*Client, error) {
	apiOpts, err := caOptions(opts.CACertPath)
	if err != nil {
		return nil, err
	}
	apiOpts = append(apiOpts, plexapi.WithProxy(opts.Proxy))
	api, err := plexapi.New(opts.ServerURL, opts.Token, apiOpts...)
	if err != nil {
		if bad, ok := errors.AsType[*httpclient.BaseURLError](err); ok {
			// The library's sentence sends the login to a setting, and this app has none for it.
			if bad.Reason == httpclient.BaseURLUserInfo {
				return nil, fmt.Errorf("%w: take the user name and password out of the address, since the app signs in with PLEX_TOKEN alone, and write any other @ in it as %%40", errInvalidServerURL)
			}
			return nil, fmt.Errorf("%w: %w", errInvalidServerURL, bad)
		}
		return nil, fmt.Errorf("invalid PLEX_TOKEN: %w", err)
	}
	return &Client{Client: api, TVClient: opts.TVClient, proxy: opts.Proxy}, nil
}

// ForToken derives a same-server Client for a different (user-scoped)
// token, sharing the transport and connection pool. Plex records
// stream-selection writes against the requesting token's user, so
// per-user writes must go through a per-user client.
func (c *Client) ForToken(token masked.Secret) *Client {
	return &Client{Client: c.Client.ForToken(token), TVClient: c.TVClient, proxy: c.proxy}
}

// caOptions loads the CA-pinning option set for caCertPath. The bounded
// read stays in the app so plexapi stays I/O-free. httpclient.ReadCAFile's
// error names PLEX_CA_CERT_PATH and a reason but never the path, which a
// miswired Compose entry can fill with the token.
func caOptions(caCertPath string) ([]plexapi.Option, error) {
	if caCertPath == "" {
		return nil, nil
	}
	pemBytes, err := httpclient.ReadCAFile("PLEX_CA_CERT_PATH", caCertPath)
	if err != nil {
		return nil, err
	}
	return []plexapi.Option{plexapi.WithCACertPEM(pemBytes)}, nil
}
