package notify

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/plex-language-sync/internal/plex"
	"pgregory.net/rapid"
)

// fakeHandler records the events delivered by dispatch / Listen so
// tests can assert on the observed sequence without standing up a
// full WebSocket server.
type fakeHandler struct {
	onConnection func(connected bool)
	onPlay       func(ctx context.Context)
	plays        []PlayEvent
	timelines    [][]TimelineEntry
	connections  []bool
	mu           sync.Mutex
}

func (f *fakeHandler) OnConnection(_ context.Context, connected bool) {
	f.mu.Lock()
	f.connections = append(f.connections, connected)
	f.mu.Unlock()
	if f.onConnection != nil {
		f.onConnection(connected)
	}
}

func (f *fakeHandler) OnPlay(ctx context.Context, ev PlayEvent) {
	f.mu.Lock()
	f.plays = append(f.plays, ev)
	f.mu.Unlock()
	if f.onPlay != nil {
		f.onPlay(ctx)
	}
}

func (f *fakeHandler) OnTimeline(_ context.Context, entries []TimelineEntry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.timelines = append(f.timelines, entries)
}

// TestDispatch_Playing verifies a "playing" NotificationContainer
// fans each PlaySessionStateNotification entry out to OnPlay.
func TestDispatch_Playing(t *testing.T) {
	t.Parallel()
	var notif notification
	notif.NotificationContainer.Type = "playing"
	notif.NotificationContainer.PlaySessionStateNotification = []PlayEvent{
		{RatingKey: "1", State: "playing"},
		{RatingKey: "2", State: "paused"},
	}

	h := &fakeHandler{}
	dispatch(t.Context(), h, &notif)

	if len(h.plays) != 2 {
		t.Fatalf("dispatch delivered %d plays, want 2", len(h.plays))
	}
	if h.plays[0].RatingKey != "1" || h.plays[1].RatingKey != "2" {
		t.Errorf("play order mismatch: got %+v", h.plays)
	}
	if len(h.timelines) != 0 {
		t.Errorf("dispatch delivered %d timelines, want 0", len(h.timelines))
	}
}

// TestDispatch_Timeline verifies a "timeline" NotificationContainer
// delivers the full TimelineEntry slice in one OnTimeline call.
func TestDispatch_Timeline(t *testing.T) {
	t.Parallel()
	var notif notification
	notif.NotificationContainer.Type = "timeline"
	notif.NotificationContainer.TimelineEntry = []TimelineEntry{
		{ItemID: "a", Type: plex.MetadataTypeEpisode, MetadataState: stateCreated},
		{ItemID: "b", Type: plex.MetadataTypeEpisode, MetadataState: stateUpdated},
	}

	h := &fakeHandler{}
	dispatch(t.Context(), h, &notif)

	if len(h.timelines) != 1 {
		t.Fatalf("dispatch delivered %d timelines, want 1", len(h.timelines))
	}
	if len(h.timelines[0]) != 2 {
		t.Errorf("timeline slice len = %d, want 2", len(h.timelines[0]))
	}
	if len(h.plays) != 0 {
		t.Errorf("dispatch delivered %d plays, want 0", len(h.plays))
	}
}

// TestDispatch_UnknownTypeIgnored proves NotificationContainer.Type
// values outside {"playing","timeline"} are silently dropped so an
// upstream schema evolution does not spam the Handler.
func TestDispatch_UnknownTypeIgnored(t *testing.T) {
	t.Parallel()
	var notif notification
	notif.NotificationContainer.Type = "activity"

	h := &fakeHandler{}
	dispatch(t.Context(), h, &notif)

	if len(h.plays)+len(h.timelines) != 0 {
		t.Errorf("unknown type produced %d plays + %d timelines, want 0 total",
			len(h.plays), len(h.timelines))
	}
}

