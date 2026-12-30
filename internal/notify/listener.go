package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/plex-language-sync/internal/progress"
)

// wsTypeTimeline is the NotificationContainer.Type value Plex uses for
// library scan events. Kept unexported; the Listener routes based on it
// internally and the value is part of the Plex JSON wire format.
const wsTypeTimeline = "timeline"

// wsTypePlaying is the NotificationContainer.Type value Plex uses for
// play-session notifications, a field apart from PlayEvent.State, which can
// carry the same word.
const wsTypePlaying = "playing"

// wsReadLimitBytes is the per-message size cap enforced by the
// WebSocket layer. Preserves the main.go behaviour (1 MB).
const wsReadLimitBytes = 1 << 20

// persistentReconnectThreshold is the number of consecutive non-stable
// reconnect attempts after which Listen escalates from the per-cycle
// Warn line to an ERROR on each further attempt. By this depth the backoff
// has reached MaxBackoff (default 30s) and the outage is clearly sustained
// (Plex unreachable, token revoked, network partition) rather than a
// transient blip.
const persistentReconnectThreshold = 5

// refusedBackoff is the longest wait before a token that Plex refuses is sent
// again, in place of a shorter MaxBackoff.
const refusedBackoff = 5 * time.Minute

// Handler receives the Listener's events, synchronously from the read loop:
// a slow handler delays the next read, so long work goes to a goroutine. The
// ctx a handler gets beats Config.Loop on each HTTP request and through
// progress.During, so only a handler that stops turning goes stale.
// OnPlay gets each play-session entry unfiltered (see IsRelevantPlayEvent),
// OnTimeline each notification's whole entry slice, and OnConnection true
// after each handshake and false after each drop or failed dial that Listen
// will retry.
type Handler interface {
	OnPlay(ctx context.Context, ev PlayEvent)
	OnTimeline(ctx context.Context, entries []TimelineEntry)
	OnConnection(ctx context.Context, connected bool)
}

// PlexClient is the part of a Plex client the Listener needs, satisfied by
// *plex.Client. BaseTransport supplies the hardened base transport (CA trust
// and proxy included, retry wrapper excluded) for the WebSocket upgrade; nil
// means httpclient.Transport's direct one. RedirectPolicy supplies the client's redirect
// policy without exposing its *http.Client; nil means net/http's default.
type PlexClient interface {
	BaseURL() *url.URL
	Token() masked.Secret
	RedirectPolicy() func(*http.Request, []*http.Request) error
	BaseTransport() *http.Transport
}

// Loop is the listener's health loop: C ticks every interval of its lease,
// and Beat records a turn. Satisfied by *health.Loop.
type Loop interface {
	Beat()
	C() <-chan time.Time
}

// noLoop is the Loop of a Config that names none: it never ticks.
type noLoop struct{}

func (noLoop) Beat()               {}
func (noLoop) C() <-chan time.Time { return nil }

// errNoPong replaces the read error of a connection the keepalive dropped.
var errNoPong = errors.New("no pong to a keepalive ping")

// Listener dials Plex's /:/websockets/notifications endpoint, decodes
// the JSON envelope, and delivers events to a Handler with an outer
// reconnect loop and stable-connection backoff reset.
type Listener struct {
	client PlexClient
	cfg    Config
}

// NewListener builds a Listener from a Plex client and a Config.
// Production callers pass DefaultConfig() with Loop set; tests pass a
// shrunk Config so the reconnect-loop assertions run quickly.
func NewListener(client PlexClient, cfg Config) *Listener {
	if cfg.Loop == nil {
		cfg.Loop = noLoop{}
	}
	return &Listener{client: client, cfg: cfg}
}

