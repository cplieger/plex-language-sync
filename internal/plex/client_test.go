package plex

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/httpclient/v2/certtest"
	"github.com/cplieger/plexapi/v4"
	"github.com/cplieger/plexapi/v4/plextest"
)

// newFakeClient is a fake Plex server and an owner's client of it.
func newFakeClient(t *testing.T) (*plextest.Server, *Client) {
	t.Helper()
	s := plextest.New(t)
	api, err := plexapi.New("http://plex.test", masked.NewSecret(plextest.Token),
		plexapi.WithHTTPClient(&http.Client{Transport: s.Transport()}))
	if err != nil {
		t.Fatal(err)
	}
	return s, &Client{Client: api}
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
// yields an error, and no log line, carrying the address or the token in it.
func TestNewClient_RefusedURLOmitsTheAddress(t *testing.T) {
	const token = "sentinel-url-token"
	for _, tc := range []struct{ name, url, says string }{
		{"token as the address", token, "in full"},
		{"login in the address", "http://user:" + token + "@plex:32400", "PLEX_TOKEN alone"},
		{"query", "http://plex:32400/?X-Plex-Token=" + token, "a ? or a #"},
		{"port with no host", "http://:32400/" + token, "host"},
		{"unparseable", "http://[" + token, "in full"},
		{"bad scheme", "ftp://plex:32400/" + token, "http://"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			logged := captureSlog(t, func() {
				_, err = NewClient(Options{ServerURL: tc.url, Token: masked.NewSecret("tok")})
			})
			if !errors.Is(err, errInvalidServerURL) {
				t.Fatalf("NewClient(%q) error = %v, want errInvalidServerURL", tc.url, err)
			}
			if msg := err.Error(); !strings.Contains(msg, "PLEX_URL") || !strings.Contains(msg, tc.says) {
				t.Errorf("NewClient(%q) error = %q, want PLEX_URL and %q in it", tc.url, msg, tc.says)
			}
			if all := err.Error() + logged; strings.Contains(all, token) {
				t.Errorf("error and log %q carry the address", all)
			}
		})
	}
}

// TestNewClient_RefusedTokenNamesItsSetting pins that a token no request can
// carry is told as PLEX_TOKEN, not as the address, and never shown.
func TestNewClient_RefusedTokenNamesItsSetting(t *testing.T) {
	for _, token := range []string{"", "sentinel token", "sentinel\ntoken"} {
		t.Run(fmt.Sprintf("%q", token), func(t *testing.T) {
			var err error
			logged := captureSlog(t, func() {
				_, err = NewClient(Options{ServerURL: "http://plex:32400", Token: masked.NewSecret(token)})
			})
			if err == nil || errors.Is(err, errInvalidServerURL) {
				t.Fatalf("NewClient error = %v, want one about the token", err)
			}
			if msg := err.Error(); !strings.HasPrefix(msg, "invalid PLEX_TOKEN: ") || !strings.Contains(msg, "it is empty, or it holds a space") {
				t.Errorf("NewClient error = %q, want PLEX_TOKEN and the reason", msg)
			}
			if all := err.Error() + logged; strings.Contains(all, "sentinel") {
				t.Errorf("error and log %q carry the token", all)
			}
		})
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
	if !errors.Is(err, httpclient.ErrNoCertsInPEM) || errors.Is(err, errInvalidServerURL) {
		t.Fatalf("NewClient error = %v, want httpclient.ErrNoCertsInPEM", err)
	}
	if want := "PLEX_CA_CERT_PATH: the CA file holds no PEM certificate"; err.Error() != want {
		t.Errorf("NewClient error = %q, want %q", err, want)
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
		token:                         "the CA file path is not a valid absolute path",
		filepath.Join(dir, "missing"): "cannot read the CA file: " + syscall.ENOENT.Error(),
		dir:                           "the CA file is not a regular file",
		big:                           "the CA file is larger than 1 MiB",
	} {
		t.Run(reason, func(t *testing.T) {
			var err error
			logged := captureSlog(t, func() {
				_, err = NewClient(Options{ServerURL: "https://plex:32400", Token: masked.NewSecret("tok"), CACertPath: path})
			})
			if want := "PLEX_CA_CERT_PATH: " + reason; err == nil || err.Error() != want {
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
	u := c.ForToken(masked.NewSecret("user-token"))
	if u.Token().Reveal() != "user-token" {
		t.Errorf("token = %q, want user-token", u.Token().Reveal())
	}
	if u.BaseURL().String() != c.BaseURL().String() {
		t.Error("ForToken must keep the same server base URL")
	}
	// Pool sharing itself is the library's pinned ForToken contract
	// (plexapi's own white-box test); observable here: the derivation
	// keeps the hardened base transport.
	if u.BaseTransport() == nil {
		t.Error("ForToken derivation lost the hardened base transport")
	}
	if c.Token().Reveal() != "admin-token" {
		t.Error("ForToken must not mutate the source client's token")
	}
}

// --- Tests: NewClient CA pinning ---

// The per-user write path keeps the trust anchor of PLEX_CA_CERT_PATH: a server
// with a certificate of that CA is reached, one of another CA is not.
func TestNewClient_CACert(t *testing.T) {
	t.Parallel()
	ca := certtest.NewCA(t)
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caPath, ca.PEM(), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		signer *certtest.CA
		want   bool
	}{
		"signed by the CA":  {ca, true},
		"signed by another": {certtest.NewCA(t), false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Plex-Token") != "other" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = w.Write([]byte(`{"MediaContainer":{"machineIdentifier":"m1","version":"1"}}`))
			}))
			srv.Config.ErrorLog = log.New(io.Discard, "", 0)
			srv.TLS = &tls.Config{Certificates: []tls.Certificate{tc.signer.Issue(t, nil).TLSCertificate()}}
			srv.StartTLS()
			defer srv.Close()
			c, err := NewClient(Options{ServerURL: srv.URL, Token: masked.NewSecret("admin"), CACertPath: caPath})
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.ForToken(masked.NewSecret("other")).Identity(t.Context())
			if (err == nil) != tc.want {
				t.Errorf("a request of the other user: error = %v, want one: %t", err, !tc.want)
			}
			if !tc.want && httpclient.CauseOf(err) != httpclient.CauseTLS {
				t.Errorf("cause = %v, want TLS", httpclient.CauseOf(err))
			}
		})
	}
}