// TestNotificationRoundTripJSON pins the wire-format JSON tags: a
// notification marshals to the Plex field names Plex sends, and
// unmarshal of a realistic Plex payload populates the expected fields.
// The payload deliberately carries fields the structs do NOT declare
// (sessionKey, viewOffset) — real Plex sends them, and the non-strict
// decoder must ignore them rather than fail.
func TestNotificationRoundTripJSON(t *testing.T) {
	t.Parallel()
	payload := []byte(`{
        "NotificationContainer": {
            "type": "playing",
            "PlaySessionStateNotification": [
                {"sessionKey": "7", "ratingKey": "42", "state": "playing", "viewOffset": 100}
            ],
            "TimelineEntry": [
                {"itemID": "99", "type": 4, "metadataState": "created"}
            ]
        }
    }`)

	var n notification
	if err := json.Unmarshal(payload, &n); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if n.NotificationContainer.Type != "playing" {
		t.Errorf("type = %q, want 'playing'", n.NotificationContainer.Type)
	}
	if len(n.NotificationContainer.PlaySessionStateNotification) != 1 {
		t.Fatalf("plays len = %d, want 1", len(n.NotificationContainer.PlaySessionStateNotification))
	}
	ev := n.NotificationContainer.PlaySessionStateNotification[0]
	if ev.RatingKey != "42" || ev.State != "playing" {
		t.Errorf("play event round-trip = %+v", ev)
	}
	if len(n.NotificationContainer.TimelineEntry) != 1 {
		t.Fatalf("timelines len = %d, want 1", len(n.NotificationContainer.TimelineEntry))
	}
	if n.NotificationContainer.TimelineEntry[0].ItemID != "99" {
		t.Errorf("timeline itemID = %q, want '99'", n.NotificationContainer.TimelineEntry[0].ItemID)
	}
}

// fakePlexClient is a minimal PlexClient for Listener tests; the dial tests
// point it at an httptest server.
type fakePlexClient struct {
	base   *url.URL
	client *http.Client
	// transport is what BaseTransport gives, for a test over a stand-in clock.
	transport *http.Transport
	token     masked.Secret
}

func (f *fakePlexClient) BaseURL() *url.URL    { return f.base }
func (f *fakePlexClient) Token() masked.Secret { return f.token }

// RedirectPolicy mirrors the production accessor: the policy off the
// fake's own client when one was supplied, nil otherwise (net/http's
// default follow behavior — what an unset CheckRedirect meant before).
func (f *fakePlexClient) RedirectPolicy() func(*http.Request, []*http.Request) error {
	if f.client != nil {
		return f.client.CheckRedirect
	}
	return nil
}

// BaseTransport returns nil unless a test sets one: the fake owns its http.Client
// (like any WithHTTPClient-built plexapi client), so dialClient exercises its
// direct httpclient.Transport fallback path.
func (f *fakePlexClient) BaseTransport() *http.Transport { return f.transport }

// TestNewListener_UsesProvidedConfig confirms the Config shrinkage
// tests can pass without mutating globals, and that a Config naming no
// loops gets receivers a beat cannot panic on.
func TestNewListener_UsesProvidedConfig(t *testing.T) {
	t.Parallel()
	base, _ := url.Parse("http://plex.example:32400")
	cfg := Config{
		MinBackoff:      10 * time.Millisecond,
		MaxBackoff:      50 * time.Millisecond,
		StableThreshold: 20 * time.Millisecond,
	}
	l := NewListener(&fakePlexClient{base: base, token: masked.NewSecret("t")}, cfg)
	if l == nil {
		t.Fatal("NewListener returned nil")
	}
	want := cfg
	want.Loop = noLoop{}
	if l.cfg != want {
		t.Errorf("listener cfg = %+v, want %+v", l.cfg, want)
	}
}

// TestListen_ReturnsOnCancelledContext exercises the outer loop exit
// path without needing a real websocket server: a nil-pointer dial
// target returns an error, the loop sleeps for MinBackoff, and the
// context cancellation terminates the loop.
func TestListen_ReturnsOnCancelledContext(t *testing.T) {
	t.Parallel()
	base, _ := url.Parse("http://127.0.0.1:1/")
	cfg := Config{
		MinBackoff:      5 * time.Millisecond,
		MaxBackoff:      10 * time.Millisecond,
		StableThreshold: 1 * time.Millisecond,
	}
	l := NewListener(&fakePlexClient{base: base, token: masked.NewSecret("t")}, cfg)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	done := make(chan struct{})
	go func() {
		l.Listen(ctx, &fakeHandler{})
		close(done)
	}()

	select {
	case <-done:
		// pass
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Listen did not return within 500ms of context cancellation")
	}
}

