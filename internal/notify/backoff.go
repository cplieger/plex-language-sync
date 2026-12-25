package notify

import (
	"time"

	"github.com/cplieger/go/outbound/httpclient"
)

// Config holds the reconnect loop's tunables and its health loop.
// Production uses DefaultConfig() with Loop set; tests shrink durations so
// assertions run fast without mutating package globals.
type Config struct {
	// Loop receives the listener's beats, and each tick of its C sends a
	// keepalive ping while connected; nil beats nothing and sends no ping.
	Loop Loop

	// MinBackoff is the initial delay and the floor nextBackoff clamps to.
	MinBackoff time.Duration

	// MaxBackoff is the ceiling for exponential growth.
	MaxBackoff time.Duration

	// StableThreshold is how long a connection must stay open before
	// backoff resets on the next reconnect.
	StableThreshold time.Duration

	// PongTimeout is how long a keepalive ping waits for its pong before
	// a peer the reader was waiting on counts as gone.
	PongTimeout time.Duration
}

// defaultPongTimeout is generous: Plex answers a ping within milliseconds.
const defaultPongTimeout = 30 * time.Second

// DefaultConfig returns the production values.
func DefaultConfig() Config {
	return Config{
		MinBackoff:      time.Second,
		MaxBackoff:      30 * time.Second,
		StableThreshold: time.Minute,
		PongTimeout:     defaultPongTimeout,
	}
}

// nextBackoff returns the next reconnect delay: doubles current up to
// maxB, clamped at minB. stable=true resets to minB.
func nextBackoff(current, minB, maxB time.Duration, stable bool) time.Duration {
	if stable {
		return minB
	}
	return max(min(httpclient.SafeDouble(current), maxB), minB)
}
