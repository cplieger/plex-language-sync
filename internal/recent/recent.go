// Package recent remembers for five minutes what was handled, so that an episode
// Plex announces several times is handled once.
package recent

import (
	"sync"
	"time"
)

// window is how long a key counts as handled.
const window = 5 * time.Minute

// sweepAt is how many keys start a sweep of the old ones.
const sweepAt = 10_000

// Keys is ready for use. It lives in memory only: handling an episode twice after
// a restart changes nothing, because the store knows what was left on it.
type Keys struct {
	at map[string]time.Time
	mu sync.Mutex
}

// Seen reports whether key was marked within the window.
func (k *Keys) Seen(key string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.seen(key)
}

func (k *Keys) seen(key string) bool {
	at, ok := k.at[key]
	return ok && time.Since(at) < window
}

// Forget lets key be handled again, after it could not be handled to its end.
func (k *Keys) Forget(key string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.at, key)
}

// Mark marks key as handled now, and reports false when it was already. Of two
// callers at once one gets true.
func (k *Keys) Mark(key string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.seen(key) {
		return false
	}
	if k.at == nil {
		k.at = make(map[string]time.Time)
	}
	if len(k.at) >= sweepAt {
		for old := range k.at {
			if !k.seen(old) {
				delete(k.at, old)
			}
		}
	}
	k.at[key] = time.Now()
	return true
}