func TestTimelineActionAlwaysReturnsValidAction(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		entry := TimelineEntry{
			MetadataState: rapid.StringMatching(`[a-z]{0,10}`).Draw(t, "metaState"),
			MediaState:    rapid.StringMatching(`[a-z]{0,10}`).Draw(t, "mediaState"),
		}
		got := TimelineAction(&entry)
		if got != "scan_new" && got != "scan_updated" {
			t.Errorf("TimelineAction(%+v) = %q, want 'scan_new' or 'scan_updated'", entry, got)
		}
	})
}

// TestConnectAndListen_SlowDialNotStable measures stability from handshake
// success, not from before the dial: a slow dial followed by a short uptime
// must not read as stable, which would reset the backoff and zero the
// persistent-reconnect counter. The server stalls the Accept, then closes at
// once. StableThreshold sits between the dial delay and the uptime, so only a
// clock started at the dial would call the connection stable.
func TestConnectAndListen_SlowDialNotStable(t *testing.T) {
	t.Parallel()

	const dialDelay = 150 * time.Millisecond

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Simulate a slow handshake: stall before completing the upgrade.
		time.Sleep(dialDelay)
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			t.Errorf("server accept: %v", err)
			return
		}
		// Short real uptime: close cleanly right after the handshake so
		// the client's first Read returns promptly.
		c.Close(websocket.StatusNormalClosure, "")
	}))
	defer srv.Close()

	base, _ := url.Parse(srv.URL)
	cfg := DefaultConfig()
	// Threshold between the dial delay and the (near-zero) post-handshake
	// uptime: the fixed code measures from handshake and stays under it;
	// the buggy code measured from dial start and would exceed it.
	cfg.StableThreshold = dialDelay / 2
	l := NewListener(&fakePlexClient{base: base, token: masked.NewSecret("t"), client: srv.Client()}, cfg)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	connected, handshakeAt, err := l.connectAndListen(ctx, &fakeHandler{}, time.Time{})

	if !connected {
		t.Fatalf("connected = false, want true (handshake should succeed)")
	}
	if handshakeAt.IsZero() {
		t.Fatalf("handshakeAt is zero, want the post-handshake instant")
	}
	if err == nil {
		t.Errorf("expected a disconnect error from the server close, got nil")
	}

	// Reproduce the production stability decision exactly (listener.go
	// Listen): stable iff connected AND the time held open since the
	// handshake exceeds StableThreshold. A slow dial must NOT make this
	// true.
	stable := connected && time.Since(handshakeAt) > cfg.StableThreshold
	if stable {
		t.Errorf("connection classified stable after a slow dial + short uptime; "+
			"stability must be measured from handshake success, not dial start "+
			"(time-since-handshake=%v, StableThreshold=%v)",
			time.Since(handshakeAt), cfg.StableThreshold)
	}

	// Belt-and-suspenders: the handshake instant must be recent (it was
	// stamped after the slow Accept), not back at the dial start. Allow
	// generous slack for the immediate close + CI scheduling, but it must
	// be well under the dial delay that the old code would have counted.
	if sinceHandshake := time.Since(handshakeAt); sinceHandshake >= dialDelay {
		t.Errorf("time since handshake = %v, want < dialDelay %v "+
			"(handshakeAt appears stamped before the dial completed)",
			sinceHandshake, dialDelay)
	}
}

