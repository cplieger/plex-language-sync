package plex

import (
	"bytes"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/httpclient/v2/certtest"
	"github.com/cplieger/go/outbound/httpclient"
	"github.com/cplieger/go/outbound/rest"
	"github.com/cplieger/go/slogx/capture"
	"github.com/cplieger/plexapi/v4"
)

// newClientForServer builds a Client whose requests to the Plex server go
// through hc, each tried once: the shape a test needs to aim a client at an
// httptest.Server. It is the in-package twin of
// testsupport/plexclient.NewFromHTTP, duplicated here because this file is
// `package plex`: importing the fixture package (which imports plex) would
// be an import cycle.
func newClientForServer(t *testing.T, baseURL *url.URL, token masked.Secret, hc *http.Client) *Client {
	t.Helper()
	api, err := plexapi.New(baseURL.String(), token, hc, httpclient.WithMaxAttempts(1))
	if err != nil {
		t.Fatalf("plexapi.New(%s): %v", baseURL, err)
	}
	return &Client{Client: api}
}

// newClientForTV builds a Client whose plex.tv (shared-server) lookups go
// through tv.
func newClientForTV(t *testing.T, baseURL *url.URL, token masked.Secret, tv *http.Client) *Client {
	t.Helper()
	c := newClientForServer(t, baseURL, token, http.DefaultClient)
	c.TVClient = tv
	return c
}

// newTestClient builds a Client pointed at an httptest server running the
// given handler. The server is torn down when the test ends. Shared across
// all client tests in this package.
func newTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return newClientForServer(t, u, masked.NewSecret("test-token"), srv.Client())
}

// captureSlog redirects the default slog logger to a buffer for the duration
// of fn and returns everything logged. Tests using it must NOT be parallel
// (they mutate the process-global default logger).
func captureSlog(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	capture.SwapDefault(t, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	fn()
	return buf.String()
}

// --- Tests: NewClient ---

func TestNewClient_HappyPath(t *testing.T) {
	t.Parallel()
	c, err := NewClient(Options{ServerURL: "http://plex:32400", Token: masked.NewSecret("tok")})
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	if c.BaseURL().Host != "plex:32400" {
		t.Errorf("baseURL.Host = %q, want plex:32400", c.BaseURL().Host)
	}
}

func TestNewClient_InvalidURL(t *testing.T) {
	t.Parallel()
	_, err := NewClient(Options{ServerURL: "://bad", Token: masked.NewSecret("tok")})
	if err == nil {
		t.Fatal("NewClient() with invalid URL should return error")
	}
}

func TestNewClient_BadScheme(t *testing.T) {
	t.Parallel()
	_, err := NewClient(Options{ServerURL: "ftp://plex:32400", Token: masked.NewSecret("tok")})
	if err == nil {
		t.Fatal("NewClient() with ftp scheme should return error")
	}
}

// TestNewClient_RefusedURLOmitsTheAddress pins that a PLEX_URL plexapi refuses
// yields an error naming the setting, and that neither it nor a log line
// carries the address or the token in it.
func TestNewClient_RefusedURLOmitsTheAddress(t *testing.T) {
	const token = "sentinel-url-token"
	for _, tc := range []struct{ name, url string }{
		{"token as the address", token},
		{"no host", "http://user:" + token + "@/?X-Plex-Token=" + token},
		{"port with no host", "http://:32400/?X-Plex-Token=" + token},
		{"unparseable", "http://[" + token},
		{"bad scheme", "ftp://plex:32400/?X-Plex-Token=" + token},
		{"token in the query", "http://plex:32400/?X-Plex-Token=" + token},
		{"password", "http://user:" + token + "@plex:32400"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			logged := captureSlog(t, func() {
				_, err = NewClient(Options{ServerURL: tc.url, Token: masked.NewSecret("tok")})
			})
			if !errors.Is(err, rest.ErrAddress) || !strings.HasPrefix(err.Error(), "invalid PLEX_URL: ") {
				t.Fatalf("NewClient(%q) error = %v, want rest.ErrAddress naming PLEX_URL", tc.url, err)
			}
			if all := err.Error() + logged; strings.Contains(all, token) {
				t.Errorf("error and log %q carry the address", all)
			}
		})
	}
}