// Listen runs the reconnect loop: dial the WebSocket, decode and
// dispatch messages until a read error or the context is cancelled,
// then wait for a bounded backoff and reconnect. It beats Loop as it
// starts, after each read and each attempt, on each pong, on each request
// a handler makes and after each wake of the backoff wait, so an outage of
// any length keeps the loop healthy. Returns when the supplied context is
// cancelled.
func (l *Listener) Listen(ctx context.Context, h Handler) {
	defer slog.Info("websocket listener stopped")
	l.cfg.Loop.Beat()

	minBackoff, maxBackoff := l.backoffBounds()
	stableThreshold := l.cfg.StableThreshold
	if stableThreshold <= 0 {
		stableThreshold = time.Minute
	}
	backoff := minBackoff
	// wait is the jittered backoff the last disconnect slept.
	var wait time.Duration
	reconnecting := false
	reconnects := 0
	// downSince is when the connection last dropped; zero before the first.
	var downSince time.Time

	for {
		if ctx.Err() != nil {
			return
		}
		if reconnecting {
			reconnects++
			slog.Info("attempting websocket reconnect",
				"attempt", reconnects,
				"backoff", wait.String())
		}
		connected, handshakeAt, err := l.connectAndListen(ctx, h, downSince)
		l.cfg.Loop.Beat()
		if ctx.Err() != nil {
			return
		}
		// Only a connection held open past the threshold resets backoff and
		// the persistent-reconnect count, so a peer that accepts the
		// handshake and closes at once is not redialled at MinBackoff for
		// ever.
		stable := connected && time.Since(handshakeAt) > stableThreshold
		backoff = nextBackoff(backoff, minBackoff, longestBackoff(err, maxBackoff), stable)
		if stable {
			reconnects = 0
		}

		// Clean cancellation is not noteworthy; every other disconnect is
		// logged (and escalated when it persists).
		if errors.Is(err, context.Canceled) {
			return
		}
		h.OnConnection(ctx, false)
		downSince = outageStart(downSince, connected)
		wait = httpclient.JitteredBackoff(backoff)
		logDisconnect(ctx, err, wait, stable, reconnects)

		if !Wait(ctx, l.cfg.Loop, wait) {
			return
		}
		reconnecting = true
	}
}

// Wait waits d, beating lp after each tick of its C and once d has passed,
// so a wait of any length keeps lp healthy. It reports false when ctx ends
// first.
func Wait(ctx context.Context, lp Loop, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			lp.Beat()
			return true
		case <-lp.C():
			lp.Beat()
		}
	}
}

// outageStart is when the outage under way after an attempt began: now when
// the attempt had connected or none was under way, else prev.
func outageStart(prev time.Time, connected bool) time.Time {
	if connected || prev.IsZero() {
		return time.Now()
	}
	return prev
}

// backoffBounds returns the reconnect backoff floor and ceiling, applying
// defaults for zero/negative config values. A zero MinBackoff floor would
// leave backoff at 0 and turn the reconnect loop into a tight spin that
// hammers Plex.
func (l *Listener) backoffBounds() (minBackoff, maxBackoff time.Duration) {
	minBackoff = l.cfg.MinBackoff
	if minBackoff <= 0 {
		minBackoff = time.Second
	}
	maxBackoff = l.cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = 30 * time.Second
	}
	return minBackoff, maxBackoff
}

// longestBackoff is the ceiling after err: refusedBackoff for a refused token.
func longestBackoff(err error, maxBackoff time.Duration) time.Duration {
	if errors.Is(err, errTokenRefused) {
		return max(maxBackoff, refusedBackoff)
	}
	return maxBackoff
}

// logDisconnect emits the per-cycle disconnect log at the level the
// disconnect reason warrants and escalates to an ERROR on each further
// attempt once consecutive reconnects reach the threshold. Clean
// server-close is expected info-level; dial/read errors stay warnings, but for a
// token that is refused past the threshold: the shipped error-log alert counts 3
// ERROR lines in 15 minutes, which two for each try reach at refusedBackoff.
func logDisconnect(ctx context.Context, err error, backoff time.Duration, stable bool, reconnects int) {
	level := slog.LevelWarn
	reason := classifyError(err)
	switch {
	case reason == reasonServerClose:
		level = slog.LevelInfo
	case errors.Is(err, errTokenRefused) && reconnects >= persistentReconnectThreshold:
		level = slog.LevelError
	}
	slog.Log(ctx, level, "websocket disconnected, reconnecting",
		"reason", reason,
		"error", err,
		"backoff", backoff.String(),
		"stable", stable)

	if reconnects >= persistentReconnectThreshold {
		slog.Error("websocket reconnecting persistently",
			"attempt", reconnects,
			"reason", reason,
			"error", err)
	}
}