// TestWrapReadError pins the producer side of the disconnect-classification
// contract. classify_test.go verifies classifyError given already-wrapped
// sentinels; this verifies wrapReadError PRODUCES the right sentinel from a
// raw conn.Read error, end-to-end through classifyError. Without it, a
// regression that wrapped the wrong sentinel would leave classify_test.go
// green while silently corrupting the logged reason codes. Each case also
// confirms the original cause survives in the error
// chain (the documented double-%w wrap).
func TestWrapReadError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		raw        error
		wantSent   error
		name       string
		wantReason string
	}{
		{websocket.ErrMessageTooBig, errReadLimit, "message too big", reasonReadLimit},
		{websocket.CloseError{Code: websocket.StatusNormalClosure}, errServerClose, "normal closure", reasonServerClose},
		{websocket.CloseError{Code: websocket.StatusGoingAway}, errServerClose, "going away", reasonServerClose},
		{websocket.CloseError{Code: websocket.StatusAbnormalClosure}, errServerClose, "abnormal closure", reasonServerClose},
		{websocket.CloseError{Code: websocket.StatusProtocolError}, errReadError, "non-server-close code", reasonReadError},
		{io.EOF, errServerClose, "plain EOF", reasonServerClose},
		{errors.New("connection reset"), errReadError, "generic transport error", reasonReadError},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := wrapReadError(tc.raw)
			if !errors.Is(got, tc.wantSent) {
				t.Errorf("wrapReadError(%v): errors.Is(_, %v) = false, want true", tc.raw, tc.wantSent)
			}
			if !errors.Is(got, tc.raw) {
				t.Errorf("wrapReadError(%v) dropped the original cause from the error chain", tc.raw)
			}
			if r := classifyError(got); r != tc.wantReason {
				t.Errorf("classifyError(wrapReadError(%v)) = %q, want %q", tc.raw, r, tc.wantReason)
			}
		})
	}
}

// TestLogDisconnect_LevelAndEscalation pins the two level behaviors in
// logDisconnect: server_close disconnects log at INFO while every other
// reason logs at WARN, and an ERROR ("websocket reconnecting persistently")
// is logged on each attempt once consecutive reconnects reach
// persistentReconnectThreshold. Serial (no t.Parallel): logDisconnect logs
// through the process-global slog.Default().
func TestLogDisconnect_LevelAndEscalation(t *testing.T) {
	var buf bytes.Buffer
	capture.SwapDefault(t, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))

	ctx := t.Context()

	// server_close is INFO; no escalation below the threshold.
	buf.Reset()
	logDisconnect(ctx, fmt.Errorf("%w: EOF", errServerClose), time.Second, false, 1)
	if got := buf.String(); !strings.Contains(got, "level=INFO") {
		t.Errorf("server_close disconnect: want level=INFO, got %q", got)
	}
	if strings.Contains(buf.String(), "reconnecting persistently") {
		t.Errorf("escalated below threshold: %q", buf.String())
	}

	// dial_failed is WARN.
	buf.Reset()
	logDisconnect(ctx, fmt.Errorf("%w: refused", errDialFailed), time.Second, false, 1)
	if got := buf.String(); !strings.Contains(got, "level=WARN") {
		t.Errorf("dial_failed disconnect: want level=WARN, got %q", got)
	}

	// At the threshold, a single ERROR escalation fires.
	buf.Reset()
	logDisconnect(ctx, fmt.Errorf("%w: refused", errDialFailed), 30*time.Second, false, persistentReconnectThreshold)
	if n := strings.Count(buf.String(), "reconnecting persistently"); n != 1 {
		t.Errorf("escalation at threshold fired %d times, want 1: %q", n, buf.String())
	}
	if got := buf.String(); !strings.Contains(got, "level=ERROR") {
		t.Errorf("escalation: want level=ERROR, got %q", got)
	}
}

