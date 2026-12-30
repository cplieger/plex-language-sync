package notify

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/core/slogx/capture"
)

// fakeLoop is a health loop whose C the test drives and which counts beats.
type fakeLoop struct {
	c     chan time.Time
	mu    sync.Mutex
	beats int
}

func newFakeLoop() *fakeLoop { return &fakeLoop{c: make(chan time.Time)} }

func (f *fakeLoop) Beat() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.beats++
}

func (f *fakeLoop) C() <-chan time.Time { return f.c }

func (f *fakeLoop) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.beats
}

// tickingLoop is a fakeLoop whose C ticks every interval until ctx ends.
func tickingLoop(ctx context.Context, interval time.Duration) *fakeLoop {
	f := newFakeLoop()
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				select {
				case f.c <- now:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return f
}

// A wait beats after every tick of C and once its time has passed, so a
// backoff of any length keeps the loop turning.
func TestWait_BeatsOnEveryWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		lp := tickingLoop(ctx, time.Minute)
		if !Wait(ctx, lp, 10*time.Minute+30*time.Second) {
			t.Fatal("Wait = false with ctx live, want true")
		}
		if got := lp.count(); got != 11 {
			t.Errorf("beats over a 10m30s wait on a 1m C = %d, want 11 (ten ticks and the end)", got)
		}
	})
}

func TestWait_ReturnsFalseOnceCtxEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, cancel)
		lp := newFakeLoop()
		if Wait(ctx, lp, time.Hour) {
			t.Error("Wait = true after ctx ended, want false")
		}
		if got := lp.count(); got != 0 {
			t.Errorf("beats of a wait ctx ended = %d, want 0", got)
		}
	})
}

// An unreachable Plex keeps the loop beating through every failed dial and
// every backoff.
func TestListen_UnreachablePlexKeepsTheLoopBeating(t *testing.T) {
	t.Parallel()
	base, _ := url.Parse("http://127.0.0.1:1/")
	lp := newFakeLoop()
	cfg := Config{MinBackoff: time.Millisecond, MaxBackoff: time.Millisecond, Loop: lp}
	l := NewListener(&fakePlexClient{base: base, token: masked.NewSecret("t")}, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	drops := 0
	l.Listen(ctx, &fakeHandler{onConnection: func(connected bool) {
		if !connected {
			if drops++; drops == 3 {
				cancel()
			}
		}
	}})

	// One as Listen starts, then one after each failed dial and each backoff.
	if got := lp.count(); got < 1+3+2 {
		t.Errorf("beats over 3 failed dials = %d, want at least 6", got)
	}
}

// A refused token goes out ever less, and the ERROR lines still come often enough for
// the alert that counts 3 in 15 minutes.
func TestListen_RefusedTokenWaitsLonger(t *testing.T) {
	logs := capture.Default(t)
	synctest.Test(t, func(t *testing.T) {
		var tries []time.Time
		refuse := &http.Transport{DisableKeepAlives: true, DialContext: func(context.Context, string, string) (net.Conn, error) {
			tries = append(tries, time.Now())
			client, plex := net.Pipe()
			go func() {
				defer plex.Close()
				if _, err := http.ReadRequest(bufio.NewReader(plex)); err == nil {
					_, _ = io.WriteString(plex, "HTTP/1.1 401 Unauthorized\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
				}
			}()
			return client, nil
		}}
		base, _ := url.Parse("http://plex.example:32400/")
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Hour)
		defer cancel()
		cfg := DefaultConfig()
		cfg.Loop = tickingLoop(ctx, time.Minute)
		l := NewListener(&fakePlexClient{base: base, token: masked.NewSecret("made-up"), transport: refuse}, cfg)
		l.Listen(ctx, &fakeHandler{})

		// Each wait is between half and the whole of its backoff.
		if n := len(tries); n < 40 || n > 85 {
			t.Errorf("a refused token went out %d times in 3 hours, want about 55", n)
		}
		if gap := tries[len(tries)-1].Sub(tries[len(tries)-2]); gap < 2*time.Minute || gap > refusedBackoff {
			t.Errorf("the last wait was %v, want minutes and at most %v", gap, refusedBackoff)
		}
	})
	if got := logs.CountLevel(slog.LevelWarn, "websocket disconnected, reconnecting"); got != persistentReconnectThreshold {
		t.Errorf("%d WARN lines before the first ERROR, want %d", got, persistentReconnectThreshold)
	}
	// The longest wait gives 3 tries in 15 minutes at least, and each has two ERROR lines.
	if got := logs.CountLevel(slog.LevelError, "websocket disconnected, reconnecting") + logs.CountLevel(slog.LevelError, "websocket reconnecting persistently"); got < 6*12 {
		t.Errorf("%d ERROR lines in 3 hours, want at least 6 in each 15 minutes", got)
	}
}

// While connected, each tick of C pings Plex and each pong beats, so a quiet
// connection keeps the loop turning.
func TestListen_QuietConnectionBeatsOnEachPong(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			t.Errorf("server accept: %v", err)
			return
		}
		// A server answers pings while it reads.
		_, _, _ = c.Read(r.Context())
	}))
	defer srv.Close()

	base, _ := url.Parse(srv.URL)
	lp := newFakeLoop()
	cfg := DefaultConfig()
	cfg.Loop = lp
	l := NewListener(&fakePlexClient{base: base, token: masked.NewSecret("t"), client: srv.Client()}, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	connected := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.Listen(ctx, &fakeHandler{onConnection: func(up bool) {
			if up {
				close(connected)
			}
		}})
	}()
	<-connected
	before := lp.count()
	for range 3 {
		lp.c <- time.Now()
	}
	for deadline := time.Now().Add(3 * time.Second); lp.count() < before+3; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("beats after 3 ticks on a quiet connection = %d, want %d", lp.count()-before, 3)
		}
	}
	cancel()
	<-done
}

