package plex

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/cplieger/go/core/masked"
)

// recordingProxy is a proxy that refuses every request after noting the
// host it was asked for, so a test sees where a client sent through it.
type recordingProxy struct {
	hosts map[string]bool
	mu    sync.Mutex
}

func (p *recordingProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.hosts[r.Method+" "+r.Host] = true
	p.mu.Unlock()
	w.WriteHeader(http.StatusForbidden)
}

func (p *recordingProxy) saw(key string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hosts[key]
}

// Options.Proxy reaches the Plex server client, its base transport (the
// WebSocket dial's) and the plex.tv client, with plex.tv tunnelled through
// CONNECT.
func TestNewClient_ProxyReachesEveryClient(t *testing.T) {
	t.Parallel()
	rec := &recordingProxy{hosts: map[string]bool{}}
	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)
	proxyURL, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	c, err := NewClient(Options{
		ServerURL: "http://plex.example:32400",
		Token:     masked.NewSecret("t"),
		Proxy:     http.ProxyURL(proxyURL),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if _, err := c.Sections(t.Context()); err == nil {
		t.Error("Sections through a refusing proxy succeeded")
	}
	if !rec.saw("GET plex.example:32400") {
		t.Errorf("proxy saw %v, want the server request", rec.hosts)
	}

	user, err := c.ForToken(masked.NewSecret("u"))
	if err != nil {
		t.Fatalf("ForToken: %v", err)
	}
	if _, err := user.SharedUserTokens(t.Context(), "id"); err == nil {
		t.Error("SharedUserTokens through a refusing proxy succeeded")
	}
	if !rec.saw("CONNECT plex.tv:443") {
		t.Errorf("proxy saw %v, want the plex.tv tunnel", rec.hosts)
	}

	tr := c.BaseTransport()
	if tr == nil || tr.Proxy == nil {
		t.Fatal("BaseTransport carries no proxy, so the WebSocket dial would go direct")
	}
}
