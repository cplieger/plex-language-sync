package users

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/slogx/capture"
	"github.com/cplieger/go/textsafe"
	"github.com/cplieger/plex-language-sync/internal/obs"
	"github.com/cplieger/plex-language-sync/internal/plex"
	"github.com/cplieger/plex-language-sync/internal/testsupport/metrictest"
	"github.com/cplieger/plex-language-sync/internal/testsupport/plexclient"
)

// Verify *Manager satisfies the lookup surface its consumers declare. Spelled
// out here rather than referenced from a shared package: tracksync declares the
// same two methods for itself, and this assertion is what keeps the manager
// honest to that shape without either package importing the other.
var _ interface {
	All() []Account
	Name(userID string) string
} = (*Manager)(nil)

// seedShared gives m the shared users a refresh would, by user ID and token.
func seedShared(m *Manager, tokens map[string]string) {
	for uid, token := range tokens {
		m.shared[id(uid)] = record{ID: id(uid), Name: "user-" + uid, Token: masked.NewSecret(token)}
	}
}

func TestManager_InitSeedsAdmin(t *testing.T) {
	m := NewManager(nil)
	m.Init(&plex.User{ID: "1", Name: "admin"})

	// Asserted through the same two-method surface production consumers
	// use: All() must emit the admin, and Name() must resolve its ID to
	// the seeded display name (not the "unknown-{id}" placeholder).
	if got := m.Name("1"); got != "admin" {
		t.Errorf("Name(1) = %q, want admin (Init must seed the admin identity)", got)
	}
	all := m.All()
	if len(all) != 1 {
		t.Fatalf("All() = %+v, want exactly the admin", all)
	}
	if all[0].ID != "1" {
		t.Errorf("All()[0] = %+v, want ID=1", all[0])
	}
}

func TestManager_InitPreservesExistingShared(t *testing.T) {
	m := NewManager(nil)
	seedShared(m, map[string]string{"2": "pre-token"})

	m.Init(&plex.User{ID: "1", Name: "admin"})

	// After Init, shared user "2" should still be resolvable because
	// Init only resets the clients cache, not the shared map.
	if got := m.Name("2"); got != "user-2" {
		t.Errorf("Name(2) after Init = %q, want user-2", got)
	}
}

func TestManager_ClientForUser(t *testing.T) {
	parsed, _ := url.Parse("http://plex:32400")
	m := NewManager(nil)
	m.Init(&plex.User{ID: "1", Name: "admin"})
	seedShared(m, map[string]string{"2": "friend-token"})

	adminClient := plexclient.NewFromHTTP(parsed, masked.NewSecret("admin-token"), plexclient.Options{})

	// Admin user returns the admin client.
	if got := m.ClientForUser("1", adminClient); got != adminClient {
		t.Error("expected admin client for admin userID")
	}
	// Known shared user returns a new client with their token.
	if got := m.ClientForUser("2", adminClient); got.Token().Reveal() != "friend-token" {
		t.Errorf("expected friend-token, got %q", got.Token().Reveal())
	}
	// Unknown user fails closed (nil) so the caller skips the write
	// rather than writing under the admin token (which is per-user-scoped
	// and would corrupt the admin's own selection).
	if got := m.ClientForUser("999", adminClient); got != nil {
		t.Error("expected nil for unknown userID (fail closed), got a client")
	}
}

func TestManager_AllReturnsAdminAndShared(t *testing.T) {
	m := NewManager(nil)
	m.Init(&plex.User{ID: "1", Name: "admin"})
	seedShared(m, map[string]string{"2": "t-bob", "3": "t-carol"})

	all := m.All()
	if len(all) != 3 {
		t.Fatalf("All() len = %d, want 3", len(all))
	}
	// Admin must be the first entry. Account has no token field, so
	// there is no token surface left to assert on.
	if all[0].ID != "1" {
		t.Errorf("All()[0].ID = %q, want 1", all[0].ID)
	}
}

func TestManager_NameUnknownReturnsPlaceholder(t *testing.T) {
	m := NewManager(nil)
	m.Init(&plex.User{ID: "1", Name: "admin"})
	if got := m.Name("999"); got != "unknown-999" {
		t.Errorf("Name(unknown) = %q, want unknown-999", got)
	}
}