func TestNewClient_RefusedTokenNamesTheSetting(t *testing.T) {
	t.Parallel()
	_, err := NewClient(Options{ServerURL: "http://plex:32400", Token: masked.NewSecret("sentinel token")})
	if !errors.Is(err, plexapi.ErrKey) || !strings.HasPrefix(err.Error(), "invalid PLEX_TOKEN: ") || strings.Contains(err.Error(), "sentinel") {
		t.Errorf("NewClient error = %v, want plexapi.ErrKey naming PLEX_TOKEN and not the token", err)
	}
}

// TestNewClient_CAWithoutCertsKeepsItsError pins that a PLEX_CA_CERT_PATH file
// holding no certificate reports that, not an invalid PLEX_URL.
func TestNewClient_CAWithoutCertsKeepsItsError(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := NewClient(Options{ServerURL: "https://plex:32400", Token: masked.NewSecret("tok"), CACertPath: path})
	if want := "setting PLEX_CA_CERT_PATH: its file cannot be used: no PEM certificate in it"; err == nil || err.Error() != want {
		t.Errorf("NewClient error = %v, want %q", err, want)
	}
}

// TestNewClient_CAReadErrorOmitsThePath pins that a PLEX_CA_CERT_PATH the app
// cannot read yields an error, and no log line, naming the setting and a
// reason but not the path, which a miswired setting can fill with the token.
func TestNewClient_CAReadErrorOmitsThePath(t *testing.T) {
	const token = "sentinel-ca-token"
	dir := filepath.Join(t.TempDir(), token)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(dir, "big.pem")
	if err := os.WriteFile(big, make([]byte, 1<<20+1), 0o600); err != nil {
		t.Fatal(err)
	}
	for path, reason := range map[string]string{
		token:                         "it is no path that begins with /",
		filepath.Join(dir, "missing"): "its file cannot be used: " + syscall.ENOENT.Error(),
		dir:                           "its file cannot be used: is not a regular file",
		big:                           "its file cannot be used: is larger than allowed",
	} {
		t.Run(reason, func(t *testing.T) {
			var err error
			logged := captureSlog(t, func() {
				_, err = NewClient(Options{ServerURL: "https://plex:32400", Token: masked.NewSecret("tok"), CACertPath: path})
			})
			if want := "setting PLEX_CA_CERT_PATH: " + reason; err == nil || err.Error() != want {
				t.Fatalf("NewClient(CACertPath %q) error = %v, want %q", path, err, want)
			}
			if _, ok := errors.AsType[*fs.PathError](err); ok {
				t.Errorf("error %q reaches a *fs.PathError, which names the path", err)
			}
			if strings.Contains(logged, token) {
				t.Errorf("log %q carries the path", logged)
			}
		})
	}
}

// --- Tests: ForToken ---

func TestForToken(t *testing.T) {
	t.Parallel()
	c, err := NewClient(Options{ServerURL: "http://plex:32400", Token: masked.NewSecret("admin-token")})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	u, err := c.ForToken(masked.NewSecret("user-token"))
	if err != nil {
		t.Fatalf("ForToken: %v", err)
	}
	if u.Token().Reveal() != "user-token" {
		t.Errorf("token = %q, want user-token", u.Token().Reveal())
	}
	if u.BaseURL().String() != c.BaseURL().String() {
		t.Error("ForToken must keep the same server base URL")
	}
	if u.transport != c.transport || u.TVClient != c.TVClient {
		t.Error("ForToken must keep the source client's transport and plex.tv client")
	}
	if c.Token().Reveal() != "admin-token" {
		t.Error("ForToken must not mutate the source client's token")
	}
	if _, err := c.ForToken(masked.Secret{}); !errors.Is(err, plexapi.ErrKey) {
		t.Errorf("ForToken(no token) error = %v, want plexapi.ErrKey", err)
	}
}

// --- Tests: NewClient CA pinning ---

func TestNewClient_CACert(t *testing.T) {
	t.Parallel()
	caPath := certtest.WriteSelfSignedCA(t)
	c, err := NewClient(Options{ServerURL: "https://plex:32400", Token: masked.NewSecret("test-token"), CACertPath: caPath})
	if err != nil {
		t.Fatalf("NewClient with CA path: %v", err)
	}
	if tls := c.BaseTransport().TLSClientConfig; tls == nil || tls.RootCAs == nil {
		t.Fatal("the transport trusts more than the pinned CA")
	}
}