func TestGetWithNoResultIgnoresTheBody(t *testing.T) {
	t.Parallel()
	s, c := newFakeClient(t)
	s.Answer("GET /do-something", plextest.Answer{Body: "not json"})
	if err := c.Get(t.Context(), "/do-something", nil); err != nil {
		t.Errorf("Get() with a nil result = %v, want the body ignored", err)
	}
}

// --- Tests: Episode / ShowEpisodes / SeasonEpisodes / RecentlyAdded ---

func TestEpisode_HappyPath(t *testing.T) {
	t.Parallel()
	s, c := newFakeClient(t)
	s.SetItems("1", plexapi.Item{RatingKey: "456", GrandparentTitle: "Show", ParentIndex: 2, Index: 3, Type: TypeEpisode})
	ep, err := c.Episode(t.Context(), RatingKey("456"))
	if err != nil {
		t.Fatalf("Episode() error = %v", err)
	}
	if ep.RatingKey != "456" || ep.SeasonNum() != 2 || ep.Num() != 3 {
		t.Errorf("episode = %+v, want rk=456 S02E03", ep)
	}
}

func TestShowEpisodes_HappyPath(t *testing.T) {
	t.Parallel()
	s, c := newFakeClient(t)
	s.Answer("GET /library/metadata/42/allLeaves", plextest.Answer{Body: `{"MediaContainer":{"Metadata":[` +
		`{"ratingKey":"1","parentIndex":"1","index":"1","lastViewedAt":1767225600},` +
		`{"ratingKey":"2","parentIndex":"1","index":"2"}` +
		`]}}`})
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
	s, c := newFakeClient(t)
	s.Answer("GET /library/metadata/10/children", plextest.Answer{Body: `{"MediaContainer":{"Metadata":[` +
		`{"ratingKey":"101","parentIndex":"2","index":"1"},` +
		`{"ratingKey":"102","parentIndex":"2","index":"2"}` +
		`]}}`})
	eps, err := c.SeasonEpisodes(t.Context(), RatingKey("10"))
	if err != nil {
		t.Fatalf("SeasonEpisodes() error = %v", err)
	}
	if len(eps) != 2 {
		t.Errorf("len(eps) = %d, want 2", len(eps))
	}
}

func TestRecentlyAdded_ListsEpisodesSinceTheBound(t *testing.T) {
	t.Parallel()
	s, c := newFakeClient(t)
	s.SetSections(plexapi.Section{Key: "5", Type: plexapi.SectionTypeShow})
	s.SetItems("5",
		plexapi.Item{RatingKey: "200", Type: TypeEpisode, AddedAt: 1700000000},
		plexapi.Item{RatingKey: "199", Type: TypeEpisode, AddedAt: 1699999999},
		plexapi.Item{RatingKey: "100", Type: "show", AddedAt: 1700000001},
	)
	eps, err := c.RecentlyAdded(t.Context(), RatingKey("5"), 1700000000)
	if err != nil {
		t.Fatalf("RecentlyAdded() error = %v", err)
	}
	if len(eps) != 1 || eps[0].RatingKey != "200" {
		t.Errorf("RecentlyAdded() = %+v, want only the episode added at the bound", eps)
	}
}