// TestManager_ConcurrentClientForUser_TokenRotation drives a
// refreshTokens-style token rotation (mutating m.shared under m.mu)
// concurrently with ClientForUser for the same uid. ClientForUser now
// derives clients via ForToken entirely under m.mu (no lock-drop window),
// so under -race this pins concurrent
// access to m.shared plus one observable invariant: a returned per-user
// client always carries a token that was live during the run, never an
// empty or stale-zero token.
//
// given a shared user whose token is rotated under the manager lock
// when ClientForUser races the rotation
// then it returns either the admin fallback or a client with a live token.
func TestManager_ConcurrentClientForUser_TokenRotation(t *testing.T) {
	t.Parallel()
	parsed, _ := url.Parse("http://plex:32400")
	m := NewManager(nil)
	m.Init(&plex.User{ID: "1", Name: "admin"})
	seedShared(m, map[string]string{"2": "tok-0"})

	adminClient := plexclient.NewFromHTTP(parsed, masked.NewSecret("admin-token"), plexclient.Options{})

	const rounds = 200
	var wg sync.WaitGroup
	wg.Go(func() {
		for r := range rounds {
			tok := masked.NewSecret("tok-" + string(rune('A'+r%26)))
			m.mu.Lock()
			m.shared["2"] = record{ID: "2", Name: "u2", Token: tok}
			m.mu.Unlock()
		}
	})
	wg.Go(func() {
		for range rounds {
			c := m.ClientForUser("2", adminClient)
			if c == nil {
				t.Error("ClientForUser returned nil during rotation")
				return
			}
			if c == adminClient {
				continue // uid momentarily empty -> admin fallback is valid
			}
			if c.Token().Reveal() == "" {
				t.Error("rotated client has an empty token; want a live per-user token")
				return
			}
		}
	})
	wg.Wait()
}

// --- refreshTokens + retry loop tests ---

func TestRefreshTokens_HappyPath(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Plex-Token") != "admin-token" {
			t.Errorf("X-Plex-Token = %q, want admin-token", r.Header.Get("X-Plex-Token"))
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<MediaContainer>` +
			`<SharedServer id="1" username="friend1" userID="100" accessToken="token-100"/>` +
			`<SharedServer id="2" username="friend2" userID="200" accessToken="token-200"/>` +
			`</MediaContainer>`))
	}))
	t.Cleanup(srv.Close)
	parsed, _ := url.Parse("http://plex:32400")
	adminClient := plexclient.NewFromHTTP(parsed, masked.NewSecret("admin-token"), plexclient.Options{HTTP: &http.Client{}, TV: plexclient.TVClient(srv)})

	m := NewManager(nil)
	m.Init(&plex.User{ID: "1", Name: "admin"})

	m.refreshTokens(t.Context(), adminClient, "machine-id-123")

	if len(m.shared) != 2 {
		t.Fatalf("shared users = %d, want 2", len(m.shared))
	}
	if got := m.ClientForUser("100", adminClient); got.Token().Reveal() != "token-100" {
		t.Errorf("ClientForUser(100) token = %q, want token-100", got.Token().Reveal())
	}
}

func TestManager_NameSanitizesAccountNames(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<MediaContainer>` +
			`<SharedServer id="1" username="friend&#10;level=ERROR &#x202E;x" userID="100" accessToken="token-100"/>` +
			`</MediaContainer>`))
	}))
	t.Cleanup(srv.Close)
	parsed, _ := url.Parse("http://plex:32400")
	adminClient := plexclient.NewFromHTTP(parsed, masked.NewSecret("admin-token"), plexclient.Options{HTTP: &http.Client{}, TV: plexclient.TVClient(srv)})

	m := NewManager(nil)
	m.Init(&plex.User{ID: "1", Name: "admin\r\nlevel=ERROR"})
	m.refreshTokens(t.Context(), adminClient, "machine-id-123")

	tests := []struct {
		name, userID, want string
	}{
		{name: "admin", userID: "1", want: "admin  level=ERROR"},
		{name: "shared", userID: "100", want: "friend level=ERROR  x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := m.Name(tt.userID); got != tt.want {
				t.Errorf("Name(%s) = %q, want %q; an account name is logged on every sync line, so a raw line break forges records", tt.userID, got, tt.want)
			}
		})
	}
}