// Serial (no t.Parallel): allocates a 10 MB body.
func TestEpisode_ResponseExceedingCapErrors(t *testing.T) {
	const capBytes = 10 << 20 // the library's per-response read cap
	oversized := bytes.Repeat([]byte("a"), capBytes+1)
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(oversized)
	})
	_, err := c.Episode(t.Context(), "1")
	if _, ok := errors.AsType[*httpclient.ResponseTooLargeError](err); !ok {
		t.Errorf("Episode() on an over-cap response = %v, want *httpclient.ResponseTooLargeError", err)
	}
}

// --- Tests: Episode / ShowEpisodes / SeasonEpisodes ---

func TestEpisode_InvalidRatingKey(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("handler should not be called for invalid rating key, got %s", r.URL.Path)
	})
	_, err := c.Episode(t.Context(), RatingKey("../etc/passwd"))
	if err == nil {
		t.Fatal("Episode() with non-numeric key should return error")
	}
}

// The library decodes the row carrying the asked key, so every answer that
// does not hold it is an unknown answer: this server did not answer for the
// key, which is not a claim the episode is gone.
func TestEpisode_AnswerWithoutTheAskedKey(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
	}{
		{"an envelope listing no row", `{"MediaContainer":{"Metadata":[]}}`},
		{"a row carrying another key", `{"MediaContainer":{"Metadata":[{"ratingKey":"999","title":"Other show"}]}}`},
		{"no envelope at all", `{}`},
		{"an empty body", ``},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tt.body))
			})
			ep, err := c.Episode(t.Context(), RatingKey("123"))
			if ep != nil {
				t.Errorf("Episode() = %+v, want no episode: the answer carried no row for key 123", ep)
			}
			if _, ok := errors.AsType[*rest.AnswerError](err); !ok {
				t.Errorf("Episode() error = %v, want *rest.AnswerError", err)
			}
		})
	}
}

func TestEpisode_HappyPath(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/library/metadata/456" {
			t.Errorf("path = %q, want /library/metadata/456", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[` +
			`{"ratingKey":"456","grandparentTitle":"Show","parentIndex":"2","index":"3","type":"episode"}` +
			`]}}`))
	})
	ep, err := c.Episode(t.Context(), RatingKey("456"))
	if err != nil {
		t.Fatalf("Episode() error = %v", err)
	}
	if ep.RatingKey != "456" || ep.SeasonNum() != 2 || ep.Num() != 3 {
		t.Errorf("episode = %+v, want rk=456 S02E03", ep)
	}
}

func TestShowEpisodes_InvalidKey(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(_ http.ResponseWriter, _ *http.Request) {
		t.Errorf("handler should not be called for invalid show key")
	})
	_, err := c.ShowEpisodes(t.Context(), RatingKey("abc"))
	if err == nil {
		t.Fatal("ShowEpisodes() with non-numeric key should return error")
	}
}

func TestShowEpisodes_HappyPath(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/library/metadata/42/allLeaves" {
			t.Errorf("path = %q, want /library/metadata/42/allLeaves", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[` +
			`{"ratingKey":"1","parentIndex":"1","index":"1","lastViewedAt":1767225600},` +
			`{"ratingKey":"2","parentIndex":"1","index":"2"}` +
			`]}}`))
	})
	eps, err := c.ShowEpisodes(t.Context(), RatingKey("42"))
	if err != nil {
		t.Fatalf("ShowEpisodes() error = %v", err)
	}
	if len(eps) != 2 {
		t.Fatalf("len(eps) = %d, want 2", len(eps))
	}
	if eps[0].LastViewedAt != 1767225600 || eps[1].LastViewedAt != 0 {
		t.Errorf("LastViewedAt = %d, %d, want 1767225600, 0 (absent key)", eps[0].LastViewedAt, eps[1].LastViewedAt)
	}
}