// A peer that stops answering pings while the reader waits on it is gone: the
// keepalive drops the connection, and the drop reads as a read error.
func TestConnectAndListen_UnansweredPingDropsTheConnection(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			t.Errorf("server accept: %v", err)
			return
		}
		// Never reads, so never answers a ping.
		<-r.Context().Done()
	}))
	defer srv.Close()

	base, _ := url.Parse(srv.URL)
	lp := newFakeLoop()
	cfg := DefaultConfig()
	cfg.Loop, cfg.PongTimeout = lp, 50*time.Millisecond
	l := NewListener(&fakePlexClient{base: base, token: masked.NewSecret("t"), client: srv.Client()}, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	go func() {
		// Every tick until the keepalive returns; the reader sits in Read.
		for ctx.Err() == nil {
			select {
			case lp.c <- time.Now():
			case <-ctx.Done():
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()

	connected, _, err := l.connectAndListen(ctx, &fakeHandler{}, time.Time{})
	if !connected {
		t.Fatalf("connected = false, want true")
	}
	if ctx.Err() != nil {
		t.Fatalf("the connection was not dropped before the test deadline")
	}
	if !errors.Is(err, errNoPong) || classifyError(err) != reasonReadError {
		t.Errorf("drop error = %v (reason %q), want errNoPong classified %q", err, classifyError(err), reasonReadError)
	}
}

// A ping sent while a handler runs goes unanswered, since only a Read reads a
// pong; that is no fault, and the connection stays up.
func TestConnectAndListen_PingDuringAHandlerKeepsTheConnection(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			t.Errorf("server accept: %v", err)
			return
		}
		go func() { _, _, _ = c.Read(r.Context()) }()
		msg := []byte(`{"NotificationContainer":{"type":"playing",` +
			`"PlaySessionStateNotification":[{"ratingKey":"42","state":"playing"}]}}`)
		for range 2 {
			if err := c.Write(r.Context(), websocket.MessageText, msg); err != nil {
				t.Errorf("server write: %v", err)
				return
			}
			<-release
		}
		c.Close(websocket.StatusNormalClosure, "")
	}))
	defer srv.Close()

	base, _ := url.Parse(srv.URL)
	lp := newFakeLoop()
	cfg := DefaultConfig()
	cfg.Loop, cfg.PongTimeout = lp, 50*time.Millisecond
	l := NewListener(&fakePlexClient{base: base, token: masked.NewSecret("t"), client: srv.Client()}, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	plays := 0
	h := &fakeHandler{onPlay: func(context.Context) {
		plays++
		if plays == 1 {
			// Hold the reader in the handler past the pong timeout.
			lp.c <- time.Now()
			time.Sleep(4 * cfg.PongTimeout)
		}
		release <- struct{}{}
	}}

	_, _, err := l.connectAndListen(ctx, h, time.Time{})
	if plays != 2 {
		t.Errorf("plays handled = %d, want 2: the connection dropped after a ping during the first", plays)
	}
	if errors.Is(err, errNoPong) || classifyError(err) != reasonServerClose {
		t.Errorf("drop error = %v (reason %q), want the server's close", err, classifyError(err))
	}
}