func TestRefreshTokens_EvictsRevokedUsers(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<MediaContainer>` +
			`<SharedServer id="1" username="friend1" userID="100" accessToken="new-token-100"/>` +
			`</MediaContainer>`))
	}))
	t.Cleanup(srv.Close)
	parsed, _ := url.Parse("http://plex:32400")
	adminClient := plexclient.NewFromHTTP(parsed, masked.NewSecret("admin-token"), plexclient.Options{HTTP: &http.Client{}, TV: plexclient.TVClient(srv)})

	m := NewManager(nil)
	m.Init(&plex.User{ID: "1", Name: "admin"})
	seedShared(m, map[string]string{"100": "old-token-100", "200": "token-200"})

	// Pre-populate the per-user client cache so we can assert eviction.
	_ = m.ClientForUser("100", adminClient)
	_ = m.ClientForUser("200", adminClient)

	m.refreshTokens(t.Context(), adminClient, "machine-id-123")

	if len(m.shared) != 1 {
		t.Errorf("shared users = %d, want 1 (user 200 revoked)", len(m.shared))
	}
	// User 100 should now return a client with the rotated token.
	if got := m.ClientForUser("100", adminClient); got.Token().Reveal() != "new-token-100" {
		t.Errorf("ClientForUser(100) token = %q, want new-token-100", got.Token().Reveal())
	}
	// User 200 was revoked: no per-user identity remains, so ClientForUser
	// fails closed (nil) and the caller skips rather than writing under the
	// admin token (per-user-scoped; would corrupt the admin's own
	// selection). Previously this fell back to admin (l-f22).
	if got := m.ClientForUser("200", adminClient); got != nil {
		t.Error("ClientForUser(200) should fail closed (nil) after revocation")
	}
}

func TestRefreshTokens_APIFailureKeepsExistingState(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	parsed, _ := url.Parse("http://plex:32400")
	adminClient := plexclient.NewFromHTTP(parsed, masked.NewSecret("admin-token"), plexclient.Options{HTTP: &http.Client{}, TV: plexclient.TVClient(srv)})

	m := NewManager(nil)
	m.Init(&plex.User{ID: "1", Name: "admin"})
	seedShared(m, map[string]string{"100": "existing-token"})

	m.refreshTokens(t.Context(), adminClient, "machine-id-123")

	if len(m.shared) != 1 {
		t.Errorf("shared users = %d, want 1 (state preserved on plex.tv failure)", len(m.shared))
	}
	if got := m.ClientForUser("100", adminClient); got == nil || got.Token().Reveal() != "existing-token" {
		t.Errorf("ClientForUser(100) after a failed refresh = %v, want a client with the token it had", got)
	}
}

func TestRefreshTokens_SkipsEmptyUserIDOrToken(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<MediaContainer>` +
			`<SharedServer id="1" username="valid" userID="100" accessToken="token-100"/>` +
			`<SharedServer id="2" username="no-token" userID="200" accessToken=""/>` +
			`<SharedServer id="3" username="no-id" userID="" accessToken="token-300"/>` +
			`</MediaContainer>`))
	}))
	t.Cleanup(srv.Close)
	parsed, _ := url.Parse("http://plex:32400")
	adminClient := plexclient.NewFromHTTP(parsed, masked.NewSecret("admin-token"), plexclient.Options{HTTP: &http.Client{}, TV: plexclient.TVClient(srv)})

	m := NewManager(nil)
	m.Init(&plex.User{ID: "1", Name: "admin"})

	m.refreshTokens(t.Context(), adminClient, "machine-id-123")

	if len(m.shared) != 1 {
		t.Errorf("shared users = %d, want 1 (blanks filtered)", len(m.shared))
	}
}