func TestSeasonEpisodes_HappyPath(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/library/metadata/10/children" {
			t.Errorf("path = %q, want /library/metadata/10/children", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[` +
			`{"ratingKey":"101","parentIndex":"2","index":"1"},` +
			`{"ratingKey":"102","parentIndex":"2","index":"2"}` +
			`]}}`))
	})
	eps, err := c.SeasonEpisodes(t.Context(), RatingKey("10"))
	if err != nil {
		t.Fatalf("SeasonEpisodes() error = %v", err)
	}
	if len(eps) != 2 {
		t.Errorf("len(eps) = %d, want 2", len(eps))
	}
}

func TestSeasonEpisodes_InvalidKey(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("handler should not be called for invalid season key")
	})
	_, err := c.SeasonEpisodes(t.Context(), RatingKey("abc"))
	if err == nil {
		t.Fatal("SeasonEpisodes() with non-numeric key should return error")
	}
}

func TestRecentlyAdded_HappyPath(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/library/sections/5/all" {
			t.Errorf("path = %q, want /library/sections/5/all", r.URL.Path)
		}
		q := r.URL.RawQuery
		if !strings.Contains(q, "type=4") {
			t.Errorf("query %q missing type=4", q)
		}
		if !strings.Contains(q, "addedAt") {
			t.Errorf("query %q missing addedAt filter", q)
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[` +
			`{"ratingKey":"200","parentIndex":"1","index":"1","type":"episode"}` +
			`]}}`))
	})
	eps, err := c.RecentlyAdded(t.Context(), RatingKey("5"), 1700000000)
	if err != nil {
		t.Fatalf("RecentlyAdded() error = %v", err)
	}
	if len(eps) != 1 || eps[0].RatingKey != "200" {
		t.Errorf("RecentlyAdded() = %+v, want 1 episode with key 200", eps)
	}
}

func TestRecentlyAdded_InvalidSectionKey(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("handler should not be called for invalid section key")
	})
	_, err := c.RecentlyAdded(t.Context(), RatingKey("abc"), 0)
	if err == nil {
		t.Fatal("RecentlyAdded() with non-numeric key should return error")
	}
}

// TestRecentlyAdded_FilterUsesSingleGTEOperator pins the addedAt>= filter to a
// single literal > operator. Plex silently ignores a doubled >> and returns the
// full unfiltered library, which overflowed the 10 MB read cap and caused a
// 14-day daily-failure outage on the sibling viewedAt>= path. The happy-path
// test only checks Contains(q, "addedAt"), which a >>= regression still passes.
func TestRecentlyAdded_FilterUsesSingleGTEOperator(t *testing.T) {
	t.Parallel()
	var gotQuery string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
	})
	if _, err := c.RecentlyAdded(t.Context(), RatingKey("5"), 1700000000); err != nil {
		t.Fatalf("RecentlyAdded() error = %v", err)
	}
	if !strings.Contains(gotQuery, "addedAt>=1700000000") {
		t.Errorf("query %q must contain single-operator addedAt>=1700000000", gotQuery)
	}
	if strings.Contains(gotQuery, "addedAt>>") {
		t.Errorf("query %q contains doubled >> operator; Plex silently ignores it and returns the full library", gotQuery)
	}
}

// --- Tests: ShowSections ---

func TestShowSections_FiltersNonShow(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"MediaContainer":{"Directory":[` +
			`{"key":"1","title":"Movies","type":"movie"},` +
			`{"key":"2","title":"TV","type":"show"},` +
			`{"key":"3","title":"Music","type":"artist"}` +
			`]}}`))
	})
	got, err := c.ShowSections(t.Context())
	if err != nil {
		t.Fatalf("ShowSections() error = %v", err)
	}
	if len(got) != 1 || got[0].Key != "2" {
		t.Errorf("ShowSections() = %+v, want only the TV show section", got)
	}
}

// --- Tests: ShowMetadata ---

// ShowMetadata returns *Show with the show's labels. The payload deliberately carries a field Show does NOT declare
// (ratingKey) — real Plex sends it, and the non-strict decoder must ignore
// it rather than fail.
func TestShowMetadata_DecodesShowResponse(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/library/metadata/42" {
			t.Errorf("path = %q, want /library/metadata/42", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"42","Label":[{"tag":"PLS_IGNORE"}]}]}}`))
	})
	show, err := c.ShowMetadata(t.Context(), RatingKey("42"))
	if err != nil {
		t.Fatalf("ShowMetadata() error = %v", err)
	}
	if len(show.Label) != 1 || show.Label[0].Tag != "PLS_IGNORE" {
		t.Errorf("show.Label = %+v, want [{Tag:PLS_IGNORE}]", show.Label)
	}
}

