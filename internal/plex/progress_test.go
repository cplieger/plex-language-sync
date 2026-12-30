package plex

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/plex-language-sync/internal/progress"
	"github.com/cplieger/plexapi/v4/plextest"
)

// Each attempt of a request through NewClient's transport, retries included,
// beats the loop its context carries, so a handler retrying a slow Plex keeps
// that loop turning.
func TestClient_EachAttemptBeatsTheCarriedLoop(t *testing.T) {
	t.Parallel()
	s := plextest.New(t)
	s.Queue("GET /library/metadata/1", plextest.Answer{Status: http.StatusServiceUnavailable}, plextest.Answer{Status: http.StatusNotFound})
	client, err := NewClient(Options{ServerURL: s.URL(), Token: masked.NewSecret(plextest.Token)})
	if err != nil {
		t.Fatal(err)
	}
	var beats atomic.Int32
	ctx := progress.With(t.Context(), func() { beats.Add(1) })

	if _, err := client.Episode(ctx, "1"); err == nil {
		t.Fatal("Episode = nil error, want the 404")
	}
	if got, want := int(beats.Load()), len(s.Requests()); want != 2 || got != want {
		t.Errorf("beats = %d over %d attempts, want one per attempt over 2", got, want)
	}
}
