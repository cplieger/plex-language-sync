package users

import (
	"context"
	"log/slog"
	"time"

	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/plex-language-sync/internal/plex"
	"github.com/cplieger/plexapi/v4"
)

// periodicRefreshInterval is the wait after a successful token refresh. After a
// failed one it is firstRefreshRetry, doubled with each further failure up to
// refreshRetryInterval, so a network that comes up just after the app costs
// seconds.
const (
	periodicRefreshInterval = 12 * time.Hour
	firstRefreshRetry       = 5 * time.Second
	refreshRetryInterval    = 5 * time.Minute
)

// refreshDeadlineGap is how long a successful refresh may follow the last one
// before the token refresh deadline passes: two intervals, so plex.tv has to
// fail for the length of a whole interval to cross it.
const refreshDeadlineGap = 2 * periodicRefreshInterval

// refreshTokens fetches shared user tokens from plex.tv into memory, the
// only place they are kept. The plex.tv response is the source of truth:
// shared users absent from the response are pruned from the manager's shared
// map and the per-user client cache so revoked tokens stop being used for
// subsequent operations. A transient plex.tv failure short-circuits above
// the state rebuild; existing state is left untouched. LanguageProfiles are
// kept untouched — a re-shared user recovers their learned audio→subtitle
// mappings on return.
func (m *Manager) refreshTokens(ctx context.Context, adminClient *plex.Client, machineID string) error {
	servers, err := adminClient.SharedUserTokens(ctx, machineID)
	now := time.Now()
	if err != nil {
		level := slog.LevelWarn
		if plexapi.KindOf(err) == plexapi.KindUnauthorized {
			level = slog.LevelError
		}
		slog.Log(ctx, level, "failed to refresh shared user tokens", "error", err)
		m.mu.Lock()
		if m.failingSince.IsZero() {
			m.failingSince = now
		}
		m.failures++
		m.mu.Unlock()
		return err
	}

	m.mu.Lock()
	failingSince := m.failingSince
	m.failingSince, m.failures = time.Time{}, 0
	newShared := sharedMapFromServers(servers, m.admin.ID)
	// Evict cached clients for users who are no longer shared or whose
	// token rotated.
	for uid, cc := range m.clients {
		if info, ok := newShared[uid]; !ok || !info.Token.Equal(cc.Token()) {
			delete(m.clients, uid)
		}
	}
	var removed []string
	for uid := range m.shared {
		if _, ok := newShared[uid]; !ok {
			removed = append(removed, textsafe.SanitizeSingleLine(string(uid)))
		}
	}
	m.shared = newShared
	m.known = true
	appliedCount := len(newShared)
	m.metrics.SharedUsers(appliedCount)
	m.mu.Unlock()

	m.metrics.TokenRefreshed(now)

	// The PlexLanguageSyncTokenRefreshStalled log rule reads this line
	// (TestTokenRefreshStalledRuleMatchesSuccessesOnly).
	slog.Info("shared user tokens refreshed", "users", appliedCount)
	if !failingSince.IsZero() {
		slog.Info("shared user token refresh recovered", "duration", now.Sub(failingSince).Round(time.Second))
	}
	if len(removed) > 0 {
		slog.Info("shared users pruned (revoked or unshared)",
			"count", len(removed), "user_ids", removed)
	}
	return nil
}

// sharedMapFromServers converts the plex.tv shared-server list into the new
// shared-user map, skipping entries with no user id / token and the admin's
// own id (otherwise the admin lands in m.shared and All() emits it twice).
// adminID is passed by the caller, which holds m.mu.
func sharedMapFromServers(servers []plex.SharedServerXML, adminID id) map[id]record {
	newShared := make(map[id]record, len(servers))
	for _, s := range servers {
		if s.UserID == "" || s.AccessToken.IsZero() {
			continue
		}
		uid := id(s.UserID)
		if uid == adminID {
			continue
		}
		newShared[uid] = record{
			ID:    uid,
			Name:  s.Username,
			Token: s.AccessToken,
		}
	}
	return newShared
}

// InitialRefresh asks plex.tv for the shared users' tokens once, so they are
// known before the first event when plex.tv answers. When it does not, only
// the admin is followed until a RefreshLoop retry succeeds.
func (m *Manager) InitialRefresh(ctx context.Context, adminClient *plex.Client, machineID string) {
	m.metrics.TokenRefreshDue(refreshDeadlineGap, time.Now())
	_ = m.refreshTokens(ctx, adminClient, machineID)
}

// RefreshLoop refreshes the shared user tokens from plex.tv until ctx is
// cancelled. It waits first (nextRefresh), so run InitialRefresh before it.
func (m *Manager) RefreshLoop(ctx context.Context, adminClient *plex.Client, machineID string) {
	defer slog.Info("user token refresh loop stopped")
	slog.Info("user token refresh loop started",
		"interval", periodicRefreshInterval)
	for httpclient.SleepCtx(ctx, m.nextRefresh()) == nil {
		_ = m.refreshTokens(ctx, adminClient, machineID)
	}
}

// nextRefresh is how long to wait, by how the last refresh ended.
func (m *Manager) nextRefresh() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failures == 0 {
		return periodicRefreshInterval
	}
	return min(firstRefreshRetry<<min(m.failures-1, 6), refreshRetryInterval)
}