// playServer serves the notification socket: one playing notification, then,
// once release delivers, a normal close. Other paths answer 200.
func playServer(t *testing.T, release <-chan struct{}) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/:/websockets/notifications" {
			return
		}
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			t.Errorf("server accept: %v", err)
			return
		}
		go func() { _, _, _ = c.Read(r.Context()) }()
		msg := []byte(`{"NotificationContainer":{"type":"playing",` +
			`"PlaySessionStateNotification":[{"ratingKey":"42","state":"playing"}]}}`)
		if err := c.Write(r.Context(), websocket.MessageText, msg); err != nil {
			t.Errorf("server write: %v", err)
			return
		}
		<-release
		c.Close(websocket.StatusNormalClosure, "")
	}))
}

// A handler that stops turning is never beaten for: the keepalive's pings go
// unanswered while it runs, so the loop goes stale.
func TestConnectAndListen_WedgedHandlerIsNotBeaten(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	srv := playServer(t, release)
	defer srv.Close()
	base, _ := url.Parse(srv.URL)
	lp := newFakeLoop()
	cfg := DefaultConfig()
	cfg.Loop, cfg.PongTimeout = lp, 50*time.Millisecond
	l := NewListener(&fakePlexClient{base: base, token: masked.NewSecret("t"), client: srv.Client()}, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	h := &fakeHandler{onPlay: func(context.Context) {
		before := lp.count()
		for range 3 {
			lp.c <- time.Now()
		}
		// Past the last ping's pong timeout.
		time.Sleep(4 * cfg.PongTimeout)
		if got := lp.count() - before; got != 0 {
			t.Errorf("beats while the handler is wedged = %d, want 0", got)
		}
		close(release)
	}}

	if _, _, err := l.connectAndListen(ctx, h, time.Time{}); classifyError(err) != reasonServerClose {
		t.Errorf("drop error = %v (reason %q), want the server's close", err, classifyError(err))
	}
}

// Each HTTP request a handler makes with its context beats the loop, so a
// handler that keeps reaching Plex keeps the listener healthy.
func TestConnectAndListen_HandlerRequestsBeatTheLoop(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	srv := playServer(t, release)
	defer srv.Close()
	base, _ := url.Parse(srv.URL)
	lp := newFakeLoop()
	cfg := DefaultConfig()
	cfg.Loop = lp
	l := NewListener(&fakePlexClient{base: base, token: masked.NewSecret("t"), client: srv.Client()}, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	h := &fakeHandler{onPlay: func(ctx context.Context) {
		defer close(release)
		before := lp.count()
		for range 2 {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/library", http.NoBody)
			if err != nil {
				t.Errorf("request: %v", err)
				return
			}
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Errorf("handler request: %v", err)
				return
			}
			resp.Body.Close()
		}
		if got := lp.count() - before; got != 2 {
			t.Errorf("beats over two handler requests = %d, want 2", got)
		}
	}}

	_, _, _ = l.connectAndListen(ctx, h, time.Time{})
	if len(h.plays) != 1 {
		t.Errorf("plays handled = %d, want 1", len(h.plays))
	}
}

// A ping that fails because the connection closed is no missing pong: the
// keepalive leaves the drop to the reader, which reports the real cause.
func TestKeepalive_ClosedConnectionIsNoDrop(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true}); err != nil {
			t.Errorf("server accept: %v", err)
			return
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, "ws"+srv.URL[len("http"):], nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if resp.Body != nil {
		resp.Body.Close()
	}
	_ = conn.CloseNow()

	var k keepalive
	k.reading.Store(time.Now().Add(-time.Second).UnixNano())
	lp := newFakeLoop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		k.run(ctx, conn, lp, 30*time.Second)
	}()
	for i := range 2 {
		select {
		case lp.c <- time.Now():
		case <-done:
			t.Fatalf("keepalive returned after ping %d on a closed connection, want it to wait for the next tick", i)
		}
	}
	cancel()
	<-done
	if k.dropped.Load() {
		t.Errorf("dropped = true after a ping on a closed connection, want false")
	}
}