func TestBackoffBounds_Defaults(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		cfg     Config
		wantMin time.Duration
		wantMax time.Duration
	}{
		{"zero both defaults to 1s/30s", Config{}, time.Second, 30 * time.Second},
		{"negative both defaults to 1s/30s", Config{MinBackoff: -1, MaxBackoff: -5 * time.Second}, time.Second, 30 * time.Second},
		{"zero min keeps positive max", Config{MinBackoff: 0, MaxBackoff: 12 * time.Second}, time.Second, 12 * time.Second},
		{"positive min zero max defaults", Config{MinBackoff: 2 * time.Second, MaxBackoff: 0}, 2 * time.Second, 30 * time.Second},
		{"both positive pass through", Config{MinBackoff: 500 * time.Millisecond, MaxBackoff: 45 * time.Second}, 500 * time.Millisecond, 45 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			l := NewListener(&fakePlexClient{}, tt.cfg)
			gotMin, gotMax := l.backoffBounds()
			if gotMin != tt.wantMin {
				t.Errorf("backoffBounds() min = %v, want %v", gotMin, tt.wantMin)
			}
			if gotMax != tt.wantMax {
				t.Errorf("backoffBounds() max = %v, want %v", gotMax, tt.wantMax)
			}
		})
	}
}

// TestConnectAndListen_DispatchesReceivedMessage exercises the live
// read->decode->dispatch happy path of connectAndListen end to end: a
// websocket server writes one real "playing" Notification frame and the
// handler must receive exactly one decoded OnPlay. The isolated
// TestDispatch_* tests and FuzzNotificationUnmarshal call dispatch()
// directly and never reach the in-loop dispatch call inside
// connectAndListen, so nulling that call would leave them green while
// breaking event delivery.
func TestConnectAndListen_DispatchesReceivedMessage(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			t.Errorf("server accept: %v", err)
			return
		}
		msg := []byte(`{"NotificationContainer":{"type":"playing",` +
			`"PlaySessionStateNotification":[{"ratingKey":"42","state":"playing"}]}}`)
		if err := c.Write(r.Context(), websocket.MessageText, msg); err != nil {
			t.Errorf("server write: %v", err)
			return
		}
		c.Close(websocket.StatusNormalClosure, "")
	}))
	defer srv.Close()

	base, _ := url.Parse(srv.URL)
	cfg := DefaultConfig()
	l := NewListener(&fakePlexClient{base: base, token: masked.NewSecret("t"), client: srv.Client()}, cfg)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	h := &fakeHandler{}
	connected, handshakeAt, err := l.connectAndListen(ctx, h, time.Time{})

	if !connected {
		t.Fatalf("connected = false, want true (handshake should succeed)")
	}
	if handshakeAt.IsZero() {
		t.Fatalf("handshakeAt is zero, want the post-handshake instant")
	}
	if err == nil {
		t.Errorf("expected a server-close disconnect error after the message, got nil")
	}
	if len(h.plays) != 1 {
		t.Fatalf("OnPlay fired %d times, want 1 (received message not decoded+dispatched)", len(h.plays))
	}
	if h.plays[0].RatingKey != "42" || h.plays[0].State != "playing" {
		t.Errorf("dispatched play event = %+v, want RatingKey=42 state=playing", h.plays[0])
	}
	if len(h.timelines) != 0 {
		t.Errorf("OnTimeline fired %d times, want 0", len(h.timelines))
	}
}

// The WebSocket handshake keeps the CA pin plex.NewClient was given: the
// server's self-signed certificate is the client's only trust anchor.
func TestConnectAndListen_PinnedCAHandshake(t *testing.T) {
	t.Parallel()

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			t.Errorf("server accept: %v", err)
			return
		}
		c.Close(websocket.StatusNormalClosure, "")
	}))
	srv.StartTLS()
	defer srv.Close()

	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	caPath := filepath.Join(t.TempDir(), "plex-ca.pem")
	if err := os.WriteFile(caPath, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	client, err := plex.NewClient(plex.Options{ServerURL: srv.URL, Token: masked.NewSecret("test-token"), CACertPath: caPath})
	if err != nil {
		t.Fatalf("NewClient with pinned CA: %v", err)
	}

	cfg := DefaultConfig()
	l := NewListener(client, cfg)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	connected, handshakeAt, err := l.connectAndListen(ctx, &fakeHandler{}, time.Time{})
	if !connected {
		t.Fatalf("wss handshake over the pinned CA failed (connected=false, err=%v); "+
			"the dial transport dropped the CA pin", err)
	}
	if handshakeAt.IsZero() {
		t.Error("handshakeAt is zero, want the post-handshake instant")
	}
}

