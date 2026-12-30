// Package plexclient builds real *plex.Client values pointed at a local
// test server, so internal/plex does not need to export a test-only
// constructor.
package plexclient

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"time"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/plex-language-sync/internal/plex"
	"github.com/cplieger/plexapi/v4"
)

// Options carries the two HTTP clients NewFromHTTP can override. Named
// fields prevent a transposition that would silently aim the server
// client at plex.tv and vice versa.
type Options struct {
	// HTTP is the client for the Plex server itself. Nil gets the
	// library's default hardened transport.
	HTTP *http.Client
	// TV overrides the client for plex.tv (shared-server) lookups.
	TV *http.Client
}

// NewFromHTTP builds a Client aimed at an httptest.Server. The zero
// Options gets the library's hardened defaults for both clients.
//
// Panics instead of returning an error: baseURL is already parsed, so
// failure here means a fixture bug, not a runtime condition.
func NewFromHTTP(baseURL *url.URL, token masked.Secret, opts Options) *plex.Client {
	var apiOpts []plexapi.Option
	if opts.HTTP != nil {
		apiOpts = append(apiOpts, plexapi.WithHTTPClient(opts.HTTP))
	}
	api, err := plexapi.New(baseURL.String(), token, apiOpts...)
	if err != nil {
		panic(fmt.Sprintf("plexclient.NewFromHTTP: %v", err))
	}
	return &plex.Client{Client: api, TVClient: opts.TV}
}

// TVClient is an Options.TV client that sends every plex.tv request to srv.
// It holds no global state, so tests using it may run in parallel.
func TVClient(srv *httptest.Server) *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			req.URL.Scheme = "http"
			req.URL.Host = srv.Listener.Addr().String()
			return http.DefaultTransport.RoundTrip(req)
		}),
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