func TestListings_InvalidKeySendsNothing(t *testing.T) {
	t.Parallel()
	for name, call := range map[string]func(c *Client) error{
		"ShowEpisodes":   func(c *Client) error { _, err := c.ShowEpisodes(t.Context(), "abc"); return err },
		"SeasonEpisodes": func(c *Client) error { _, err := c.SeasonEpisodes(t.Context(), "abc"); return err },
		"RecentlyAdded":  func(c *Client) error { _, err := c.RecentlyAdded(t.Context(), "abc", 0); return err },
	} {
		t.Run(name, func(t *testing.T) {
			s, c := newFakeClient(t)
			if err := call(c); err == nil {
				t.Errorf("%s(abc) = nil error, want the key refused", name)
			}
			if got := s.Requests(); len(got) != 0 {
				t.Errorf("requests = %q, want none", got)
			}
		})
	}
}

// --- Tests: ShowSections ---

func TestShowSections_FiltersNonShow(t *testing.T) {
	t.Parallel()
	s, c := newFakeClient(t)
	s.SetSections(
		plexapi.Section{Key: "1", Title: "Movies", Type: plexapi.SectionTypeMovie},
		plexapi.Section{Key: "2", Title: "TV", Type: plexapi.SectionTypeShow},
		plexapi.Section{Key: "3", Title: "Music", Type: "artist"},
	)
	got, err := c.ShowSections(t.Context())
	if err != nil {
		t.Fatalf("ShowSections() error = %v", err)
	}
	if len(got) != 1 || got[0].Key != "2" {
		t.Errorf("ShowSections() = %+v, want only the TV show section", got)
	}
}

// --- Tests: ShowMetadata ---

func TestShowMetadata_DecodesShowResponse(t *testing.T) {
	t.Parallel()
	s, c := newFakeClient(t)
	s.SetItems("1", plexapi.Item{RatingKey: "42", Type: "show", Label: []plexapi.Label{{Tag: "PLS_IGNORE"}}})
	show, err := c.ShowMetadata(t.Context(), RatingKey("42"))
	if err != nil {
		t.Fatalf("ShowMetadata() error = %v", err)
	}
	if len(show.Label) != 1 || show.Label[0].Tag != "PLS_IGNORE" {
		t.Errorf("show.Label = %+v, want [{Tag:PLS_IGNORE}]", show.Label)
	}
}

// --- Tests: UserFromSession ---

func TestUserFromSession_Match(t *testing.T) {
	t.Parallel()
	s, c := newFakeClient(t)
	s.SetSessions(
		plexapi.Item{User: &plexapi.SessionUser{ID: 7, Title: "alice"}, Player: &plexapi.Player{MachineIdentifier: "mac-A"}},
		plexapi.Item{User: &plexapi.SessionUser{ID: 9, Title: "bob"}, Player: &plexapi.Player{MachineIdentifier: "mac-B"}},
	)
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
	_, c := newFakeClient(t)
	_, _, err := c.UserFromSession(t.Context(), "mac-X")
	// The caller escalates a run of unreadable session lists and stays
	// quiet for a run of absences from one client, so it has to tell the
	// two apart by sentinel rather than by message text.
	if !errors.Is(err, ErrNoSessionForClient) {
		t.Errorf("UserFromSession() on a readable list with no match = %v, want it to match ErrNoSessionForClient; without the sentinel the caller reads an ordinary absence as the session list being unreadable and pages for it", err)
	}
}

func TestUserFromSession_ReadFailureIsNotAnAbsence(t *testing.T) {
	t.Parallel()
	s, c := newFakeClient(t)
	s.Answer("GET /status/sessions", plextest.Answer{Status: http.StatusUnauthorized})
	_, _, err := c.UserFromSession(t.Context(), "mac-X")
	if err == nil {
		t.Fatal("UserFromSession() should return an error when the session list cannot be read")
	}
	if errors.Is(err, ErrNoSessionForClient) {
		t.Errorf("a session list that could not be read = %v, but it matches ErrNoSessionForClient; that collapses the operator-actionable failure into the benign one and the stall signal then never reports a bad token", err)
	}
}

// --- Tests: LoggedUser ---

func TestLoggedUser_HappyPath(t *testing.T) {
	t.Parallel()
	s, c := newFakeClient(t)
	s.Answer("GET /accounts", plextest.Answer{Body: `{"MediaContainer":{"Account":[` +
		`{"name":"guest","id":2},` +
		`{"name":"admin","id":1}` +
		`]}}`})
	user, err := c.LoggedUser(t.Context())
	if err != nil {
		t.Fatalf("LoggedUser() error = %v", err)
	}
	if user.ID != "1" || user.Name != "admin" {
		t.Errorf("LoggedUser() = %+v, want ID=1 Name=admin", user)
	}
}