// TestManager_ClientForUserCachesInstance pins the cache-hit freshness check
// in ClientForUser: when a user's token is unchanged between calls, the same
// cached *plex.Client must be returned rather than rebuilding a fresh client
// (and a new HTTP connection pool) on every call.
//
// given a known shared user with a stable token
// when ClientForUser is called twice
// then both calls return the identical cached client instance.
func TestManager_ClientForUserCachesInstance(t *testing.T) {
	parsed, _ := url.Parse("http://plex:32400")
	m := NewManager(nil)
	m.Init(&plex.User{ID: "1", Name: "admin"})
	seedShared(m, map[string]string{"2": "friend-token"})

	adminClient := plexclient.NewFromHTTP(parsed, masked.NewSecret("admin-token"), plexclient.Options{})

	first := m.ClientForUser("2", adminClient)
	second := m.ClientForUser("2", adminClient)

	if first != second {
		t.Error("ClientForUser returned a new instance on the second call; want the cached client when the token is unchanged")
	}
}

// TestManager_ClientForUser_DerivesFromAdminClient pins that a shared user's
// client reaches the admin client's server with the user's own token.
func TestManager_ClientForUser_DerivesFromAdminClient(t *testing.T) {
	var gotToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get("X-Plex-Token")
		_, _ = w.Write([]byte(`{"MediaContainer":{"machineIdentifier":"m"}}`))
	}))
	t.Cleanup(srv.Close)
	parsed, _ := url.Parse(srv.URL)
	m := NewManager(nil)
	m.Init(&plex.User{ID: "1", Name: "admin"})
	seedShared(m, map[string]string{"2": "friend-token"})

	adminClient := plexclient.NewFromHTTP(parsed, masked.NewSecret("admin-token"), plexclient.Options{})

	got := m.ClientForUser("2", adminClient)
	if got == nil {
		t.Fatal("ClientForUser returned nil for a known shared user")
	}
	if _, err := got.Identity(t.Context()); err != nil {
		t.Fatalf("the per-user client does not reach the admin client's server: %v", err)
	}
	if gotToken != "friend-token" {
		t.Errorf("the server got token %q, want friend-token", gotToken)
	}
}

// A token that cannot be one gives no client, never the admin's.
func TestManager_ClientForUser_FailsClosedOnAnUnusableToken(t *testing.T) {
	parsed, _ := url.Parse("http://plex:32400")
	m := NewManager(nil)
	m.Init(&plex.User{ID: "1", Name: "admin"})
	seedShared(m, map[string]string{"2": "", "3": "two words"})
	adminClient := plexclient.NewFromHTTP(parsed, masked.NewSecret("admin-token"), plexclient.Options{})
	for _, id := range []string{"2", "3"} {
		if got := m.ClientForUser(id, adminClient); got != nil {
			t.Errorf("ClientForUser(%s) = a client, want nil", id)
		}
	}
}

// TestManager_ConcurrentClientForUser_ConvergesOnOneCachedInstance is a
// -race data-race probe over the concurrent publish path in ClientForUser:
// many goroutines request the same user's client under a stable token.
// Derivation runs entirely under m.mu (ForToken sends nothing, so no
// lock-drop window exists), making single-instance convergence a hard
// guarantee: the first caller publishes the derived client into m.clients
// and every subsequent caller takes the cache hit. Under -race this also
// exercises concurrent access to m.clients / m.shared.
//
// given a stable-token shared user and N concurrent ClientForUser calls
// when they race on the manager lock
// then every caller observes the same cached per-user *plex.Client.
func TestManager_ConcurrentClientForUser_ConvergesOnOneCachedInstance(t *testing.T) {
	t.Parallel()
	parsed, _ := url.Parse("http://plex:32400")
	m := NewManager(nil)
	m.Init(&plex.User{ID: "1", Name: "admin"})
	seedShared(m, map[string]string{"2": "stable-token"})

	adminClient := plexclient.NewFromHTTP(parsed, masked.NewSecret("admin-token"), plexclient.Options{})

	const n = 64
	got := make([]*plex.Client, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			<-start
			got[i] = m.ClientForUser("2", adminClient)
		})
	}
	close(start) // release all goroutines together to overlap the build window
	wg.Wait()

	final := m.ClientForUser("2", adminClient)
	if final == nil || final == adminClient {
		t.Fatalf("final ClientForUser returned %v, want a cached per-user client", final)
	}
	for i := range n {
		if got[i] == nil {
			t.Fatalf("call %d returned nil client", i)
		}
		if got[i].Token().Reveal() != "stable-token" {
			t.Errorf("call %d token = %q, want stable-token", i, got[i].Token().Reveal())
		}
		if got[i] != final {
			t.Errorf("call %d returned a different *plex.Client than the final cached instance; want all callers to converge on one cached client for a stable token", i)
		}
	}
}

