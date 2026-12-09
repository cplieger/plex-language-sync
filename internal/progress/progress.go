// Package progress carries a loop's beat through a context, so the work a
// loop hands that context to keeps the loop beating while the work turns.
package progress

import (
	"context"
	"net/http/httptrace"
	"sync"
	"time"
)

// Interval is how often During beats, shorter than any lease a carried beat
// feeds.
const Interval = time.Minute

type beatKey struct{}

// With returns ctx carrying beat. Each HTTP request attempt made with ctx, or
// a context derived from it, calls beat as the transport asks for a connection
// (httptrace.ClientTrace.GetConn), and During calls it while a wait lasts.
func With(ctx context.Context, beat func()) context.Context {
	ctx = context.WithValue(ctx, beatKey{}, beat)
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GetConn: func(string) { beat() }})
}

// During calls the beat ctx carries every Interval until stop is called, for
// a wait that cannot select; with none, it does nothing. stop waits for the
// last beat to return.
func During(ctx context.Context) (stop func()) {
	beat, _ := ctx.Value(beatKey{}).(func())
	if beat == nil {
		return func() {}
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		t := time.NewTicker(Interval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				beat()
			}
		}
	})
	return func() {
		close(done)
		wg.Wait()
	}
}