// connectAndListen performs a single dial + read-loop cycle; downSince is
// when the connection last dropped, zero before the first. Returns
// (connected, handshakeAt, err). `connected` is true iff the WebSocket
// handshake succeeded; `handshakeAt` is the instant the handshake
// completed (zero when connected is false). The outer loop measures
// connection stability from handshakeAt — NOT from before the dial — so
// a slow-but-successful dial is not mistaken for held-open uptime.
func (l *Listener) connectAndListen(ctx context.Context, h Handler, downSince time.Time) (bool, time.Time, error) {
	base := l.client.BaseURL()
	wsURL := base.JoinPath("/:/websockets/notifications") // below a proxy's path, as every other request
	wsURL.Scheme = "ws"
	if base.Scheme == "https" {
		wsURL.Scheme = "wss"
	}
	slog.Debug("connecting to websocket", "url", wsURL.String())

	opts := &websocket.DialOptions{
		HTTPHeader: http.Header{"X-Plex-Token": {l.client.Token().Reveal()}},
		HTTPClient: l.dialClient(),
	}

	conn, resp, err := websocket.Dial(ctx, wsURL.String(), opts)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	if err != nil {
		return false, time.Time{}, fmt.Errorf("%w: %w", errDialFailed, dialError(err, resp))
	}
	// Stamp stability from handshake success, not dial start: a slow dial
	// followed by a short real uptime must not be counted as "stable".
	handshakeAt := time.Now()
	var k keepalive
	kctx, stopKeepalive := context.WithCancel(ctx)
	kdone := make(chan struct{})
	go func() {
		defer close(kdone)
		k.run(kctx, conn, l.cfg.Loop, l.pongTimeout())
	}()
	// Only one goroutine reads Loop's C at a time, so the keepalive has
	// returned before Listen waits on it again.
	defer func() {
		stopKeepalive()
		if err := conn.CloseNow(); err != nil {
			slog.Debug("websocket close error", "error", err)
		}
		<-kdone
	}()

	attrs := []any{"host", base.Host}
	if !downSince.IsZero() {
		attrs = append(attrs, "duration", handshakeAt.Sub(downSince).Round(time.Second).String())
	}
	slog.Info("websocket connected", attrs...)
	h.OnConnection(ctx, true)

	// Limit WebSocket message size to prevent OOM from oversized messages.
	conn.SetReadLimit(wsReadLimitBytes)

	// No read deadline: an expired Read context closes the connection
	// (coder/websocket conn.go setupReadTimeout), and Plex can be quiet for
	// hours. A peer that stops answering is found by the keepalive.
	hctx := progress.With(ctx, l.cfg.Loop.Beat)
	for {
		k.reading.Store(time.Now().UnixNano())
		_, message, readErr := conn.Read(ctx)
		k.reading.Store(0)
		if readErr != nil {
			if k.dropped.Load() {
				readErr = errNoPong
			}
			return true, handshakeAt, wrapReadError(readErr)
		}
		l.cfg.Loop.Beat()
		var notif notification
		if jsonErr := json.Unmarshal(message, &notif); jsonErr != nil {
			slog.Debug("invalid websocket message", "error", jsonErr)
			continue
		}
		dispatch(hctx, h, &notif)
	}
}

// pongTimeout is how long a keepalive ping waits for its pong,
// defaultPongTimeout when Config.PongTimeout is not positive.
func (l *Listener) pongTimeout() time.Duration {
	if l.cfg.PongTimeout <= 0 {
		return defaultPongTimeout
	}
	return l.cfg.PongTimeout
}

// keepalive pings the peer of one connection. reading is when the Read in
// progress began, 0 while a handler runs; dropped is set once the keepalive
// closed the connection.
type keepalive struct {
	reading atomic.Int64
	dropped atomic.Bool
}

// run pings conn on each tick of lp's C until ctx ends and beats lp on each
// pong. Only a Read in progress reads a pong (coder/websocket Conn.Ping), so
// a ping goes unanswered while a handler runs: run closes conn only when a
// ping timed out and the reader sat in Read from before it was sent. Any other
// ping error is a connection the reader is already seeing fail.
func (k *keepalive) run(ctx context.Context, conn *websocket.Conn, lp Loop, timeout time.Duration) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-lp.C():
		}
		sent := time.Now().UnixNano()
		pingCtx, cancel := context.WithTimeout(ctx, timeout)
		err := conn.Ping(pingCtx)
		cancel()
		switch {
		case err == nil:
			lp.Beat()
		case ctx.Err() != nil:
			return
		case errors.Is(err, context.DeadlineExceeded):
			if since := k.reading.Load(); since != 0 && since <= sent {
				k.dropped.Store(true)
				_ = conn.CloseNow()
				return
			}
		}
	}
}