// TestManager_ClientForUserRebuildsAfterTokenRotation pins the cache-freshness
// check in ClientForUser: a cached per-user client whose token no longer
// matches the shared user's current token must be rebuilt on the rotated
// token, never returned stale. This is the security-relevant path — a stale
// client would send per-user PUTs under the old (possibly revoked) token.
//
// The token is rotated in m.shared WITHOUT evicting the cached client (the
// window before refreshTokens' eviction runs), so the cached client is present
// but stale. Both freshness checks must reject it: the cache-hit fast path
// (token unchanged?) and the post-build re-publish recheck. A check inverted
// to accept the stale client would return a client carrying the old token.
func TestManager_ClientForUserRebuildsAfterTokenRotation(t *testing.T) {
	parsed, _ := url.Parse("http://plex:32400")
	m := NewManager(nil)
	m.Init(&plex.User{ID: "1", Name: "admin"})
	seedShared(m, map[string]string{"2": "tok-old"})

	adminClient := plexclient.NewFromHTTP(parsed, masked.NewSecret("admin-token"), plexclient.Options{})

	// Prime the per-user client cache under the old token.
	if first := m.ClientForUser("2", adminClient); first == nil || first.Token().Reveal() != "tok-old" {
		t.Fatalf("setup: ClientForUser(2) = %v, want a client carrying tok-old", first)
	}

	// Rotate the shared user's token in place, leaving the now-stale client
	// cached (models the pre-eviction window).
	m.mu.Lock()
	m.shared["2"] = record{ID: "2", Name: "user-2", Token: masked.NewSecret("tok-new")}
	m.mu.Unlock()

	got := m.ClientForUser("2", adminClient)
	if got == nil {
		t.Fatal("ClientForUser(2) after rotation = nil, want a client on the rotated token")
	}
	if got.Token().Reveal() != "tok-new" {
		t.Errorf("ClientForUser(2) after token rotation = %q, want tok-new "+
			"(must rebuild on the rotated token, never return the stale cached client)", got.Token().Reveal())
	}
}