func TestShowMetadata_InvalidKey(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("handler should not be called for invalid key")
	})
	_, err := c.ShowMetadata(t.Context(), RatingKey("abc"))
	if err == nil {
		t.Fatal("ShowMetadata() with non-numeric key should return error")
	}
}

func TestShowMetadata_AnswerWithoutTheAskedKey(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
	}{
		{"an envelope listing no row", `{"MediaContainer":{"Metadata":[]}}`},
		{"a row carrying another key", `{"MediaContainer":{"Metadata":[{"ratingKey":"7","Label":[{"tag":"PLS_IGNORE"}]}]}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tt.body))
			})
			show, err := c.ShowMetadata(t.Context(), RatingKey("42"))
			if show != nil {
				t.Errorf("ShowMetadata() = %+v, want no show: the answer carried no row for key 42", show)
			}
			if _, ok := errors.AsType[*rest.AnswerError](err); !ok {
				t.Errorf("ShowMetadata() error = %v, want *rest.AnswerError", err)
			}
		})
	}
}

// --- Tests: UserFromSession ---

func TestUserFromSession_Match(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[` +
			`{"User":{"id":"7","title":"alice"},"Player":{"machineIdentifier":"mac-A"}},` +
			`{"User":{"id":"9","title":"bob"},"Player":{"machineIdentifier":"mac-B"}}` +
			`]}}`))
	})
	uid, uname, err := c.UserFromSession(t.Context(), "mac-B")
	if err != nil {
		t.Fatalf("UserFromSession() error = %v", err)
	}
	if uid != "9" || uname != "bob" {
		t.Errorf("got (%q,%q), want (9,bob)", uid, uname)
	}
}

func TestUserFromSession_NoMatch(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
	})
	_, _, err := c.UserFromSession(t.Context(), "mac-X")
	if err == nil {
		t.Fatal("UserFromSession() on no match should return error")
	}
	// The caller escalates a run of unreadable session lists and stays
	// quiet for a run of absences from one client, so it has to tell the
	// two apart by sentinel rather than by message text.
	if !errors.Is(err, ErrNoSessionForClient) {
		t.Errorf("UserFromSession() on a readable list with no match = %v, want it to match ErrNoSessionForClient; without the sentinel the caller reads an ordinary absence as the session list being unreadable and pages for it", err)
	}
}

func TestUserFromSession_ReadFailureIsNotAnAbsence(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	_, _, err := c.UserFromSession(t.Context(), "mac-X")
	if err == nil {
		t.Fatal("UserFromSession() should return an error when the session list cannot be read")
	}
	if errors.Is(err, ErrNoSessionForClient) {
		t.Errorf("a session list that could not be read = %v, but it matches ErrNoSessionForClient; that collapses the operator-actionable failure into the benign one and the stall signal then never reports a bad token", err)
	}
}

// --- Tests: Identity (embedded library method) ---

// TestIdentity_HappyPath pins the adapter wiring: the library's Identity
// is reachable through the embedded client (the app's former
// ServerIdentity pass-through was inlined away) and decodes into the
// aliased ServerIdentity shape main consumes.
func TestIdentity_HappyPath(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			t.Errorf("path = %q, want /", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{"friendlyName":"Plex","machineIdentifier":"abc","version":"1.40"}}`))
	})
	id, err := c.Identity(t.Context())
	if err != nil {
		t.Fatalf("Identity() error = %v", err)
	}
	if id.FriendlyName != "Plex" || id.MachineIdentifier != "abc" || id.Version != "1.40" {
		t.Errorf("identity = %+v", id)
	}
}

// --- Tests: LoggedUser ---

func TestLoggedUser_HappyPath(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/myplex/account":
			_, _ = w.Write([]byte(`{"username":"admin"}`))
		case "/accounts":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Account":[` +
				`{"name":"guest","id":2},` +
				`{"name":"admin","id":1}` +
				`]}}`))
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	})
	user, err := c.LoggedUser(t.Context())
	if err != nil {
		t.Fatalf("LoggedUser() error = %v", err)
	}
	if user.ID != "1" || user.Name != "admin" {
		t.Errorf("LoggedUser() = %+v, want ID=1 Name=admin", user)
	}
}