// The WebSocket upgrade goes through the proxy plex.NewClient was given.
func TestConnectAndListen_DialsThroughTheProxy(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var got string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = r.Host + r.URL.Path
		mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}

	client, err := plex.NewClient(plex.Options{
		ServerURL: "http://plex.example:32400",
		Token:     masked.NewSecret("test-token"),
		Proxy:     http.ProxyURL(proxyURL),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	l := NewListener(client, DefaultConfig())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	if connected, _, _ := l.connectAndListen(ctx, &fakeHandler{}, time.Time{}); connected {
		t.Fatal("handshake through a refusing proxy succeeded")
	}
	mu.Lock()
	defer mu.Unlock()
	if want := "plex.example:32400/:/websockets/notifications"; got != want {
		t.Errorf("proxy saw %q, want %q", got, want)
	}
}

// The fallback dial transport reads no proxy from the environment: the app
// passes its proxy through the Plex client or none is used.
func TestDialClient_FallbackIgnoresProxyEnvironment(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://proxy.example:3128")
	t.Setenv("HTTPS_PROXY", "http://proxy.example:3128")
	base, _ := url.Parse("http://plex.example:32400")
	l := NewListener(&fakePlexClient{base: base, token: masked.NewSecret("t")}, DefaultConfig())
	tr, ok := l.dialClient().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("dial transport is %T, want *http.Transport", l.dialClient().Transport)
	}
	if tr.Proxy != nil {
		t.Error("fallback dial transport has a proxy, want direct")
	}
}

// A proxy that closes a CONNECT before it answers fails the request as a
// proxyconnect error.
func TestDialClient_TypesAProxyThatClosesTheConnect(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	connect := make(chan string, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if r, err := http.ReadRequest(bufio.NewReader(c)); err == nil && r.Method == http.MethodConnect {
			connect <- r.Host
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		<-done
	})
	client, err := plex.NewClient(plex.Options{
		ServerURL: "https://plex.example:32400",
		Token:     masked.NewSecret("test-token"),
		Proxy:     http.ProxyURL(&url.URL{Scheme: "http", Host: ln.Addr().String()}),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	l := NewListener(client, DefaultConfig())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://plex.example:32400/", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := l.dialClient().Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("a request through a proxy that closes the CONNECT succeeded")
	}
	select {
	case host := <-connect:
		if host != "plex.example:32400" {
			t.Errorf("CONNECT for %q, want plex.example:32400", host)
		}
	default:
		t.Fatalf("no CONNECT reached the proxy; the request failed with %v", err)
	}
	op, ok := errors.AsType[*net.OpError](err)
	if !ok || op.Op != "proxyconnect" {
		t.Errorf("error = %v, want a proxyconnect *net.OpError", err)
	}
}

// Listen reports the handshake and every drop, so the handler can follow the
// connection state and count the reconnect each drop leads to.
func TestListen_ReportsConnectionState(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			t.Errorf("server accept: %v", err)
			return
		}
		c.Close(websocket.StatusNormalClosure, "")
	}))
	defer srv.Close()

	base, _ := url.Parse(srv.URL)
	cfg := DefaultConfig()
	cfg.MinBackoff, cfg.MaxBackoff = time.Millisecond, time.Millisecond
	l := NewListener(&fakePlexClient{base: base, token: masked.NewSecret("t"), client: srv.Client()}, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	drops := 0
	h := &fakeHandler{onConnection: func(connected bool) {
		if !connected {
			if drops++; drops == 2 {
				cancel()
			}
		}
	}}
	l.Listen(ctx, h)

	if want := []bool{true, false, true, false}; !slices.Equal(h.connections, want) {
		t.Errorf("connection states = %v, want %v", h.connections, want)
	}
}