// TestRefreshTokens_SkipsAdminIDInSharedList pins the admin-skip guard in
// refreshTokens (refresh.go): if plex.tv echoes the admin's own userID in the
// shared-server list it must be excluded from m.shared and from All(). Without
// the guard the admin lands in m.shared and All() lists it twice
// (double-processing the admin episode).
func TestRefreshTokens_SkipsAdminIDInSharedList(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<MediaContainer>` +
			`<SharedServer id="1" username="admin-echo" userID="1" accessToken="admin-echoed-token"/>` +
			`<SharedServer id="2" username="friend" userID="200" accessToken="token-200"/>` +
			`</MediaContainer>`))
	}))
	t.Cleanup(srv.Close)
	parsed, _ := url.Parse("http://plex:32400")
	adminClient := plexclient.NewFromHTTP(parsed, masked.NewSecret("admin-token"), plexclient.Options{HTTP: &http.Client{}, TV: plexclient.TVClient(srv)})

	m := NewManager(nil)
	m.Init(&plex.User{ID: "1", Name: "admin"})

	m.refreshTokens(t.Context(), adminClient, "machine-id-123")

	if len(m.shared) != 1 {
		t.Errorf("shared users = %d, want 1 (admin ID 1 echoed by plex.tv must be skipped)", len(m.shared))
	}
	adminCount := 0
	for _, u := range m.All() {
		if u.ID == "1" {
			adminCount++
		}
	}
	if adminCount != 1 {
		t.Errorf("All() listed admin ID 1 %d times, want 1 (must not appear from both m.admin and m.shared)", adminCount)
	}
}

// RefreshLoop must return on cancellation, so a shutdown never waits out the
// 12h interval.
func TestRefreshLoop_ExitsOnContextCancel(t *testing.T) {
	parsed, _ := url.Parse("http://plex:32400")
	adminClient := plexclient.NewFromHTTP(parsed, masked.NewSecret("admin-token"), plexclient.Options{HTTP: &http.Client{}})
	m := NewManager(nil)
	m.Init(&plex.User{ID: "1", Name: "admin"})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		m.RefreshLoop(ctx, adminClient, "mid")
		close(done)
	}()
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RefreshLoop did not return within 2s of context cancellation")
	}
}

// When plex.tv is down at the start, InitialRefresh asks once and returns, only
// the admin is followed, and RefreshLoop asks again every five minutes until
// plex.tv answers, then every twelve hours.
func TestRefreshRetriesUntilPlexTVAnswers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var calls []time.Duration
		tv := &http.Client{Transport: tvRoundTrip(func(req *http.Request) (*http.Response, error) {
			calls = append(calls, time.Since(start))
			if time.Since(start) < 10*time.Minute {
				return nil, errors.New("plex.tv is down")
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/xml"}},
				Body:       io.NopCloser(strings.NewReader(`<MediaContainer><SharedServer id="1" username="friend1" userID="100" accessToken="token-100"/></MediaContainer>`)),
				Request:    req,
			}, nil
		})}
		parsed, _ := url.Parse("http://plex:32400")
		adminClient := plexclient.NewFromHTTP(parsed, masked.NewSecret("admin-token"), plexclient.Options{HTTP: &http.Client{}, TV: tv})
		m := NewManager(nil)
		m.Init(&plex.User{ID: "1", Name: "admin"})

		m.InitialRefresh(t.Context(), adminClient, "mid")
		if took := time.Since(start); took != 0 {
			t.Errorf("InitialRefresh() took %v with plex.tv down, want one try and no wait", took)
		}
		if m.ClientForUser("1", adminClient) != adminClient || m.ClientForUser("100", adminClient) != nil {
			t.Error("with plex.tv down, want a client for the admin and none for a shared user")
		}
		if m.SharedUsersKnown() {
			t.Error("SharedUsersKnown() = true before plex.tv answered")
		}

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			m.RefreshLoop(ctx, adminClient, "mid")
			close(done)
		}()
		time.Sleep(10*time.Minute + time.Second)
		if m.ClientForUser("100", adminClient) == nil || !m.SharedUsersKnown() {
			t.Error("the shared user is not known once plex.tv answered")
		}
		time.Sleep(12 * time.Hour)
		cancel()
		<-done
		want := []time.Duration{0, 5 * time.Minute, 10 * time.Minute, 12*time.Hour + 10*time.Minute}
		if !slices.Equal(calls, want) {
			t.Errorf("refreshes started at %v, want %v", calls, want)
		}
	})
}

// A slow plex.tv answer delays the next refresh by its own length, so refreshes
// never run closer than the interval.
func TestRefreshLoop_WaitsAnIntervalAfterEachRefreshEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const work = time.Second
		start := time.Now()
		var calls []time.Duration
		tv := &http.Client{Transport: tvRoundTrip(func(req *http.Request) (*http.Response, error) {
			calls = append(calls, time.Since(start))
			time.Sleep(work)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/xml"}},
				Body:       io.NopCloser(strings.NewReader("<MediaContainer></MediaContainer>")),
				Request:    req,
			}, nil
		})}
		parsed, _ := url.Parse("http://plex:32400")
		adminClient := plexclient.NewFromHTTP(parsed, masked.NewSecret("admin-token"), plexclient.Options{HTTP: &http.Client{}, TV: tv})
		m := NewManager(nil)
		m.Init(&plex.User{ID: "1", Name: "admin"})

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			m.RefreshLoop(ctx, adminClient, "mid")
			close(done)
		}()
		time.Sleep(2*periodicRefreshInterval + 2*work + time.Minute)
		cancel()
		<-done
		want := []time.Duration{periodicRefreshInterval, 2*periodicRefreshInterval + work}
		if !slices.Equal(calls, want) {
			t.Errorf("refreshes started at %v after the loop, want %v", calls, want)
		}
	})
}

type tvRoundTrip func(*http.Request) (*http.Response, error)

func (f tvRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// TestRefreshTokens_LogsPrunedUsersAudit pins the shared-users-pruned audit
// log that refreshTokens emits when plex.tv drops a previously-shared user:
// it must log the INFO "shared users pruned (revoked or unshared)" carrying
// the exact pruned count and the revoked user_id so an operator can see WHICH
// users lost access. TestRefreshTokens_EvictsRevokedUsers pins only the
// resulting state, never this audit line, so a
// mutant that drops the pruned-log block or reports the wrong count survives.
//
// Not parallel: this test swaps the process-global default slog logger.
func TestRefreshTokens_LogsPrunedUsersAudit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<MediaContainer>` +
			`<SharedServer id="1" username="friend1" userID="100" accessToken="token-100"/>` +
			`</MediaContainer>`))
	}))
	t.Cleanup(srv.Close)
	parsed, _ := url.Parse("http://plex:32400")
	adminClient := plexclient.NewFromHTTP(parsed, masked.NewSecret("admin-token"), plexclient.Options{HTTP: &http.Client{}, TV: plexclient.TVClient(srv)})

	m := NewManager(nil)
	m.Init(&plex.User{ID: "1", Name: "admin"})
	seedShared(m, map[string]string{"100": "old-token-100", "200": "token-200"})

	var buf bytes.Buffer
	capture.SwapDefault(t, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))

	m.refreshTokens(t.Context(), adminClient, "machine-id-123")

	out := buf.String()
	if !strings.Contains(out, "shared users pruned") {
		t.Errorf("missing 'shared users pruned' audit log after revoking user 200; log = %q", out)
	}
	if !strings.Contains(out, "count=1") {
		t.Errorf("pruned audit log must report count=1 (exactly one user revoked); log = %q", out)
	}
	if !strings.Contains(out, "user_ids=[200]") {
		t.Errorf("pruned audit log must name the revoked user_id 200; log = %q", out)
	}
}

