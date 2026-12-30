// Package users owns the per-user state, the shared users' Plex tokens, which
// it keeps in memory only, and the per-user Plex client cache.
package users

import (
	"sync"
	"time"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/plex-language-sync/internal/obs"
	"github.com/cplieger/plex-language-sync/internal/plex"
)

// id is the typed user identifier. Plex user IDs are numeric strings but are
// routinely treated as opaque keys; the typed wrapper keeps them from being
// conflated with other string keys (ratingKey, tokens, session keys) inside
// this package while still round-tripping through APIs that expect strings.
//
// Public methods accept plain strings rather than id so a consumer can
// declare its own lookup interface without importing this package.
type id string

// record is the manager's own per-user entry: the typed ID, display name, and
// Plex access token. Unexported because of that token — a struct that can
// carry a secret must not cross a package boundary. Callers get Account
// instead.
type record struct {
	// Token is a masked.Secret, not a string: it is compared against
	// (*Client).Token() and handed to ForToken.
	Token masked.Secret
	ID    id
	Name  string
}

// Account is a user's identity as every other package sees it: an ID with no
// token field, so leaking a token through this struct is structurally
// impossible. Display names come from Manager.Name. Anything needing to act
// as a user goes through ClientForUser, which looks the token up internally
// and never returns it.
type Account struct {
	ID string
}

// Manager owns the shared-user map, the per-user HTTP client cache, and
// the admin user identity. All fields are guarded by mu; the manager is
// safe for concurrent use.
type Manager struct {
	metrics *obs.Metrics
	shared  map[id]record       // keyed by typed userID
	clients map[id]*plex.Client // cached per-user clients
	// failingSince is when the current run of failed token refreshes began;
	// zero while the last refresh succeeded.
	failingSince time.Time
	failures     int // in a row, 0 while the last refresh succeeded
	admin        record
	mu           sync.Mutex
	known        bool // plex.tv has named the shared users since the start
}

// NewManager returns a Manager with empty shared-user and client maps,
// recording the shared-user count on metrics, which may be nil. The Init
// method (called by the composition root after the admin user is resolved)
// seeds the admin identity.
func NewManager(metrics *obs.Metrics) *Manager {
	return &Manager{
		metrics: metrics,
		shared:  make(map[id]record),
		clients: make(map[id]*plex.Client),
	}
}

// Init seeds the manager with the admin user. Safe to call multiple
// times; existing shared-user state is preserved so a re-init does not
// clobber in-flight data.
func (m *Manager) Init(admin *plex.User) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.admin = record{ID: id(admin.ID), Name: admin.Name}
	if m.shared == nil {
		m.shared = make(map[id]record)
	}
	m.clients = make(map[id]*plex.Client)
}

// ClientForUser returns a *plex.Client scoped to userID's token, derived from
// adminClient and cached until the token rotates, or adminClient itself for
// the admin. It returns nil (fail closed) for an unknown user or an empty
// token, and logs nothing: the caller skips the write and owns the skip log,
// because a stream PUT under the admin token overwrites the admin's own
// selection and still drops the user's.
func (m *Manager) ClientForUser(userID string, adminClient *plex.Client) *plex.Client {
	uid := id(userID)

	m.mu.Lock()
	defer m.mu.Unlock()
	if uid == m.admin.ID {
		return adminClient
	}
	// Return cached client if token hasn't changed.
	if cached, ok := m.clients[uid]; ok {
		if info, exists := m.shared[uid]; exists && cached.Token().Equal(info.Token) {
			return cached
		}
	}
	info, ok := m.shared[uid]
	if !ok || info.Token.IsZero() {
		return nil
	}
	c := adminClient.ForToken(info.Token)
	m.clients[uid] = c
	return c
}

// SharedUsersKnown reports whether plex.tv has named the shared users since
// the start.
func (m *Manager) SharedUsersKnown() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.known
}

// All returns the admin plus all shared users as Account values. Account has
// no token field, so this slice cannot carry one.
func (m *Manager) All() []Account {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := make([]Account, 0, 1+len(m.shared))
	out = append(out, Account{ID: string(m.admin.ID)})
	for _, u := range m.shared {
		out = append(out, Account{ID: string(u.ID)})
	}
	return out
}

// Name returns the display name for a userID, for logging: sanitized to one
// line, since each plex.tv account holder chooses their own. Unknown users get
// an "unknown-{id}" placeholder so log lines remain parseable.
func (m *Manager) Name(userID string) string {
	return textsafe.SanitizeSingleLine(m.rawName(userID))
}

func (m *Manager) rawName(userID string) string {
	uid := id(userID)
	m.mu.Lock()
	defer m.mu.Unlock()
	if uid == m.admin.ID {
		return m.admin.Name
	}
	if info, ok := m.shared[uid]; ok {
		return info.Name
	}
	return "unknown-" + userID
}