// errHandshakeRefused replaces a dial failure that is neither a failed
// request nor a non-101 status.
var errHandshakeRefused = errors.New("the server's handshake response failed a WebSocket protocol check")

// dialError is a websocket.Dial failure with no text the peer wrote, since a
// server can echo the X-Plex-Token header into its answer. A failed request is
// an unansweredError; a non-101 status keeps its code; any other refusal quotes the server's
// Connection, Upgrade, Sec-WebSocket-Accept, Sec-WebSocket-Protocol or
// extension header (coder/websocket dial.go), so it becomes
// errHandshakeRefused.
func dialError(err error, resp *http.Response) error {
	if resp != nil && resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("%w: %w", errTokenRefused, err)
	}
	if errors.Is(err, websocket.ErrBadStatus) {
		return err
	}
	if _, ok := errors.AsType[*url.Error](err); ok {
		return unansweredError{httpclient.LogSafeError(err)}
	}
	return errHandshakeRefused
}

// unansweredError says why no answer came in httpclient.Describe's sentence, as
// plexapi's own calls do.
type unansweredError struct{ error }

func (e unansweredError) Error() string { return httpclient.Describe(e.error) }
func (e unansweredError) Unwrap() error { return e.error }

// dialClient returns the HTTP client for the websocket upgrade. It starts
// from the Plex client's BaseTransport, an independent clone carrying the
// configured CA trust, proxy and header timeout without the retry
// round-tripper, so the upgrade goes through the same proxy and pinned CA as
// every other Plex request and the shared client is never mutated. A nil
// BaseTransport (a test fixture owning its http.Client) falls back to
// httpclient.Transport, which dials direct. Keep the transport's DialContext:
// httpclient's CONNECT hooks share its state.
func (l *Listener) dialClient() *http.Client {
	t := l.client.BaseTransport()
	if t == nil {
		t = httpclient.Transport()
	}
	// Bound the upgrade's response header: websocket.Dial gets the parent
	// ctx, so a peer that stalls the 101 would hang it, and the fallback
	// transport sets no ResponseHeaderTimeout.
	if t.ResponseHeaderTimeout == 0 {
		t.ResponseHeaderTimeout = 30 * time.Second
	}
	return &http.Client{
		Transport: t,
		// No overall Timeout: it would apply to the upgrade response
		// body, which the websocket library hijacks.
		CheckRedirect: l.client.RedirectPolicy(),
	}
}

// wrapReadError wraps a raw conn.Read error with a typed sentinel so
// classifyError can match without substring search. The returned error
// still wraps readErr (double %w) so callers can reach the cause through
// errors.Is and errors.As, except that a close frame is kept as a
// websocket.CloseError carrying only its status code: the reason is text
// the peer chose, and a server can echo the X-Plex-Token header in it.
func wrapReadError(readErr error) error {
	if ce, ok := errors.AsType[websocket.CloseError](readErr); ok {
		readErr = websocket.CloseError{Code: ce.Code}
	}
	// Read-limit exceeded: the websocket library wraps
	// websocket.ErrMessageTooBig when the frame exceeds SetReadLimit.
	if errors.Is(readErr, websocket.ErrMessageTooBig) {
		slog.Warn("websocket message exceeded read limit",
			"limit_bytes", wsReadLimitBytes, "error", readErr)
		return fmt.Errorf("%w: %w", errReadLimit, readErr)
	}
	// Clean server-close signals: close frames (normal/going-away/
	// abnormal) via typed CloseError, or plain io.EOF. The close-code
	// set is shared with classifyError via isServerCloseCode so the
	// two cannot drift apart.
	if ce, ok := errors.AsType[websocket.CloseError](readErr); ok && isServerCloseCode(ce.Code) {
		return fmt.Errorf("%w: %w", errServerClose, readErr)
	}
	if errors.Is(readErr, io.EOF) {
		return fmt.Errorf("%w: %w", errServerClose, readErr)
	}
	return fmt.Errorf("%w: %w", errReadError, readErr)
}

// dispatch routes a decoded notification to the Handler.
func dispatch(ctx context.Context, h Handler, notif *notification) {
	switch notif.NotificationContainer.Type {
	case wsTypePlaying:
		for _, ev := range notif.NotificationContainer.PlaySessionStateNotification {
			h.OnPlay(ctx, ev)
		}
	case wsTypeTimeline:
		h.OnTimeline(ctx, notif.NotificationContainer.TimelineEntry)
	}
}