// A reconnect after a drop logs how long the connection was down, from the
// drop to the new handshake; the first connect of the process logs none. Not
// parallel: it captures the default logger.
func TestListen_ReconnectLogsHowLongTheConnectionWasDown(t *testing.T) {
	rec := capture.Default(t)
	const outage = 1200 * time.Millisecond
	var dials sync.Mutex
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dials.Lock()
		n++
		second := n == 2
		dials.Unlock()
		if second {
			time.Sleep(outage) // the dial that ends the outage is slow to answer
		}
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			t.Errorf("server accept: %v", err)
			return
		}
		c.Close(websocket.StatusNormalClosure, "")
	}))
	defer srv.Close()

	base, _ := url.Parse(srv.URL)
	cfg := DefaultConfig()
	cfg.MinBackoff, cfg.MaxBackoff = time.Millisecond, time.Millisecond
	l := NewListener(&fakePlexClient{base: base, token: masked.NewSecret("t"), client: srv.Client()}, cfg)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	drops := 0
	l.Listen(ctx, &fakeHandler{onConnection: func(connected bool) {
		if !connected {
			if drops++; drops == 2 {
				cancel()
			}
		}
	}})

	var durations []string
	for _, r := range rec.Records() {
		if r.Message != "websocket connected" {
			continue
		}
		d := "absent"
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "duration" {
				d = a.Value.String()
			}
			return true
		})
		durations = append(durations, d)
	}
	if want := []string{"absent", "1s"}; !slices.Equal(durations, want) {
		t.Errorf("websocket connected durations = %v, want %v", durations, want)
	}
}

// An outage starts at the first failed attempt and holds across the failed
// reconnects after it, so the duration covers every one of them.
func TestOutageStart(t *testing.T) {
	underWay := time.Now().Add(-time.Hour)
	tests := []struct {
		name      string
		prev      time.Time
		connected bool
		keepsPrev bool
	}{
		{name: "first failure starts the outage", prev: time.Time{}, connected: false},
		{name: "drop after a handshake starts a new outage", prev: underWay, connected: true},
		{name: "failed reconnect keeps the outage start", prev: underWay, connected: false, keepsPrev: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := time.Now()
			got := outageStart(tt.prev, tt.connected)
			if tt.keepsPrev && !got.Equal(tt.prev) {
				t.Errorf("outageStart(%v, %v) = %v, want the outage start %v", tt.prev, tt.connected, got, tt.prev)
			}
			if !tt.keepsPrev && got.Before(before) {
				t.Errorf("outageStart(%v, %v) = %v, want now (not before %v)", tt.prev, tt.connected, got, before)
			}
		})
	}
}

// TestWrapReadErrorDropsTheCloseReason pins that a close frame's reason, text
// the peer chose and could fill with the X-Plex-Token header, survives neither
// in the wrapped error nor in the disconnect log, while the status code and
// the classification do. Serial: logDisconnect logs through slog.Default().
func TestWrapReadErrorDropsTheCloseReason(t *testing.T) {
	const token = "sentinel-close-token"
	for _, tc := range []struct {
		code       websocket.StatusCode
		wantReason string
	}{
		{websocket.StatusNormalClosure, reasonServerClose},
		{websocket.StatusPolicyViolation, reasonReadError},
	} {
		raw := fmt.Errorf("received close frame: %w", websocket.CloseError{Code: tc.code, Reason: "X-Plex-Token: masked.NewSecret(" + token})
		got := wrapReadError(raw)
		if strings.Contains(got.Error(), token) {
			t.Errorf(")wrapReadError(code %v) = %q, carries the close reason", tc.code, got)
		}
		ce, ok := errors.AsType[websocket.CloseError](got)
		if !ok || ce.Code != tc.code || ce.Reason != "" {
			t.Errorf("wrapReadError(code %v) close error = %+v, %t, want code %v with no reason", tc.code, ce, ok, tc.code)
		}
		if r := classifyError(got); r != tc.wantReason {
			t.Errorf("classifyError(wrapReadError(code %v)) = %q, want %q", tc.code, r, tc.wantReason)
		}
		var buf bytes.Buffer
		capture.SwapDefault(t, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
		logDisconnect(t.Context(), got, time.Second, false, persistentReconnectThreshold)
		if strings.Contains(buf.String(), token) || !strings.Contains(buf.String(), "reason="+tc.wantReason) {
			t.Errorf("logDisconnect(code %v) = %q, want reason=%s and no close reason", tc.code, buf.String(), tc.wantReason)
		}
	}
}

func TestConnectAndListen_StaysBelowTheProxysPath(t *testing.T) {
	t.Parallel()
	for base, want := range map[string]string{"": "/:/websockets/notifications", "/plex": "/plex/:/websockets/notifications", "/plex/": "/plex/:/websockets/notifications", "/my%2Fplex": "/my%2Fplex/:/websockets/notifications"} {
		asked := make(chan string, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			asked <- r.URL.EscapedPath()
			w.WriteHeader(http.StatusNotFound)
		}))
		u, err := url.Parse(srv.URL + base)
		if err != nil {
			t.Fatal(err)
		}
		l := NewListener(&fakePlexClient{base: u, token: masked.NewSecret("test-token")}, DefaultConfig())
		_, _, _ = l.connectAndListen(t.Context(), &fakeHandler{}, time.Time{})
		srv.Close()
		if got := <-asked; got != want {
			t.Errorf("with Plex at %q the live connection asks %s, want %s", base, got, want)
		}
	}
}