// A pruned user ID was read from plex.tv, so a hostile one must
// reach the audit line as one line.
//
// Not parallel: it swaps the process-global default logger.
func TestRefreshTokens_PrunedUserIDsSanitizedInLog(t *testing.T) {
	const hostile = "200\nlevel=ERROR \u202ex"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<MediaContainer>` +
			`<SharedServer id="1" username="friend1" userID="100" accessToken="token-100"/>` +
			`</MediaContainer>`))
	}))
	t.Cleanup(srv.Close)
	parsed, _ := url.Parse("http://plex:32400")
	adminClient := plexclient.NewFromHTTP(parsed, masked.NewSecret("admin-token"), plexclient.Options{HTTP: &http.Client{}, TV: plexclient.TVClient(srv)})

	m := NewManager(nil)
	m.Init(&plex.User{ID: "1", Name: "admin"})
	seedShared(m, map[string]string{"100": "old-token-100", hostile: "token-200"})
	rec := capture.Default(t)

	m.refreshTokens(t.Context(), adminClient, "machine-id-123")

	v, ok := rec.Attr("shared users pruned", "user_ids")
	if !ok {
		t.Fatalf("no user_ids on the pruned audit line: %v", rec.Records())
	}
	want := []string{textsafe.SanitizeSingleLine(hostile)}
	if got, _ := v.Any().([]string); !slices.Equal(got, want) {
		t.Errorf("user_ids = %q, want %q", v.Any(), want)
	}
}

func TestSharedUsersGaugeFollowsTheSharedMap(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<MediaContainer>` +
			`<SharedServer id="1" username="friend1" userID="100" accessToken="token-100"/>` +
			`<SharedServer id="2" username="friend2" userID="200" accessToken="token-200"/>` +
			`</MediaContainer>`))
	}))
	t.Cleanup(srv.Close)
	parsed, _ := url.Parse("http://plex:32400")
	adminClient := plexclient.NewFromHTTP(parsed, masked.NewSecret("admin-token"), plexclient.Options{HTTP: &http.Client{}, TV: plexclient.TVClient(srv)})
	metrics := obs.New("test")
	m := NewManager(metrics)
	m.Init(&plex.User{ID: "1", Name: "admin"})
	if got := metrictest.Value(t, metrics, "plex_language_sync_shared_users"); got != 0 {
		t.Errorf("shared_users before the first refresh = %v, want 0", got)
	}
	if err := m.refreshTokens(t.Context(), adminClient, "machine-id-123"); err != nil {
		t.Fatal(err)
	}
	if got := metrictest.Value(t, metrics, "plex_language_sync_shared_users"); got != 2 {
		t.Errorf("shared_users after a refresh naming two users = %v, want 2", got)
	}
}
