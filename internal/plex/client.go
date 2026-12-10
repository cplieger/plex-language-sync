// Package plex adapts the shared github.com/cplieger/plexapi/v4 client
// for plex-language-sync. Transport hardening (redirects, CA pinning,
// retry, bounded reads) is the library's; this package owns construction
// shapes, decode types (internal/streams), and the app-facing method
// vocabulary.
package plex

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"syscall"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/masked"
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
	// request direct. The app builds it once from HTTP_PROXY, HTTPS_PROXY
	// and NO_PROXY.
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

// errInvalidServerURL replaces plexapi.New's address errors so the operator
// sees which setting to fix: the library's errors do not name PLEX_URL.
var errInvalidServerURL = errors.New("invalid PLEX_URL: plexapi rejected the address")

// NewClient validates opts.ServerURL and returns a Client. A refused address
// returns errInvalidServerURL, which never carries the address.
func NewClient(opts Options) (*Client, error) {
	apiOpts, err := caOptions(opts.CACertPath)
	if err != nil {
		return nil, err
	}
	apiOpts = append(apiOpts, plexapi.WithProxy(opts.Proxy))
	api, err := plexapi.New(opts.ServerURL, opts.Token, apiOpts...)
	if err != nil {
		// plexapi has no sentinel for an address refusal; the pinned CA's
		// no-certificates error is its only other reachable failure and
		// carries no address, so it passes through.
		if errors.Is(err, httpclient.ErrNoCertsInPEM) {
			return nil, err
		}
		return nil, errInvalidServerURL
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

// maxCACertSize caps the PLEX_CA_CERT_PATH read; a CA bundle is a few KB.
const maxCACertSize = 1 << 20

// caOptions loads the CA-pinning option set for caCertPath. The bounded
// read stays here so the library stays I/O-free. A read failure names
// PLEX_CA_CERT_PATH and a reason but never the path, which a miswired
// Compose entry can fill with the token.
func caOptions(caCertPath string) ([]plexapi.Option, error) {
	if caCertPath == "" {
		return nil, nil
	}
	pemBytes, err := filesafe.ReadBounded(context.Background(), caCertPath, maxCACertSize)
	if err != nil {
		return nil, fmt.Errorf("cannot read PLEX_CA_CERT_PATH: %s", caReadReason(err))
	}
	return []plexapi.Option{plexapi.WithCACertPEM(pemBytes)}, nil
}

// caReadReason is a path-free reason for a filesafe.ReadBounded failure:
// fs.PathError and filesafe's own errors quote the path in their text, so
// only the errno or a fixed phrase is kept.
func caReadReason(err error) string {
	var errno syscall.Errno
	switch {
	case errors.Is(err, filesafe.ErrUnsafePath):
		return "the path must be an absolute path inside the container"
	case errors.Is(err, filesafe.ErrFileTooLarge):
		return fmt.Sprintf("the file is larger than %d MB", maxCACertSize>>20)
	case errors.Is(err, filesafe.ErrNotRegular):
		return "not a regular file"
	case errors.As(err, &errno):
		return errno.Error()
	default:
		return "the file could not be read"
	}
}
