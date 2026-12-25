package plex

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/plex-language-sync/internal/progress"
)

// Each attempt of a request through NewClient's transport, retries included,
// beats the loop its context carries, so a handler retrying a slow Plex keeps
// that loop turning.
func TestClient_EachAttemptBeatsTheCarriedLoop(t *testing.T) {
	t.Parallel()
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	client, err := NewClient(Options{ServerURL: srv.URL, Token: masked.NewSecret("test-token")})
	if err != nil {
		t.Fatal(err)
	}
	var beats atomic.Int32
	ctx := progress.With(t.Context(), func() { beats.Add(1) })

	if _, err := client.Episode(ctx, "1"); err == nil {
		t.Fatal("Episode = nil error, want the 404")
	}
	if got, want := beats.Load(), attempts.Load(); want != 2 || got != want {
		t.Errorf("beats = %d over %d attempts, want one per attempt over 2", got, want)
	}
}