func TestLoggedUser_AdminNotFound(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/myplex/account":
			_, _ = w.Write([]byte(`{"username":"missing-user"}`))
		case "/accounts":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Account":[` +
				`{"name":"other","id":99}` +
				`]}}`))
		}
	})
	_, err := c.LoggedUser(t.Context())
	if err == nil {
		t.Fatal("LoggedUser() should fail when admin not in system accounts")
	}
}

func TestLoggedUser_AccountFetchError(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/myplex/account" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	})
	_, err := c.LoggedUser(t.Context())
	if err == nil {
		t.Fatal("LoggedUser() should fail on account fetch error")
	}
}

func TestLoggedUser_SystemAccountsFetchError(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/myplex/account":
			_, _ = w.Write([]byte(`{"username":"admin"}`))
		case "/accounts":
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	_, err := c.LoggedUser(t.Context())
	if err == nil {
		t.Fatal("LoggedUser() should fail on system accounts fetch error")
	}
}

// --- Tests: History (viewedAt>= query contract) ---

func TestHistory_HappyPath(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/status/sessions/history/all" {
			t.Errorf("path = %q, want /status/sessions/history/all", r.URL.Path)
		}
		// The query must use viewedAt>= (single >) not viewedAt>>= (double >).
		// A prior bug used double > which Plex silently ignores, returning
		// the full unfiltered history and overflowing the 10 MB read cap.
		q := r.URL.RawQuery
		if !strings.Contains(q, "viewedAt>=1700000000") {
			t.Errorf("query %q missing correct viewedAt>= filter", q)
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[` +
			`{"ratingKey":"300","type":"episode","accountID":"1","librarySectionID":"2","librarySectionTitle":"TV"}` +
			`]}}`))
	})
	items, err := c.History(t.Context(), 1700000000)
	if err != nil {
		t.Fatalf("History() error = %v", err)
	}
	if len(items) != 1 || items[0].RatingKey != "300" {
		t.Errorf("History() = %+v, want 1 item with key 300", items)
	}
}

func TestHistory_EmptyResult(t *testing.T) {
	t.Parallel()
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
	})
	items, err := c.History(t.Context(), 1700000000)
	if err != nil {
		t.Fatalf("History() error = %v", err)
	}
	if len(items) != 0 {
		t.Errorf("History() = %+v, want empty", items)
	}
}

// --- Tests: SetAudioStream / SetSubtitleStream / DisableSubtitles ---

func TestSetAudioStream_PUTPath(t *testing.T) {
	t.Parallel()
	var gotPath, gotMethod string
	c := newTestClient(t, func(_ http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path + "?" + r.URL.RawQuery
		gotMethod = r.Method
	})
	if err := c.SetAudioStream(t.Context(), plexapi.StreamSelection{PartID: 100, StreamID: 200}); err != nil {
		t.Fatalf("SetAudioStream() error = %v", err)
	}
	if gotMethod != http.MethodPut {
		t.Errorf("method = %q, want PUT", gotMethod)
	}
	want := "/library/parts/100?allParts=1&audioStreamID=200"
	if gotPath != want {
		t.Errorf("path = %q, want %q", gotPath, want)
	}
}

// TestSetSubtitleStream_PUTPath mirrors TestSetAudioStream_PUTPath for the
// subtitle setter, which had no direct test (0% coverage). It pins the PUT
// method and the subtitleStreamID + allParts=1 query contract.
func TestSetSubtitleStream_PUTPath(t *testing.T) {
	t.Parallel()
	var gotPath, gotMethod string
	c := newTestClient(t, func(_ http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path + "?" + r.URL.RawQuery
		gotMethod = r.Method
	})
	if err := c.SetSubtitleStream(t.Context(), plexapi.StreamSelection{PartID: 100, StreamID: 200}); err != nil {
		t.Fatalf("SetSubtitleStream() error = %v", err)
	}
	if gotMethod != http.MethodPut {
		t.Errorf("method = %q, want PUT", gotMethod)
	}
	want := "/library/parts/100?allParts=1&subtitleStreamID=200"
	if gotPath != want {
		t.Errorf("path = %q, want %q", gotPath, want)
	}
}

func TestDisableSubtitles_UsesStreamID0(t *testing.T) {
	t.Parallel()
	var gotPath string
	c := newTestClient(t, func(_ http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path + "?" + r.URL.RawQuery
	})
	if err := c.DisableSubtitles(t.Context(), 100); err != nil {
		t.Fatalf("DisableSubtitles() error = %v", err)
	}
	want := "/library/parts/100?allParts=1&subtitleStreamID=0"
	if gotPath != want {
		t.Errorf("path = %q, want %q", gotPath, want)
	}
}

// plexTVRewriteTransport redirects the hardcoded https://plex.tv/... request in
// SharedUserTokens to a local httptest server. It rewrites scheme+host on
// every request; the client carrying it is injected per Client, so these
// tests need no process-global swap and stay parallel-safe.
type plexTVRewriteTransport struct {
	base http.RoundTripper
	host string
}

func (rt plexTVRewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.URL.Scheme = "http"
	req.URL.Host = rt.host
	return rt.base.RoundTrip(req)
}

// TestSharedUserTokens exercises the plex.tv shared_servers call: a
// host-rewriting transport points the hardcoded plex.tv URL at a local server,
// injected on the Client itself (Options.TVClient) rather than swapped into a
// package global, so this test and its subtests run parallel.
func TestSharedUserTokens(t *testing.T) {
	t.Parallel()

	newTVClient := func(t *testing.T, h http.HandlerFunc) *Client {
		t.Helper()
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		u, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		tv := &http.Client{Transport: plexTVRewriteTransport{http.DefaultTransport, u.Host}}
		base, _ := url.Parse("http://plex.local:32400")
		return newClientForTV(t, base, masked.NewSecret("admin-token"), tv)
	}

	t.Run("happy path parses servers and sends auth", func(t *testing.T) {
		t.Parallel()

		var gotToken, gotAccept, gotReqURI string
		c := newTVClient(t, func(w http.ResponseWriter, r *http.Request) {
			gotToken = r.Header.Get("X-Plex-Token")
			gotAccept = r.Header.Get("Accept")
			gotReqURI = r.RequestURI
			_, _ = w.Write([]byte(`<MediaContainer>` +
				`<SharedServer userID="1" username="alice" accessToken="tok-a"/>` +
				`<SharedServer userID="2" username="bob" accessToken="tok-b"/>` +
				`</MediaContainer>`))
		})
		servers, err := c.SharedUserTokens(t.Context(), "machine/../id")
		if err != nil {
			t.Fatalf("SharedUserTokens() error = %v", err)
		}
		if len(servers) != 2 || servers[0].AccessToken.Reveal() != "tok-a" || servers[1].UserID != "2" {
			t.Errorf("servers = %+v, want 2 parsed entries", servers)
		}
		if gotToken != "admin-token" {
			t.Errorf("X-Plex-Token = %q, want admin-token", gotToken)
		}
		if gotAccept != "application/xml" {
			t.Errorf("Accept = %q, want application/xml", gotAccept)
		}
		if !strings.Contains(gotReqURI, "machine%2F..%2Fid") {
			t.Errorf("RequestURI %q must contain PathEscaped machineIdentifier machine%%2F..%%2Fid", gotReqURI)
		}
	})

	t.Run("non-200 status returns error", func(t *testing.T) {
		t.Parallel()

		c := newTVClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		})
		if _, err := c.SharedUserTokens(t.Context(), "abc"); err == nil {
			t.Error("SharedUserTokens() on 502 should return error")
		}
	})

	t.Run("malformed XML returns error", func(t *testing.T) {
		t.Parallel()

		c := newTVClient(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`<MediaContainer><SharedServer`))
		})
		if _, err := c.SharedUserTokens(t.Context(), "abc"); err == nil {
			t.Error("SharedUserTokens() on malformed XML should return error")
		}
	})
}

// Serial (no t.Parallel): allocates a 10 MB body. The four *Cap* tests in this
// file stay serial so their buffers do not stack up concurrently — the reason is
// memory, not a shared global.
func TestSharedUserTokens_ResponseExceedingCapErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("a"), (10<<20)+1))
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	tv := &http.Client{Transport: plexTVRewriteTransport{http.DefaultTransport, u.Host}}
	base, _ := url.Parse("http://plex.local:32400")
	c := newClientForTV(t, base, masked.NewSecret("admin-token"), tv)

	_, stErr := c.SharedUserTokens(t.Context(), "machine-id")
	if stErr == nil {
		t.Fatal("SharedUserTokens() on an over-cap response must return an error")
	}
	if _, ok := errors.AsType[*httpclient.ResponseTooLargeError](stErr); !ok {
		t.Errorf("SharedUserTokens() error = %v, want *httpclient.ResponseTooLargeError", stErr)
	}
}

func TestSharedUserTokens_EmptyBodyReturnsNoServers(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	tv := &http.Client{Transport: plexTVRewriteTransport{http.DefaultTransport, u.Host}}
	base, _ := url.Parse("http://plex.local:32400")
	c := newClientForTV(t, base, masked.NewSecret("admin-token"), tv)

	servers, stErr := c.SharedUserTokens(t.Context(), "machine-id")
	if stErr != nil {
		t.Fatalf("SharedUserTokens() on an empty body must not error, got %v", stErr)
	}
	if servers != nil {
		t.Errorf("SharedUserTokens() on an empty body = %+v, want nil (zero shared servers)", servers)
	}
}

// maxResponseBodyTest mirrors the library's per-response read cap.
const maxResponseBodyTest = 10 << 20

// xmlCommentPadding returns exactly n bytes of XML comment padding, split so no
// single comment approaches plexapi's per-token bound (16 KiB for the plex.tv
// shared-servers limits). Sizing is derived rather than hardcoded so a change to
// the read cap does not silently reintroduce an over-long comment.
func xmlCommentPadding(t *testing.T, n int) []byte {
	t.Helper()
	const payloadMax = 8 << 10 // comfortably under the 16 KiB token bound
	overhead := len("<!--") + len("-->")
	if n < overhead {
		t.Fatalf("test setup: %d bytes cannot hold an XML comment (%d of overhead)", n, overhead)
	}
	blocks := (n + payloadMax + overhead - 1) / (payloadMax + overhead)
	payload := n - blocks*overhead
	out := make([]byte, 0, n)
	// Spread the payload evenly; the divisor shrinks each pass so integer
	// truncation lands the remainder in the final comments rather than dropping it.
	for remaining := blocks; remaining > 0; remaining-- {
		size := payload / remaining
		payload -= size
		out = append(out, "<!--"...)
		out = append(out, bytes.Repeat([]byte("a"), size)...)
		out = append(out, "-->"...)
	}
	if len(out) != n {
		t.Fatalf("test setup: padding len = %d, want exactly %d", len(out), n)
	}
	return out
}

// TestSharedUserTokens_AcceptsResponseExactlyAtCap is the boundary companion to
// TestSharedUserTokens_ResponseExceedingCapErrors. The plex.tv read cap is a
// strict > comparison, so a body of exactly
// maxResponseBodyTest bytes must be parsed, not rejected.
//
// The padding is split across many comments rather than one 10 MB comment:
// plexapi runs an xmlx preflight over this response before encoding/xml sees it,
// and that preflight bounds each token (16 KiB for the shared-servers limits).
// A single cap-sized comment is valid XML but not a plausible plex.tv response,
// and the preflight rightly refuses it — which would make this test assert the
// preflight rather than the read cap it exists to pin.
//
// Serial (no t.Parallel): allocates a 10 MB body — the reason is memory, not a
// shared global.
func TestSharedUserTokens_AcceptsResponseExactlyAtCap(t *testing.T) {
	const prefix = `<MediaContainer>`
	const suffix = `</MediaContainer>`
	body := make([]byte, 0, maxResponseBodyTest)
	body = append(body, prefix...)
	body = append(body, xmlCommentPadding(t, maxResponseBodyTest-len(prefix)-len(suffix))...)
	body = append(body, suffix...)
	if len(body) != maxResponseBodyTest {
		t.Fatalf("test setup: body len = %d, want exactly %d", len(body), maxResponseBodyTest)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	tv := &http.Client{Transport: plexTVRewriteTransport{http.DefaultTransport, u.Host}}
	base, _ := url.Parse("http://plex.local:32400")
	c := newClientForTV(t, base, masked.NewSecret("admin-token"), tv)

	servers, stErr := c.SharedUserTokens(t.Context(), "machine-id")
	if stErr != nil {
		t.Fatalf("SharedUserTokens() on a body exactly at the cap = %v, want nil (exact-cap must be accepted)", stErr)
	}
	if len(servers) != 0 {
		t.Errorf("SharedUserTokens() = %d servers, want 0 (comment-only MediaContainer)", len(servers))
	}
}
