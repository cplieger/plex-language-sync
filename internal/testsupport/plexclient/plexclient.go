// Package plexclient builds real *plex.Client values pointed at a local
// test server, so internal/plex does not need to export a test-only
// constructor.
package plexclient

import (
	"cmp"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"time"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/outbound/httpclient"
	"github.com/cplieger/plex-language-sync/internal/plex"
	"github.com/cplieger/plexapi/v4"
)

// Options carries the two HTTP clients NewFromHTTP can override. Named
// fields prevent a transposition that would silently aim the server
// client at plex.tv and vice versa.
type Options struct {
	// HTTP is the client for the Plex server itself. Nil gets a plain one.
	HTTP *http.Client
	// TV is the client for plex.tv (shared-server) lookups. Nil gets a
	// plain one.
	TV *http.Client
}

// NewFromHTTP builds a Client aimed at an httptest.Server. It tries each
// request once, so a scripted failure costs a test no wait.
//
// Panics instead of returning an error: baseURL is already parsed, so
// failure here means a fixture bug, not a runtime condition.
func NewFromHTTP(baseURL *url.URL, token masked.Secret, opts Options) *plex.Client {
	api, err := plexapi.New(baseURL.String(), token, cmp.Or(opts.HTTP, http.DefaultClient), httpclient.WithMaxAttempts(1))
	if err != nil {
		panic(fmt.Sprintf("plexclient.NewFromHTTP: %v", err))
	}
	return &plex.Client{Client: api, TVClient: cmp.Or(opts.TV, http.DefaultClient)}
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