func TestLoggedUser_AccountsFetchError(t *testing.T) {
	t.Parallel()
	s, c := newFakeClient(t)
	s.Answer("GET /accounts", plextest.Answer{Status: http.StatusInternalServerError})
	if user, err := c.LoggedUser(t.Context()); err == nil {
		t.Errorf("LoggedUser() on a 500 = %+v, want an error", user)
	}
}

// --- Tests: History ---

func TestHistory_DecodesTheItemShape(t *testing.T) {
	t.Parallel()
	s, c := newFakeClient(t)
	s.Answer("GET /status/sessions/history/all?*", plextest.Answer{Body: `{"MediaContainer":{"Metadata":[` +
		`{"ratingKey":"300","type":"episode","accountID":"1","librarySectionID":"2","librarySectionTitle":"TV"}` +
		`]}}`})
	items, err := c.History(t.Context(), 1700000000)
	if err != nil {
		t.Fatalf("History() error = %v", err)
	}
	want := HistoryItem{RatingKey: "300", Type: TypeEpisode, LibraryTitle: "TV", AccountID: 1}
	if len(items) != 1 || items[0] != want {
		t.Errorf("History() = %+v, want %+v", items, want)
	}
}

func TestHistory_ListsPlaysSinceTheBound(t *testing.T) {
	t.Parallel()
	s, c := newFakeClient(t)
	s.SetHistory(
		plexapi.HistoryEntry{RatingKey: "300", ViewedAt: 1700000000, AccountID: 1},
		plexapi.HistoryEntry{RatingKey: "299", ViewedAt: 1699999999, AccountID: 1},
	)
	items, err := c.History(t.Context(), 1700000000)
	if err != nil {
		t.Fatalf("History() error = %v", err)
	}
	if len(items) != 1 || items[0].RatingKey != "300" {
		t.Errorf("History() = %+v, want only the play at the bound", items)
	}
}

// --- Tests: SharedUserTokens ---

// plexTVRewriteTransport sends a request for https://plex.tv to host.
type plexTVRewriteTransport struct {
	base http.RoundTripper
	host string
}

func (rt plexTVRewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req.URL.Scheme = "http"
	req.URL.Host = rt.host
	return rt.base.RoundTrip(req)
}

// newTVClient is a client with token "admin-token" whose plex.tv is h.
func newTVClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := NewClient(Options{
		ServerURL: "http://plex.local:32400",
		Token:     masked.NewSecret("admin-token"),
		TVClient:  &http.Client{Transport: plexTVRewriteTransport{http.DefaultTransport, srv.Listener.Addr().String()}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSharedUserTokens_AsksPlexTVWithTheClientsToken(t *testing.T) {
	t.Parallel()
	var gotToken, gotPath string
	c := newTVClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotToken, gotPath = r.Header.Get("X-Plex-Token"), r.URL.Path
		_, _ = w.Write([]byte(`<MediaContainer>` +
			`<SharedServer userID="1" username="alice" accessToken="tok-a"/>` +
			`<SharedServer userID="2" username="bob" accessToken="tok-b"/>` +
			`</MediaContainer>`))
	})
	servers, err := c.SharedUserTokens(t.Context(), "machine-id")
	if err != nil {
		t.Fatalf("SharedUserTokens() error = %v", err)
	}
	if len(servers) != 2 || servers[0].AccessToken.Reveal() != "tok-a" || servers[1].UserID != "2" {
		t.Errorf("servers = %+v, want 2 parsed entries", servers)
	}
	if gotToken != "admin-token" {
		t.Errorf("X-Plex-Token = %q, want admin-token", gotToken)
	}
	if want := "/api/servers/machine-id/shared_servers"; gotPath != want {
		t.Errorf("path = %q, want %q", gotPath, want)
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

// The plex.tv read cap is a strict > comparison, so a body of exactly the cap
// is parsed. The padding is split across comments because plexapi bounds each
// token of this answer at 16 KiB. Not parallel: it allocates 10 MiB.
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
	c := newTVClient(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) })

	servers, err := c.SharedUserTokens(t.Context(), "machine-id")
	if err != nil {
		t.Fatalf("SharedUserTokens() on a body exactly at the cap = %v, want nil (exact-cap must be accepted)", err)
	}
	if len(servers) != 0 {
		t.Errorf("SharedUserTokens() = %d servers, want 0 (comment-only MediaContainer)", len(servers))
	}
}