func TestConnectAndListen_SaysWhyNothingAnswers(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := &url.URL{Scheme: "http", Host: ln.Addr().String()}
	ln.Close()
	l := NewListener(&fakePlexClient{base: base, token: masked.NewSecret("test-token")}, DefaultConfig())

	_, _, err = l.connectAndListen(t.Context(), &fakeHandler{}, time.Time{})
	if want := "websocket dial: Nothing answers at the server's address and port."; err == nil || err.Error() != want {
		t.Errorf("connectAndListen() = %v, want %q", err, want)
	}
	if got := httpclient.CauseWord(err); got != "refused" {
		t.Errorf("the word for the log = %q, want refused", got)
	}
}

// TestConnectAndListen_DialErrorDropsPeerText pins that a failed upgrade
// renders no text the server wrote: each server echoes the request's
// X-Plex-Token into its answer, as a malformed status line, as a 101's Upgrade
// header and as a 401's body. The error keeps the dial_failed class, and a
// non-101 status keeps its code.
func TestConnectAndListen_DialErrorDropsPeerText(t *testing.T) {
	t.Parallel()
	const token = "sentinel-dial-token"
	for _, tc := range []struct {
		name   string
		answer func(echo string) string
		want   string
	}{
		{"malformed status line", func(echo string) string { return "X-Plex-Token: masked.NewSecret(" + echo + ")\r\n\r\n" }, "websocket dial: The server's answer is not valid HTTP."},
		{"101 with a foreign Upgrade", func(echo string) string {
			return "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + echo + "\r\n\r\n"
		}, errHandshakeRefused.Error()},
		{"401 echoing the token", func(echo string) string {
			return "HTTP/1.1 401 Unauthorized\r\nContent-Length: " + fmt.Sprint(len(echo)) + "\r\n\r\n" + echo
		}, "401"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, rw, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Errorf("hijack: %v", err)
					return
				}
				defer conn.Close()
				_, _ = rw.WriteString(tc.answer(r.Header.Get("X-Plex-Token")))
				_ = rw.Flush()
			}))
			t.Cleanup(srv.Close)
			base, _ := url.Parse(srv.URL)
			l := NewListener(&fakePlexClient{base: base, token: masked.NewSecret(token), client: srv.Client()}, DefaultConfig())

			connected, _, err := l.connectAndListen(t.Context(), &fakeHandler{}, time.Time{})
			if connected || err == nil {
				t.Fatalf("connectAndListen() = %t, %v, want a failed dial", connected, err)
			}
			if strings.Contains(err.Error(), token) {
				t.Errorf("dial error = %q, carries the echoed token", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("dial error = %q, want it to contain %q", err, tc.want)
			}
			if r := classifyError(err); r != reasonDialFailed {
				t.Errorf("classifyError(%q) = %q, want %q", err, r, reasonDialFailed)
			}
		})
	}
}
