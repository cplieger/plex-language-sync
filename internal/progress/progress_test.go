package progress

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Each request attempt made with the context, or one derived from it, is a
// beat; a request made without it is none.
func TestWith_EachRequestBeats(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	var beats atomic.Int32
	ctx := With(t.Context(), func() { beats.Add(1) })
	derived, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	for _, c := range []context.Context{ctx, derived, t.Context()} {
		req, err := http.NewRequestWithContext(c, http.MethodGet, srv.URL, http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if got := beats.Load(); got != 2 {
		t.Errorf("beats after two requests with the context and one without = %d, want 2", got)
	}
}

// During beats once per Interval while the wait lasts, and never after stop.
func TestDuring_BeatsUntilStopped(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var beats atomic.Int32
		ctx := With(t.Context(), func() { beats.Add(1) })
		stop := During(ctx)
		time.Sleep(3*Interval + Interval/2)
		stop()
		if got := beats.Load(); got != 3 {
			t.Errorf("beats over 3.5 intervals = %d, want 3", got)
		}
		time.Sleep(3 * Interval)
		if got := beats.Load(); got != 3 {
			t.Errorf("beats after stop = %d, want 3", got)
		}
	})
}

// A context with no beat makes During a no-op.
func TestDuring_WithoutABeatDoesNothing(t *testing.T) {
	t.Parallel()
	During(t.Context())()
}
