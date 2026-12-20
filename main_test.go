// The main package's tests cover what only the composition root owns:
// configuration loading and its env helpers, the scheduler interval
// parser, and the notifyAdapter's trigger gates and play dispatch. Every
// collaborator run() wires has its own suite under internal/, so there is
// no TestRun.

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/envx/v3"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/masked"
	"github.com/cplieger/go/slogx/capture"
	"github.com/cplieger/langtag/v3"
	"github.com/cplieger/plex-language-sync/internal/cache"
	"github.com/cplieger/plex-language-sync/internal/ignore"
	"github.com/cplieger/plex-language-sync/internal/notify"
	"github.com/cplieger/plex-language-sync/internal/plex"
	"github.com/cplieger/plex-language-sync/internal/streams"
	"github.com/cplieger/plex-language-sync/internal/testsupport/plexclient"
	"github.com/cplieger/plex-language-sync/internal/tracksync"
	"github.com/cplieger/plex-language-sync/internal/users"
	"github.com/cplieger/plexapi/v4"
)

// ---------------------------------------------------------------------------
// envBool / envOr / splitTrim
// ---------------------------------------------------------------------------

func TestSplitTrim(t *testing.T) {
	got := splitTrim(" foo , bar , , baz ")
	if len(got) != 3 || got[0] != "foo" || got[1] != "bar" || got[2] != "baz" {
		t.Errorf("splitTrim = %v, want [foo bar baz]", got)
	}
}

func TestSplitTrimEdgeCases(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{"empty", "", []string{}},
		{"whitespace only", "   ", []string{}},
		{"single element", "foo", []string{"foo"}},
		{"trailing comma", "foo,", []string{"foo"}},
		{"leading comma", ",foo", []string{"foo"}},
		{"multiple empty", ",,,", []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := splitTrim(tt.input)
			if len(got) != len(tt.want) {
				t.Errorf("splitTrim(%q) = %v, want %v", tt.input, got, tt.want)
				return
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("splitTrim(%q)[%d] = %q, want %q", tt.input, i, got[i], tt.want[i])
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// loadSchedulerInterval
// ---------------------------------------------------------------------------

func TestLoadSchedulerInterval(t *testing.T) {
	tests := []struct {
		name         string
		val          string
		wantInterval time.Duration
		wantEnabled  bool
	}{
		{"unset defaults to 24h", "", 24 * time.Hour, true},
		{"valid duration", "12h", 12 * time.Hour, true},
		{"minutes", "90m", 90 * time.Minute, true},
		{"off disables", "off", 0, false},
		{"disabled disables", "disabled", 0, false},
		{"OFF case-insensitive", "OFF", 0, false},
		{"a non-ASCII fold is not a sentinel", "d\u0130sabled", 24 * time.Hour, true},
		{"zero disables", "0", 0, false},
		{"zero seconds disables", "0s", 0, false},
		{"bogus falls back to default", "notaduration", 24 * time.Hour, true},
		{"negative falls back to default", "-5h", 24 * time.Hour, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("DEEP_SCAN_INTERVAL", tt.val)
			gotInterval, gotEnabled := loadSchedulerInterval()
			if gotInterval != tt.wantInterval {
				t.Errorf("loadSchedulerInterval(%q) interval = %v, want %v", tt.val, gotInterval, tt.wantInterval)
			}
			if gotEnabled != tt.wantEnabled {
				t.Errorf("loadSchedulerInterval(%q) enabled = %v, want %v", tt.val, gotEnabled, tt.wantEnabled)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// loadSubtitleTier
// ---------------------------------------------------------------------------

// TestLoadSubtitleTier pins how far a subtitle substitution may reach. The tier
// is the app's single language-safety knob: it decides whether a user asking for
// Norwegian can be handed Nynorsk, so an operator who sets it must get the tier
// they named, and one who mistypes it must get the documented default rather
// than TierNone — which langtag refuses as a floor because it would accept every
// language as a substitute for every other.
func TestLoadSubtitleTier(t *testing.T) {
	tests := []struct {
		name string
		val  string
		want langtag.Tier
	}{
		{"unset takes the default", "", langtag.TierOtherRegion},
		{"identical", "identical", langtag.TierIdentical},
		{"same-language", "same-language", langtag.TierSameLanguage},
		{"other-region", "other-region", langtag.TierOtherRegion},
		{"other-script", "other-script", langtag.TierOtherScript},
		{"intelligible", "intelligible", langtag.TierIntelligible},
		{"shared-literacy", "shared-literacy", langtag.TierSharedLiteracy},
		{"underscore spelling is accepted", "same_language", langtag.TierSameLanguage},
		{"typo falls back to the default", "intelligable", defaultSubtitleTier},
		{"none is not a floor", "none", defaultSubtitleTier},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("SUBTITLE_MATCH_TIER", tt.val)
			if got := loadSubtitleTier(); got != tt.want {
				t.Errorf("loadSubtitleTier() with SUBTITLE_MATCH_TIER=%q = %v, want %v", tt.val, got, tt.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// loadConfig
// ---------------------------------------------------------------------------

func TestLoadConfig(t *testing.T) {
	setPlexEnv(t, "http://plex:32400")
	t.Setenv("UPDATE_LEVEL", "season")
	t.Setenv("UPDATE_STRATEGY", "all")
	t.Setenv("TRIGGER_ON_PLAY", "true")
	t.Setenv("TRIGGER_ON_SCAN", "false")
	t.Setenv("LEARN_LANGUAGE_PROFILES", "false")
	t.Setenv("DEEP_SCAN_INTERVAL", "12h")
	t.Setenv("IGNORE_LABELS", "SKIP,NOPE")
	t.Setenv("IGNORE_LIBRARIES", "Music,Photos")
	t.Setenv("LOG_LEVEL", "info")
	t.Setenv("KEY_PATH", "/secrets/plex-language-sync/key")

	cfg := loadConfig()

	if cfg.plexURL != "http://plex:32400" {
		t.Errorf("plexURL = %q", cfg.plexURL)
	}
	if cfg.keyPath != "/secrets/plex-language-sync/key" {
		t.Errorf("keyPath = %q, want KEY_PATH's value", cfg.keyPath)
	}
	if cfg.updateLevel != "season" {
		t.Errorf("updateLevel = %q, want season", cfg.updateLevel)
	}
	if cfg.updateStrategy != "all" {
		t.Errorf("updateStrategy = %q, want all", cfg.updateStrategy)
	}
	if !cfg.triggerOnPlay {
		t.Error("triggerOnPlay should be true")
	}
	if cfg.triggerOnScan {
		t.Error("triggerOnScan should be false")
	}
	if cfg.languageProfiles {
		t.Error("languageProfiles should be false")
	}
	if cfg.schedulerInterval != 12*time.Hour {
		t.Errorf("schedulerInterval = %v, want 12h", cfg.schedulerInterval)
	}
	if !cfg.schedulerEnabled {
		t.Error("schedulerEnabled should be true")
	}
	if len(cfg.ignoreLabels) != 2 || cfg.ignoreLabels[0] != "SKIP" {
		t.Errorf("ignoreLabels = %v", cfg.ignoreLabels)
	}
	if len(cfg.ignoreLibraries) != 2 || cfg.ignoreLibraries[0] != "Music" {
		t.Errorf("ignoreLibraries = %v", cfg.ignoreLibraries)
	}
}

func TestLoadConfigDefaults(t *testing.T) {
	setPlexEnv(t, "http://plex:32400")
	t.Setenv("UPDATE_LEVEL", "")
	t.Setenv("UPDATE_STRATEGY", "")
	t.Setenv("TRIGGER_ON_PLAY", "")
	t.Setenv("TRIGGER_ON_SCAN", "")
	t.Setenv("LEARN_LANGUAGE_PROFILES", "")
	t.Setenv("DEEP_SCAN_INTERVAL", "")
	t.Setenv("IGNORE_LABELS", "")
	t.Setenv("IGNORE_LIBRARIES", "")
	t.Setenv("LOG_LEVEL", "")
	t.Setenv("KEY_PATH", "")

	cfg := loadConfig()

	if cfg.keyPath != "/config/keys/key" {
		t.Errorf("keyPath = %q, want /config/keys/key", cfg.keyPath)
	}

	if cfg.updateLevel != "show" {
		t.Errorf("updateLevel = %q, want show", cfg.updateLevel)
	}
	if cfg.updateStrategy != "all" {
		t.Errorf("updateStrategy = %q, want all", cfg.updateStrategy)
	}
	if !cfg.triggerOnPlay {
		t.Error("triggerOnPlay should default to true")
	}
	if !cfg.triggerOnScan {
		t.Error("triggerOnScan should default to true")
	}
	if !cfg.languageProfiles {
		t.Error("languageProfiles should default to true")
	}
	if cfg.schedulerInterval != 24*time.Hour {
		t.Errorf("schedulerInterval should default to 24h, got %v", cfg.schedulerInterval)
	}
	if !cfg.schedulerEnabled {
		t.Error("schedulerEnabled should default to true")
	}
	if len(cfg.ignoreLabels) != 2 {
		t.Errorf("ignoreLabels should default to 2 items, got %v", cfg.ignoreLabels)
	}
}

// TestLoadConfigProxy pins that the proxy settings reach cfg.proxy: a host
// outside NO_PROXY goes to HTTP_PROXY, one inside it dials direct.
func TestLoadConfigProxy(t *testing.T) {
	setPlexEnv(t, "http://plex:32400")
	t.Setenv("HTTP_PROXY", "http://proxy.example:3128")
	t.Setenv("NO_PROXY", "direct.example")

	cfg := loadConfig()
	if cfg.proxy == nil {
		t.Fatal("cfg.proxy is nil, want the HTTP_PROXY func")
	}
	for host, want := range map[string]string{"plex.example:32400": "http://proxy.example:3128", "direct.example:32400": ""} {
		u, err := cfg.proxy(&http.Request{URL: &url.URL{Scheme: "http", Host: host}})
		got := ""
		if u != nil {
			got = u.String()
		}
		if err != nil || got != want {
			t.Errorf("cfg.proxy(http://%s) = %q, %v; want %q, nil", host, got, err, want)
		}
	}
}

func TestLoadConfigInvalidUpdateLevel(t *testing.T) {
	setPlexEnv(t, "http://plex:32400")
	t.Setenv("UPDATE_LEVEL", "invalid")
	t.Setenv("UPDATE_STRATEGY", "invalid")
	t.Setenv("DEEP_SCAN_INTERVAL", "notaduration")
	t.Setenv("IGNORE_LABELS", "")
	t.Setenv("IGNORE_LIBRARIES", "")
	t.Setenv("LOG_LEVEL", "")

	cfg := loadConfig()

	if cfg.updateLevel != "show" {
		t.Errorf("invalid updateLevel should default to show, got %q", cfg.updateLevel)
	}
	if cfg.updateStrategy != "all" {
		t.Errorf("invalid updateStrategy should default to all, got %q", cfg.updateStrategy)
	}
	if cfg.schedulerInterval != 24*time.Hour {
		t.Errorf("invalid DEEP_SCAN_INTERVAL should default to 24h, got %v", cfg.schedulerInterval)
	}
}

func TestLoadConfigInvalidUpdateStrategy(t *testing.T) {
	setPlexEnv(t, "http://plex:32400")
	t.Setenv("UPDATE_STRATEGY", "random")
	t.Setenv("UPDATE_LEVEL", "")
	t.Setenv("DEEP_SCAN_INTERVAL", "")
	t.Setenv("IGNORE_LABELS", "")
	t.Setenv("IGNORE_LIBRARIES", "")
	t.Setenv("LOG_LEVEL", "")

	cfg := loadConfig()
	if cfg.updateStrategy != "all" {
		t.Errorf("invalid updateStrategy should default to all, got %q", cfg.updateStrategy)
	}
}

func TestLoadConfigValidNextStrategy(t *testing.T) {
	setPlexEnv(t, "http://plex:32400")
	t.Setenv("UPDATE_STRATEGY", "next")
	t.Setenv("UPDATE_LEVEL", "")
	t.Setenv("DEEP_SCAN_INTERVAL", "")
	t.Setenv("IGNORE_LABELS", "")
	t.Setenv("IGNORE_LIBRARIES", "")
	t.Setenv("LOG_LEVEL", "")

	cfg := loadConfig()
	if cfg.updateStrategy != "next" {
		t.Errorf("expected updateStrategy=next, got %q", cfg.updateStrategy)
	}
}

func TestLoadConfigLogLevel(t *testing.T) {
	setPlexEnv(t, "http://plex:32400")
	t.Setenv("UPDATE_LEVEL", "")
	t.Setenv("UPDATE_STRATEGY", "")
	t.Setenv("TRIGGER_ON_PLAY", "")
	t.Setenv("TRIGGER_ON_SCAN", "")
	t.Setenv("LEARN_LANGUAGE_PROFILES", "")
	t.Setenv("DEEP_SCAN_INTERVAL", "")
	t.Setenv("IGNORE_LABELS", "")
	t.Setenv("IGNORE_LIBRARIES", "")
	t.Setenv("LOG_LEVEL", "debug")

	cfg := loadConfig()
	if cfg.logLevel != slog.LevelDebug {
		t.Errorf("logLevel = %v, want DEBUG", cfg.logLevel)
	}
}

// TestLoadConfigLogLevelUnrecognized pins the fallback half of the LOG_LEVEL
// contract: an unparseable value must degrade to info rather than to slog's
// zero Level (which is info by coincidence, not by decision) or to a refused
// start. The warning itself goes out through the handler slogx.Setup installed
// on stderr, so this asserts the resolved level, not the log line.
func TestLoadConfigLogLevelUnrecognized(t *testing.T) {
	setPlexEnv(t, "http://plex:32400")
	t.Setenv("UPDATE_LEVEL", "")
	t.Setenv("UPDATE_STRATEGY", "")
	t.Setenv("TRIGGER_ON_PLAY", "")
	t.Setenv("TRIGGER_ON_SCAN", "")
	t.Setenv("LEARN_LANGUAGE_PROFILES", "")
	t.Setenv("DEEP_SCAN_INTERVAL", "")
	t.Setenv("IGNORE_LABELS", "")
	t.Setenv("IGNORE_LIBRARIES", "")
	t.Setenv("LOG_LEVEL", "verbose")

	cfg := loadConfig()
	if cfg.logLevel != slog.LevelInfo {
		t.Errorf("logLevel = %v for an unrecognized LOG_LEVEL, want INFO", cfg.logLevel)
	}
}

// writeSecretFiles writes a Plex address file and a token file, each ending
// in one line ending, and returns their paths.
func writeSecretFiles(t *testing.T) (urlFile, tokenFile string) {
	t.Helper()
	dir := t.TempDir()
	urlFile = filepath.Join(dir, "plex_url.txt")
	tokenFile = filepath.Join(dir, "plex_token.txt")
	if err := os.WriteFile(urlFile, []byte("http://plex:32400\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenFile, []byte("secret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return urlFile, tokenFile
}

func TestLoadConfigWithFileSecrets(t *testing.T) {
	for _, inline := range []struct{ name, url, token string }{
		{"variables set", "http://direct:32400", "direct-token"},
		{"variables empty", "", ""},
	} {
		t.Run(inline.name, func(t *testing.T) {
			urlFile, tokenFile := writeSecretFiles(t)
			t.Setenv("PLEX_URL", inline.url)
			t.Setenv("PLEX_TOKEN", inline.token)
			t.Setenv("PLEX_URL_FILE", urlFile)
			t.Setenv("PLEX_TOKEN_FILE", tokenFile)
			unsetProxyEnv(t)
			t.Setenv("UPDATE_LEVEL", "")
			t.Setenv("UPDATE_STRATEGY", "")
			t.Setenv("TRIGGER_ON_PLAY", "")
			t.Setenv("TRIGGER_ON_SCAN", "")
			t.Setenv("LEARN_LANGUAGE_PROFILES", "")
			t.Setenv("DEEP_SCAN_INTERVAL", "")
			t.Setenv("IGNORE_LABELS", "")
			t.Setenv("IGNORE_LIBRARIES", "")
			t.Setenv("LOG_LEVEL", "")

			cfg := loadConfig()

			if cfg.plexURL != "http://plex:32400" {
				t.Errorf("plexURL = %q, want http://plex:32400", cfg.plexURL)
			}
			if cfg.plexToken.Reveal() != "secret-token" {
				t.Errorf("plexToken = %q, want secret-token", cfg.plexToken.Reveal())
			}
		})
	}
}

// TestLoadConfigFileBesideAnEmptyVariableWarns starts a child with both
// settings in files and both variables set but empty, and requires a clean
// start whose stderr is exactly one key_ignored WARN per setting.
func TestLoadConfigFileBesideAnEmptyVariableWarns(t *testing.T) {
	urlFile, tokenFile := writeSecretFiles(t)
	out, stdout, err := runConfigChild(t, []string{
		"PLEX_URL=", "PLEX_URL_FILE=" + urlFile, "PLEX_TOKEN=", "PLEX_TOKEN_FILE=" + tokenFile, "LOG_LEVEL=error+1",
	})
	if err != nil {
		t.Fatalf("loadConfig child = %v, want success; stderr %q, stdout %q", err, out, stdout)
	}
	want := regexp.MustCompile(`\Atime=\S+ level=WARN msg=envx\.secret\.key_ignored key=PLEX_URL file_key=PLEX_URL_FILE\n` +
		`time=\S+ level=WARN msg=envx\.secret\.key_ignored key=PLEX_TOKEN file_key=PLEX_TOKEN_FILE\n\z`)
	if !want.MatchString(out) {
		t.Errorf("stderr %q, want exactly the two key_ignored WARN records, matching %q", out, want)
	}
}

func TestLogConfig(t *testing.T) {
	// logConfig must mask the Plex token: the security contract (README
	// "token never logged") is that the real token value never reaches
	// the logs — only the literal "configured".
	buf := captureLogs(t, slog.LevelInfo)

	cfg := &config{
		plexURL:           "http://plex:32400",
		plexToken:         masked.NewSecret("super-secret-token-value"),
		updateLevel:       "show",
		updateStrategy:    "all",
		schedulerInterval: 24 * time.Hour,
		ignoreLabels:      []string{"SKIP"},
	}
	logConfig(cfg)

	out := buf.String()
	if strings.Contains(out, "super-secret-token-value") {
		t.Errorf("logConfig leaked the Plex token into the logs: %q", out)
	}
	if !strings.Contains(out, "plex_token=configured") {
		t.Errorf("logConfig should log plex_token=configured, got: %q", out)
	}
}

// ---------------------------------------------------------------------------
// requireEnv via _FILE
// ---------------------------------------------------------------------------

func TestRequireEnvFromFile(t *testing.T) {
	dir := t.TempDir()
	secretFile := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("  my-secret-value  \n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TEST_SECRET", "")
	t.Setenv("TEST_SECRET_FILE", secretFile)

	got := requireEnv(envx.K("TEST_SECRET")).Reveal()
	if got != "my-secret-value" {
		t.Errorf("requireEnv via _FILE = %q, want %q", got, "my-secret-value")
	}
}

// TestRequireEnvTrimsFileWhitespace pins the trimming split of
// responsibility against envx >= v1.5.0: envx removes at most ONE trailing
// line ending from a KEY_FILE value and returns every other byte as
// written (a secret may legitimately contain whitespace), so requireEnv
// itself must trim for the two values it reads — a Plex URL and a Plex
// token, where padding means a malformed URL or a 401. Interior whitespace is left alone: TrimSpace trims edges, and a
// value with a space in the middle is a broken secret the operator should
// see verbatim rather than have silently rewritten.
func TestRequireEnvTrimsFileWhitespace(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{"trailing newline only", "plain-value\n", "plain-value"},
		{"no trailing newline", "plain-value", "plain-value"},
		{"surrounding spaces", "  padded-value  \n", "padded-value"},
		{"surrounding tabs", "\tpadded-value\t\n", "padded-value"},
		{"crlf line ending", "crlf-value\r\n", "crlf-value"},
		{"second trailing newline", "double-nl-value\n\n", "double-nl-value"},
		{"leading newline", "\nleading-nl-value\n", "leading-nl-value"},
		{"trailing spaces after newline", "trailing-ws-value\n  ", "trailing-ws-value"},
		{"interior space preserved", "  interior value  \n", "interior value"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			secretFile := filepath.Join(t.TempDir(), "secret.txt")
			if err := os.WriteFile(secretFile, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}

			t.Setenv("TEST_SECRET", "")
			t.Setenv("TEST_SECRET_FILE", secretFile)

			got := requireEnv(envx.K("TEST_SECRET")).Reveal()
			if got != tt.want {
				t.Errorf("requireEnv via _FILE with content %q = %q, want %q", tt.content, got, tt.want)
			}
		})
	}
}

// TestRequireEnvTrimsEnvWhitespace pins the same trim on the KEY channel,
// which envx has always returned verbatim. Both channels must resolve to
// the same secret for the same key, so a padded PLEX_TOKEN cannot become a
// different token than the identical value delivered through a file.
func TestRequireEnvTrimsEnvWhitespace(t *testing.T) {
	unsetEnv(t, "TEST_SECRET_FILE")
	t.Setenv("TEST_SECRET", "  padded-value\t")

	got := requireEnv(envx.K("TEST_SECRET")).Reveal()
	if got != "padded-value" {
		t.Errorf("requireEnv via env = %q, want %q", got, "padded-value")
	}
}

// TestLoadConfigWarnsWhenItTrims pins the warning the trim logs, through a
// start: exactly one WARN naming PLEX_TOKEN when the trim changed the value,
// on either channel, logged before LOG_LEVEL applies so a level above error
// keeps it, and no record at all when the value needed no trim. A file's one
// trailing line ending is envx's to remove, so it warns nothing. No four
// bytes of the planted token reach the output.
func TestLoadConfigWarnsWhenItTrims(t *testing.T) {
	const planted = "Qz7xKp9wVb3mTr5c"
	file := func(t *testing.T, content string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "plex_token.txt")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return "PLEX_TOKEN_FILE=" + path
	}
	cases := []struct {
		name string
		env  func(t *testing.T) string
		warn bool
	}{
		{"padded variable", func(*testing.T) string { return "PLEX_TOKEN= " + planted + "\t" }, true},
		{"padded file", func(t *testing.T) string { return file(t, "  "+planted+"\n\n") }, true},
		{"bare variable", func(*testing.T) string { return "PLEX_TOKEN=" + planted }, false},
		{"file with one line ending", func(t *testing.T) string { return file(t, planted+"\r\n") }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, stdout, err := runConfigChild(t, []string{"PLEX_URL=http://plex:32400", "LOG_LEVEL=error+1", tc.env(t)})
			if err != nil {
				t.Fatalf("loadConfig child = %v, want success; stderr %q, stdout %q", err, out, stdout)
			}
			want := regexp.MustCompile(`\A\z`)
			if tc.warn {
				want = regexp.MustCompile(`\Atime=\S+ level=WARN msg="surrounding whitespace removed from a setting" key=PLEX_TOKEN\n\z`)
			}
			if !want.MatchString(out) {
				t.Errorf("stderr %q, want it to match %q", out, want)
			}
			for i := 0; i+4 <= len(planted); i++ {
				if strings.Contains(out+stdout, planted[i:i+4]) {
					t.Errorf("the output carries %q, part of the token: stderr %q", planted[i:i+4], out)
				}
			}
		})
	}
}

// TestLoadConfigTrimsFileSecrets pins the trim end-to-end through
// loadConfig: a PLEX_URL_FILE / PLEX_TOKEN_FILE mount whose content
// carries surrounding whitespace must reach the config as the bare URL and
// token, because cfg.plexURL is concatenated into request URLs and
// cfg.plexToken goes out as the auth header. PLEX_URL and PLEX_TOKEN are
// unset, as in docs/configuration.md's file-only example.
func TestLoadConfigTrimsFileSecrets(t *testing.T) {
	dir := t.TempDir()
	urlFile := filepath.Join(dir, "plex_url.txt")
	tokenFile := filepath.Join(dir, "plex_token.txt")
	if err := os.WriteFile(urlFile, []byte("  http://plex:32400  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenFile, []byte("\tsecret-token \n\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	unsetEnv(t, "PLEX_URL")
	unsetEnv(t, "PLEX_TOKEN")
	t.Setenv("PLEX_URL_FILE", urlFile)
	t.Setenv("PLEX_TOKEN_FILE", tokenFile)
	unsetProxyEnv(t)
	t.Setenv("UPDATE_LEVEL", "")
	t.Setenv("UPDATE_STRATEGY", "")
	t.Setenv("TRIGGER_ON_PLAY", "")
	t.Setenv("TRIGGER_ON_SCAN", "")
	t.Setenv("LEARN_LANGUAGE_PROFILES", "")
	t.Setenv("DEEP_SCAN_INTERVAL", "")
	t.Setenv("IGNORE_LABELS", "")
	t.Setenv("IGNORE_LIBRARIES", "")
	t.Setenv("LOG_LEVEL", "")

	cfg := loadConfig()

	if cfg.plexURL != "http://plex:32400" {
		t.Errorf("plexURL = %q, want http://plex:32400", cfg.plexURL)
	}
	if cfg.plexToken.Reveal() != "secret-token" {
		t.Errorf("plexToken = %q, want secret-token", cfg.plexToken.Reveal())
	}
}

// ---------------------------------------------------------------------------
// notifyAdapter trigger gates
//
// OnPlay short-circuits when TRIGGER_ON_PLAY is off, and OnTimeline when
// the syncer's seeding switch is. The play tests below drive a whole play
// through a fake Plex server, since the adapter holds no dedup of its own.
// ---------------------------------------------------------------------------

// newTimelineSyncer is a syncer with seeding set to seed and no
// per-user clients.
func newTimelineSyncer(c *cache.Cache, mgr *users.Manager, seed bool) *tracksync.Syncer {
	return tracksync.New(tracksync.Config{SeedNewEpisodes: seed}, tracksync.Deps{
		Cache: c, Users: mgr,
		UserClient: func(string) tracksync.PlexReadWriter { return nil },
	})
}

func newTestAdapter(t *testing.T, triggerOnPlay, seed bool) *notifyAdapter {
	t.Helper()
	parsed, _ := url.Parse("http://example.test")
	c := cache.New()
	client := plexclient.NewFromHTTP(parsed, masked.NewSecret("test-token"), plexclient.Options{})
	mgr := users.NewManager(c, nil)
	mgr.Init(&plex.User{ID: "1", Name: "admin"})
	return &notifyAdapter{
		syncer: newTimelineSyncer(c, mgr, seed),
		cfg:    &config{triggerOnPlay: triggerOnPlay},
		users:  mgr,
		client: client,
		cache:  c,
	}
}

func TestResolvePlayEventUser_noClientIdentifier_failsClosed(t *testing.T) {
	adapter := newTestAdapter(t, true, false)
	ev := notify.PlayEvent{State: "playing", RatingKey: "100"}

	uid, uname, ok := adapter.resolvePlayEventUser(t.Context(), ev)

	if ok {
		t.Errorf("resolvePlayEventUser ok = true for an event with no client identifier, got (%q, %q); the fail-closed skip regressed (the event would be misattributed)", uid, uname)
	}
}

// playServer is a Plex server for one admin user "1" playing on client
// "mac-A": a show 1001 whose episodes hold one Japanese and one English
// audio stream each, the user's selection per part changed by PUTs.
type playServer struct {
	selected map[int]int // part id -> selected audio stream id
	mu       sync.Mutex
	lists    int // allLeaves reads
	puts     int
}

// playEpisodes are the show's episodes: rating key, part, Japanese audio
// id and English audio id.
var playEpisodes = []struct {
	rk         string
	part       int
	jpn, eng   int
	initialEng bool
}{
	{rk: "2001", part: 5001, jpn: 9001, eng: 9002},
	{rk: "2002", part: 5002, jpn: 9011, eng: 9012, initialEng: true},
}

func newPlayServer(t *testing.T) (*playServer, *plex.Client) {
	t.Helper()
	ps := &playServer{selected: map[int]int{}}
	for _, e := range playEpisodes {
		ps.selected[e.part] = e.jpn
		if e.initialEng {
			ps.selected[e.part] = e.eng
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(ps.serve))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)
	return ps, plexclient.NewFromHTTP(base, masked.NewSecret("test-token"), plexclient.Options{HTTP: srv.Client()})
}

func (ps *playServer) serve(w http.ResponseWriter, r *http.Request) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/status/sessions":
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[` +
			`{"User":{"id":"1","title":"admin"},"Player":{"machineIdentifier":"mac-A"}}]}}`))
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/library/parts/"):
		ps.puts++
		part, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/library/parts/"))
		if id, err := strconv.Atoi(r.URL.Query().Get("audioStreamID")); err == nil {
			ps.selected[part] = id
		}
	case r.URL.Path == "/library/metadata/1001/allLeaves":
		ps.lists++
		ps.writeEpisodes(w, "")
	case strings.HasPrefix(r.URL.Path, "/library/metadata/"):
		ps.writeEpisodes(w, strings.TrimPrefix(r.URL.Path, "/library/metadata/"))
	default:
		http.NotFound(w, r)
	}
}

// writeEpisodes answers with the episode rk, or every episode when rk is empty.
func (ps *playServer) writeEpisodes(w http.ResponseWriter, rk string) {
	var items []string
	for i, e := range playEpisodes {
		if rk != "" && rk != e.rk {
			continue
		}
		stream := func(id int, lang string) string {
			sel := ""
			if ps.selected[e.part] == id {
				sel = `,"selected":true`
			}
			return fmt.Sprintf(`{"id":%d,"streamType":2,"languageCode":%q%s}`, id, lang, sel)
		}
		items = append(items, fmt.Sprintf(`{"ratingKey":%q,"parentRatingKey":"3001","grandparentRatingKey":"1001",`+
			`"grandparentTitle":"Example Show","type":"episode","parentIndex":1,"index":%d,`+
			`"Media":[{"Part":[{"id":%d,"Stream":[%s,%s]}]}]}`,
			e.rk, i+1, e.part, stream(e.jpn, "jpn"), stream(e.eng, "eng")))
	}
	_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[` + strings.Join(items, ",") + `]}}`))
}

// selectOn is the user picking audio id on part in a player.
func (ps *playServer) selectOn(part, id int) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.selected[part] = id
}

func (ps *playServer) counts() (lists, puts int) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.lists, ps.puts
}

func (ps *playServer) audioOn(part int) int {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	return ps.selected[part]
}

func newPlayAdapter(t *testing.T, client *plex.Client) (*notifyAdapter, *cache.Cache) {
	t.Helper()
	c := cache.New()
	mgr := users.NewManager(c, nil)
	mgr.Init(&plex.User{ID: "1", Name: "admin"})
	syncer := tracksync.New(
		tracksync.Config{UpdateLevel: tracksync.LevelShow, UpdateStrategy: tracksync.StrategyAll},
		tracksync.Deps{
			Cache: c, Users: mgr,
			UserClient: func(string) tracksync.PlexReadWriter { return client },
		},
	)
	return &notifyAdapter{
		syncer: syncer,
		cfg:    &config{triggerOnPlay: true},
		users:  mgr,
		client: client,
		cache:  c,
	}, c
}

var playOfFirst = notify.PlayEvent{State: "playing", RatingKey: "2001", ClientIdentifier: "mac-A"}

func TestPlayEventReannouncementWritesOnce(t *testing.T) {
	ps, client := newPlayServer(t)
	adapter, _ := newPlayAdapter(t, client)

	for range 3 {
		adapter.OnPlay(t.Context(), playOfFirst)
	}

	lists, puts := ps.counts()
	if lists != 1 || puts != 1 {
		t.Errorf("three announcements of one play listed the show %d times and wrote %d streams, want 1 and 1 (the Japanese audio on the second episode)", lists, puts)
	}
	if got := ps.audioOn(5002); got != 9011 {
		t.Errorf("second episode audio = %d, want 9011 (Japanese)", got)
	}
}

func TestPlayEventSwitchBackPropagates(t *testing.T) {
	ps, client := newPlayServer(t)
	adapter, c := newPlayAdapter(t, client)

	adapter.OnPlay(t.Context(), playOfFirst)
	ps.selectOn(5001, 9002)
	adapter.OnPlay(t.Context(), playOfFirst)
	if got := ps.audioOn(5002); got != 9012 {
		t.Fatalf("second episode audio after the switch to English = %d, want 9012", got)
	}
	ps.selectOn(5001, 9001)
	adapter.OnPlay(t.Context(), playOfFirst)

	if got := ps.audioOn(5002); got != 9011 {
		t.Errorf("second episode audio after switching back = %d, want 9011 (Japanese)", got)
	}
	if in, ok := c.IntentFor("1", "1001"); !ok || in.Audio.LanguageCode != "jpn" {
		t.Errorf("recorded choice = %+v (found %v), want Japanese", in.Audio, ok)
	}
}

func TestWaitForBackgroundLoops_bothLoopsDone_returnsBeforeBudget(t *testing.T) {
	t.Parallel()
	var wg sync.WaitGroup
	wg.Add(2)
	refreshDone := make(chan struct{})
	schedDone := make(chan struct{})

	// Both background loops have already finished before the join begins:
	// drive the WaitGroup to zero and close both done channels.
	wg.Done()
	close(refreshDone)
	wg.Done()
	close(schedDone)

	returned := make(chan struct{})
	go func() {
		waitForBackgroundLoops(&wg, refreshDone, schedDone)
		close(returned)
	}()

	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("waitForBackgroundLoops did not return after both background loops completed")
	}
}

func TestWaitForBackgroundLoops_budgetExceeded_bothStuck(t *testing.T) {
	buf := captureLogs(t, slog.LevelInfo)

	synctest.Test(t, func(t *testing.T) {
		var wg sync.WaitGroup
		wg.Add(2)
		refreshDone := make(chan struct{})
		schedDone := make(chan struct{})
		// Neither loop signals done, so both are still running when the
		// shutdown budget elapses; both must be named in still_running.
		waitForBackgroundLoops(&wg, refreshDone, schedDone)
		// Drain so the internal wg.Wait goroutine exits before the bubble ends.
		wg.Done()
		wg.Done()
	})

	out := buf.String()
	if !strings.Contains(out, "shutdown wait budget exceeded") {
		t.Errorf("expected budget-exceeded WARN, got: %q", out)
	}
	if !strings.Contains(out, "user-token-refresh") {
		t.Errorf("expected still_running to name user-token-refresh, got: %q", out)
	}
	if !strings.Contains(out, "scheduler") {
		t.Errorf("expected still_running to name scheduler, got: %q", out)
	}
}

func TestWaitForBackgroundLoops_budgetExceeded_onlySchedulerStuck(t *testing.T) {
	buf := captureLogs(t, slog.LevelInfo)

	synctest.Test(t, func(t *testing.T) {
		var wg sync.WaitGroup
		wg.Add(2)
		refreshDone := make(chan struct{})
		schedDone := make(chan struct{})
		// Refresh loop finished; scheduler is the laggard, so only the
		// scheduler must appear in still_running.
		wg.Done()
		close(refreshDone)
		waitForBackgroundLoops(&wg, refreshDone, schedDone)
		wg.Done()
	})

	out := buf.String()
	if !strings.Contains(out, "shutdown wait budget exceeded") {
		t.Errorf("expected budget-exceeded WARN, got: %q", out)
	}
	if !strings.Contains(out, "scheduler") {
		t.Errorf("expected still_running to name scheduler, got: %q", out)
	}
	if strings.Contains(out, "user-token-refresh") {
		t.Errorf("still_running should not name user-token-refresh (it finished), got: %q", out)
	}
}

func TestNotifyAdapterGates_shortCircuitBeforeHTTP(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)

	build := func(play, seed bool) *notifyAdapter {
		c := cache.New()
		mgr := users.NewManager(c, nil)
		mgr.Init(&plex.User{ID: "1", Name: "admin"})
		client := plexclient.NewFromHTTP(base, masked.NewSecret("test-token"), plexclient.Options{HTTP: srv.Client()})
		return &notifyAdapter{
			syncer: newTimelineSyncer(c, mgr, seed),
			cfg:    &config{triggerOnPlay: play},
			users:  mgr,
			client: client,
			cache:  c,
		}
	}

	relevantPlay := notify.PlayEvent{State: "playing", RatingKey: "1", ClientIdentifier: "mac-A"}
	relevantTimeline := []notify.TimelineEntry{{ItemID: "1", Type: 4, MetadataState: "created"}}
	ctx := t.Context()

	// Gates disabled: neither dispatch path may reach the Plex client.
	off := build(false, false)
	off.OnPlay(ctx, relevantPlay)
	off.OnTimeline(ctx, relevantTimeline)
	if n := hits.Load(); n != 0 {
		t.Fatalf("gates disabled but Plex client hit %d time(s); trigger-gate short-circuit regressed", n)
	}

	// Positive control: with the play gate enabled the same relevant event
	// reaches the Plex client (the session lookup 404s, so the fail-closed
	// resolve skips before any syncer call). Proves the counter is wired, so
	// the gate-disabled assertion above cannot pass vacuously.
	build(true, false).OnPlay(ctx, relevantPlay)
	if hits.Load() == 0 {
		t.Fatal("play gate enabled but Plex client was never hit; counter wiring is broken")
	}
}

// TestHandleTimeline_nonEpisodeNotMarked pins handleTimeline's mark-on-success
// ordering: MarkProcessed must run only AFTER the entry is confirmed a real,
// non-ignored episode, so an irrelevant/non-episode entry never suppresses a
// later genuine event for the same ItemID. It drives OnTimeline with a relevant
// entry whose fetched item is a non-episode (a movie) and asserts the cache key
// is NOT marked (the over-suppression failure mode).
func TestHandleTimeline_nonEpisodeNotMarked(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"1","type":"movie"}]}}`))
	}))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)

	c := cache.New()
	mgr := users.NewManager(c, nil)
	mgr.Init(&plex.User{ID: "1", Name: "admin"})
	client := plexclient.NewFromHTTP(base, masked.NewSecret("test-token"), plexclient.Options{HTTP: srv.Client()})
	adapter := &notifyAdapter{
		syncer: newTimelineSyncer(c, mgr, true),
		cfg:    &config{},
		users:  mgr,
		client: client,
		cache:  c,
	}

	adapter.OnTimeline(t.Context(), []notify.TimelineEntry{{ItemID: "1", Type: 4, MetadataState: "created"}})

	if hits.Load() == 0 {
		t.Fatal("handleTimeline never fetched the item; it bailed before the type check, so the not-marked assertion is vacuous")
	}
	key := notify.BuildTimelineCacheKey("1")
	if c.WasRecentlyProcessed(key) {
		t.Error("handleTimeline marked a non-episode timeline entry processed; the mark-on-success ordering regressed (a later genuine event for the same ItemID would be suppressed)")
	}
	c.MarkProcessed(key)
	if !c.WasRecentlyProcessed(key) {
		t.Fatal("cache did not mark the timeline key; the not-marked assertion above would be vacuous")
	}
}

func TestWaitForBackgroundLoops_budgetExceeded_onlyRefreshStuck(t *testing.T) {
	buf := captureLogs(t, slog.LevelInfo)

	synctest.Test(t, func(t *testing.T) {
		var wg sync.WaitGroup
		wg.Add(2)
		refreshDone := make(chan struct{})
		schedDone := make(chan struct{})
		// Scheduler finished; the refresh loop is the laggard, so only the
		// refresh loop must appear in still_running.
		wg.Done()
		close(schedDone)
		waitForBackgroundLoops(&wg, refreshDone, schedDone)
		wg.Done()
	})

	out := buf.String()
	if !strings.Contains(out, "shutdown wait budget exceeded") {
		t.Errorf("expected budget-exceeded WARN, got: %q", out)
	}
	if !strings.Contains(out, "user-token-refresh") {
		t.Errorf("expected still_running to name user-token-refresh, got: %q", out)
	}
	if strings.Contains(out, "scheduler") {
		t.Errorf("still_running should not name scheduler (it finished), got: %q", out)
	}
}

type fakeIgnoreChecker struct{ skip bool }

func (f fakeIgnoreChecker) ShouldSkipEpisode(context.Context, *streams.Episode) bool {
	return f.skip
}

func TestHandleTimeline_ignoredEpisodeNotMarked(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"1","type":"episode"}]}}`))
	}))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)

	c := cache.New()
	client := plexclient.NewFromHTTP(base, masked.NewSecret("test-token"), plexclient.Options{HTTP: srv.Client()})
	mgr := users.NewManager(c, nil)
	mgr.Init(&plex.User{ID: "1", Name: "admin"})
	syncer := newTimelineSyncer(c, mgr, true)
	adapter := &notifyAdapter{
		syncer: syncer,
		cfg:    &config{},
		users:  mgr,
		client: client,
		cache:  c,
		ignore: fakeIgnoreChecker{skip: true},
	}

	adapter.OnTimeline(t.Context(), []notify.TimelineEntry{{ItemID: "1", Type: 4, MetadataState: "created"}})

	if hits.Load() == 0 {
		t.Fatal("handleTimeline never fetched the item; it bailed before the ignore check, so the not-marked assertion is vacuous")
	}
	key := notify.BuildTimelineCacheKey("1")
	if c.WasRecentlyProcessed(key) {
		t.Error("handleTimeline marked an ignored episode processed; the ignore gate (sole ignore enforcement for the scan/timeline path) regressed")
	}
	c.MarkProcessed(key)
	if !c.WasRecentlyProcessed(key) {
		t.Fatal("cache did not mark the timeline key; the not-marked assertion above would be vacuous")
	}
}

func TestHandleTimeline_genuineEpisodeMarkedAndDispatched(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"1","type":"episode"}]}}`))
	}))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)

	c := cache.New()
	client := plexclient.NewFromHTTP(base, masked.NewSecret("test-token"), plexclient.Options{HTTP: srv.Client()})
	mgr := users.NewManager(c, nil)
	mgr.Init(&plex.User{ID: "1", Name: "admin"})
	syncer := newTimelineSyncer(c, mgr, true)
	adapter := &notifyAdapter{
		syncer: syncer,
		cfg:    &config{},
		users:  mgr,
		client: client,
		cache:  c,
		// ignore nil: the n.ignore != nil conjunct is false, so a genuine
		// episode reaches the success tail (TimelineAction + MarkProcessed + dispatch).
	}

	adapter.OnTimeline(t.Context(), []notify.TimelineEntry{{ItemID: "1", Type: 4, MetadataState: "created"}})

	if hits.Load() == 0 {
		t.Fatal("handleTimeline never fetched the item; it bailed before the success tail, so the marked assertion is vacuous")
	}
	key := notify.BuildTimelineCacheKey("1")
	if !c.WasRecentlyProcessed(key) {
		t.Error("handleTimeline did not mark a genuine non-ignored episode processed; the success-path MarkProcessed regressed (duplicate timeline events for the same ItemID would no longer be deduped)")
	}
}

func TestHandleTimeline_alreadyProcessedSkipsRefetch(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"1","type":"episode"}]}}`))
	}))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)

	c := cache.New()
	client := plexclient.NewFromHTTP(base, masked.NewSecret("test-token"), plexclient.Options{HTTP: srv.Client()})
	mgr := users.NewManager(c, nil)
	mgr.Init(&plex.User{ID: "1", Name: "admin"})
	syncer := newTimelineSyncer(c, mgr, true)
	adapter := &notifyAdapter{
		syncer: syncer,
		cfg:    &config{},
		users:  mgr,
		client: client,
		cache:  c,
	}
	entries := []notify.TimelineEntry{{ItemID: "1", Type: 4, MetadataState: "created"}}

	adapter.OnTimeline(t.Context(), entries)
	first := hits.Load()
	if first == 0 {
		t.Fatal("first timeline event never fetched the item; positive control broken, the dedup-skip assertion would be vacuous")
	}

	adapter.OnTimeline(t.Context(), entries)
	if hits.Load() != first {
		t.Errorf("re-fired timeline event for an already-processed ItemID hit Plex again (%d -> %d); the WasRecentlyProcessed dedup guard in handleTimeline regressed (a repeat event would seed the episode again)", first, hits.Load())
	}
}

func TestTimelineSeedingOffFetchesNothing(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"1","type":"episode"}]}}`))
	}))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)

	client := plexclient.NewFromHTTP(base, masked.NewSecret("test-token"), plexclient.Options{HTTP: srv.Client()})
	entries := []notify.TimelineEntry{{ItemID: "1", Type: 4, MetadataState: "created"}}
	run := func(seed bool) int64 {
		c := cache.New()
		mgr := users.NewManager(c, nil)
		mgr.Init(&plex.User{ID: "1", Name: "admin"})
		adapter := &notifyAdapter{syncer: newTimelineSyncer(c, mgr, seed), cfg: &config{}, users: mgr, client: client, cache: c}
		before := hits.Load()
		adapter.OnTimeline(t.Context(), entries)
		return hits.Load() - before
	}

	if n := run(false); n != 0 {
		t.Errorf("Plex requests with seeding off = %d, want 0", n)
	}
	if n := run(true); n == 0 {
		t.Error("Plex requests with seeding on = 0, want the episode fetch")
	}
}

func TestSyncerConfigFromTriggerOnScan(t *testing.T) {
	setPlexEnv(t, "http://plex:32400")
	for _, tc := range []struct {
		env  string
		want bool
	}{{"", true}, {"true", true}, {"false", false}} {
		t.Setenv("TRIGGER_ON_SCAN", tc.env)
		cfg := loadConfig()
		s := tracksync.New(syncerConfig(&cfg, ignore.New(ignore.Config{})), tracksync.Deps{})
		if got := s.SeedsNewEpisodes(); got != tc.want {
			t.Errorf("TRIGGER_ON_SCAN=%q: SeedsNewEpisodes() = %t, want %t", tc.env, got, tc.want)
		}
	}
}

// viewServer serves episode 2001 of show 1001 (part 5001, Japanese audio 9001,
// English 9002 selected) with a selection and a last view kept per token,
// as Plex keeps them per user.
type viewServer struct {
	selected map[string]int   // token -> selected audio id
	viewed   map[string]int64 // token -> lastViewedAt
	puts     map[string]int   // token -> part PUTs
	mu       sync.Mutex
}

func (vs *viewServer) serve(w http.ResponseWriter, r *http.Request) {
	vs.mu.Lock()
	defer vs.mu.Unlock()
	token := r.Header.Get("X-Plex-Token")
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPut && r.URL.Path == "/library/parts/5001":
		vs.puts[token]++
		if id, err := strconv.Atoi(r.URL.Query().Get("audioStreamID")); err == nil {
			vs.selected[token] = id
		}
	case r.URL.Path == "/library/metadata/2001":
		sel := func(id int) string {
			if cur, ok := vs.selected[token]; (ok && cur == id) || (!ok && id == 9002) {
				return `,"selected":true`
			}
			return ""
		}
		viewed := ""
		if at := vs.viewed[token]; at != 0 {
			viewed = fmt.Sprintf(`,"lastViewedAt":%d`, at)
		}
		fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"2001","parentRatingKey":"3001",`+
			`"grandparentRatingKey":"1001","grandparentTitle":"Example Show","type":"episode","parentIndex":1,"index":1%s,`+
			`"Media":[{"Part":[{"id":5001,"Stream":[{"id":9001,"streamType":2,"languageCode":"jpn"%s},`+
			`{"id":9002,"streamType":2,"languageCode":"eng"%s}]}]}]}]}}`, viewed, sel(9001), sel(9002))
	default:
		http.NotFound(w, r)
	}
}

// A rescanned episode is left alone for a user who played it since their
// choice, which only that user's own read of it shows.
func TestTimelineUpdatedSkipsViewedNoRecord(t *testing.T) {
	vs := &viewServer{selected: map[string]int{}, viewed: map[string]int64{"token-bob": 1500}, puts: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(vs.serve))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)
	client := plexclient.NewFromHTTP(base, masked.NewSecret("token-admin"), plexclient.Options{HTTP: srv.Client()})

	c := cache.New()
	c.SetUserTokens(map[string]string{"2": "token-bob"})
	mgr := users.NewManager(c, nil)
	mgr.Init(&plex.User{ID: "1", Name: "admin"})
	mgr.LoadFromCache()
	japanese := &streams.Stream{}
	japanese.LanguageCode = "jpn"
	for _, uid := range []string{"1", "2"} {
		c.RecordIntent(uid, "1001", streams.NewIntent(streams.Pair{Audio: japanese}, streams.Anchor{}, 1000))
	}
	syncer := tracksync.New(tracksync.Config{UpdateLevel: tracksync.LevelShow, UpdateStrategy: tracksync.StrategyAll, SeedNewEpisodes: true},
		tracksync.Deps{Cache: c, Users: mgr, UserClient: func(id string) tracksync.PlexReadWriter {
			if uc := mgr.ClientForUser(id, client); uc != nil {
				return uc
			}
			return nil
		}})
	adapter := &notifyAdapter{syncer: syncer, cfg: &config{}, users: mgr, client: client, cache: c}

	adapter.OnTimeline(t.Context(), []notify.TimelineEntry{{ItemID: "2001", Type: 4, MetadataState: "updated"}})

	vs.mu.Lock()
	defer vs.mu.Unlock()
	if got := vs.puts["token-bob"]; got != 0 {
		t.Errorf("writes for the user who played the episode after the choice = %d, want 0", got)
	}
	if got := vs.selected["token-admin"]; got != 9001 {
		t.Errorf("admin audio = %d, want 9001 (Japanese): the admin never played it", got)
	}
}

func TestResolvePlayEventUser_sessionResolvesNonAdmin(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[` +
			`{"User":{"id":"9","title":"bob"},"Player":{"machineIdentifier":"mac-B"}}]}}`))
	}))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)
	adapter := &notifyAdapter{
		cfg:    &config{},
		client: plexclient.NewFromHTTP(base, masked.NewSecret("test-token"), plexclient.Options{HTTP: srv.Client()}),
	}

	uid, uname, ok := adapter.resolvePlayEventUser(t.Context(),
		notify.PlayEvent{State: "playing", RatingKey: "100", ClientIdentifier: "mac-B"})

	if !ok || uid != "9" || uname != "bob" {
		t.Errorf("resolvePlayEventUser = (%q, %q, %v), want (9, bob, true); the fail-closed skip must NOT fire when the session resolves to a real user", uid, uname, ok)
	}
}

func TestResolvePlayEventUser_unresolvedSessionFailsClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
	}))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)
	adapter := &notifyAdapter{
		cfg:    &config{},
		client: plexclient.NewFromHTTP(base, masked.NewSecret("test-token"), plexclient.Options{HTTP: srv.Client()}),
	}

	uid, uname, ok := adapter.resolvePlayEventUser(t.Context(),
		notify.PlayEvent{State: "playing", RatingKey: "100", ClientIdentifier: "mac-missing"})

	if ok {
		t.Errorf("resolvePlayEventUser ok = true for an unresolved session, got (%q, %q); an unresolved session must fail closed (skip), not fall back to admin", uid, uname)
	}
}

// captureLogs redirects the default logger at level for the test and returns
// the buffer holding everything written to it.
func captureLogs(t *testing.T, level slog.Level) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	capture.SwapDefault(t, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: level})))
	return &buf
}

func TestSkipUnattributedPlayEvent_singleSkipDoesNotWarn(t *testing.T) {
	buf := captureLogs(t, slog.LevelDebug)
	adapter := &notifyAdapter{cfg: &config{}, resolveStalls: &resolveStallCounter{}}

	adapter.skipUnattributedPlayEvent(
		notify.PlayEvent{State: "playing", RatingKey: "100", ClientIdentifier: "mac-A"},
		errUnattributedNoClient,
	)

	out := buf.String()
	if strings.Contains(out, "level=WARN") {
		t.Errorf("a single unattributed play event logged at WARN: %q\nPlex announces playback up to 31s before the session is queryable and idle web clients re-announce finished items, so one skip is expected and self-healing; WARN here is the defect this change removed", out)
	}
	if !strings.Contains(out, "level=DEBUG") {
		t.Errorf("the skip left no DEBUG record, so a real stall would be undiagnosable: %q", out)
	}
	for _, want := range []string{"client=mac-A", "key=100", "state=playing"} {
		if !strings.Contains(out, want) {
			t.Errorf("skip record is missing %q, which the RCA needed to tell a start race from a stale client: %q", want, out)
		}
	}
}

// errSessionsUnreadable stands for the class the resolver must treat as
// evidence: the active-session list could not be read at all.
var errSessionsUnreadable = errors.New("fetching sessions: connection refused")

// absentFor builds the error UserFromSession returns when it read the
// session list and that client was not in it.
func absentFor(client string) error {
	return fmt.Errorf("%w: %q", plex.ErrNoSessionForClient, client)
}

// playingBy builds the event shape the absence arm counts: playing, so
// it is not excluded as paused, with the pair identity under test.
func playingBy(client, ratingKey string) notify.PlayEvent {
	return notify.PlayEvent{State: "playing", RatingKey: ratingKey, ClientIdentifier: client}
}

func TestSkipUnattributedPlayEvent_singleClientAbsenceNeverWarns(t *testing.T) {
	buf := captureLogs(t, slog.LevelDebug)
	adapter := &notifyAdapter{cfg: &config{}, resolveStalls: &resolveStallCounter{}}
	ev := notify.PlayEvent{State: "paused", RatingKey: "716655", ClientIdentifier: "mac-zombie"}

	// The 2026-08-30 false alert: Plex removed this client's session
	// mid-film and the client kept announcing the same paused item every
	// 20s, so a run built up with nobody else watching to clear it. The
	// session list was readable throughout, so nothing was wrong with
	// resolution and there was nothing for an operator to do.
	for range resolveStallThreshold * 3 {
		adapter.skipUnattributedPlayEvent(ev, absentFor("mac-zombie"))
	}

	if strings.Contains(buf.String(), "level=WARN") {
		t.Errorf("a run confined to ONE client absent from a readable session list escalated to WARN: %q\nOne client missing is that client (a start race, a stale tab, a session Plex removed); it is not evidence the resolver is broken, and paging on it sends the operator to check a token and an endpoint that are both fine", buf.String())
	}
}

func TestSkipUnattributedPlayEvent_warnsOnceWhenEveryClientIsAbsent(t *testing.T) {
	buf := captureLogs(t, slog.LevelDebug)
	adapter := &notifyAdapter{cfg: &config{}, resolveStalls: &resolveStallCounter{}}

	// Every client that plays is missing from a session list that reads
	// fine: the join itself is failing, which no single client explains.
	// Well past the threshold, because a stall must cost one line and not
	// one per notification.
	for i := range resolveStallThreshold * 3 {
		client := fmt.Sprintf("mac-%d", i%resolveAbsentPairThreshold)
		adapter.skipUnattributedPlayEvent(
			notify.PlayEvent{State: "playing", RatingKey: "100", ClientIdentifier: client},
			absentFor(client),
		)
	}

	if got := strings.Count(buf.String(), "level=WARN"); got != 1 {
		t.Errorf("WARN lines = %d, want exactly 1 for a single sustained stall; a per-notification WARN is the noise this signal exists to avoid", got)
	}
	if !strings.Contains(buf.String(), "user resolution stalled") {
		t.Errorf("every client absent from a readable session list did not report a stall, so a broken join is now silent: %q", buf.String())
	}
	if !strings.Contains(buf.String(), "cause="+string(causeAllClientsAbsent)) {
		t.Errorf("the stall did not name its ground, so the operator cannot tell which of the two remedies applies: %q", buf.String())
	}
}

func TestSkipUnattributedPlayEvent_warnsWhenSessionsUnreadableFromOneClient(t *testing.T) {
	buf := captureLogs(t, slog.LevelDebug)
	adapter := &notifyAdapter{cfg: &config{}, resolveStalls: &resolveStallCounter{}}
	ev := notify.PlayEvent{State: "playing", RatingKey: "100", ClientIdentifier: "mac-only"}

	// The single-viewer case the client-spread rule alone would miss: one
	// household, one stream, and the session list stops answering. Nothing
	// can be attributed while that holds, so it escalates on its own.
	for range resolveStallThreshold {
		adapter.skipUnattributedPlayEvent(ev, errSessionsUnreadable)
	}

	if got := strings.Count(buf.String(), "level=WARN"); got != 1 {
		t.Errorf("WARN lines = %d, want exactly 1; an unreadable session list is the operator-actionable state and must report even when only one client is playing", got)
	}
	if !strings.Contains(buf.String(), "cause="+string(causeSessionsUnreadable)) {
		t.Errorf("the stall did not name an unreadable session list, so the published advice (check the token, check the endpoint) is attached to the wrong state: %q", buf.String())
	}
}

func TestSkipUnattributedPlayEvent_oneReadFailureInABenignRunDoesNotWarn(t *testing.T) {
	buf := captureLogs(t, slog.LevelDebug)
	adapter := &notifyAdapter{cfg: &config{}, resolveStalls: &resolveStallCounter{}}
	ev := notify.PlayEvent{State: "paused", RatingKey: "716655", ClientIdentifier: "mac-zombie"}

	// A transient read failure lands in the middle of a zombie's run. It
	// must not turn that run into an unreachable-endpoint report: a blip
	// is one sample, and Plex reachability has its own alerting.
	for i := range resolveStallThreshold * 2 {
		cause := absentFor("mac-zombie")
		if i == resolveStallThreshold/2 {
			cause = errSessionsUnreadable
		}
		adapter.skipUnattributedPlayEvent(ev, cause)
	}

	if strings.Contains(buf.String(), "level=WARN") {
		t.Errorf("one transient read failure inside a single-client absence run escalated it: %q\nThe unreadable arm must measure a SUSTAINED run, or the false alert this signal was fixed for returns whenever the network hiccups once", buf.String())
	}
}

func TestSkipUnattributedPlayEvent_pausedClientsNeverWarnHoweverManyOfThem(t *testing.T) {
	buf := captureLogs(t, slog.LevelDebug)
	adapter := &notifyAdapter{cfg: &config{}, resolveStalls: &resolveStallCounter{}}

	// Plex terminated a paused session ("Playback has been paused for too
	// long") and the client kept announcing the same paused item every
	// 10s while a second idle client did the same. A paused client has no
	// new playback to attribute, so failing to attribute it is not
	// evidence about resolution however many clients are doing it.
	for i := range resolveStallThreshold * 4 {
		client := fmt.Sprintf("zombie-%d", i%3)
		adapter.skipUnattributedPlayEvent(
			notify.PlayEvent{State: "paused", RatingKey: "722798", ClientIdentifier: client},
			absentFor(client),
		)
	}

	if strings.Contains(buf.String(), "level=WARN") {
		t.Errorf("a run of PAUSED clients absent from a readable session list escalated: %q\nPaused playback carries nothing to propagate, so this pages an operator to check a token and an endpoint that are both fine", buf.String())
	}
}

func TestSkipUnattributedPlayEvent_oneItemOnOneClientNeverWarns(t *testing.T) {
	buf := captureLogs(t, slog.LevelDebug)
	adapter := &notifyAdapter{cfg: &config{}, resolveStalls: &resolveStallCounter{}}
	ev := notify.PlayEvent{State: "playing", RatingKey: "716655", ClientIdentifier: "chrome-tab"}

	// An idle browser tab re-announcing one finished item, measured at 19
	// skips for a single ratingKey spanning 73 hours. It is one absent
	// thing however long it runs, so run length must not decide.
	for range resolveStallThreshold * 4 {
		adapter.skipUnattributedPlayEvent(ev, absentFor("chrome-tab"))
	}

	if strings.Contains(buf.String(), "level=WARN") {
		t.Errorf("a long run confined to ONE client and ONE item escalated: %q\nA stale announcer is one absent thing, and counting its repetitions is what made run length look like evidence", buf.String())
	}
}

func TestSkipUnattributedPlayEvent_clientlessEventsAreNotExtraClients(t *testing.T) {
	buf := captureLogs(t, slog.LevelDebug)
	adapter := &notifyAdapter{cfg: &config{}, resolveStalls: &resolveStallCounter{}}

	// A notification carrying no clientIdentifier cannot be joined at
	// all, and it must not read as another absent client beside the one
	// real client in the run. Interleaved, because the defect needed a
	// named client present for the empty one to differ from.
	for i := range resolveStallThreshold * 2 {
		ev := notify.PlayEvent{State: "playing", RatingKey: "100", ClientIdentifier: "mac-A"}
		cause := absentFor("mac-A")
		if i%2 == 1 {
			ev = notify.PlayEvent{State: "playing", RatingKey: "100"}
			cause = errUnattributedNoClient
		}
		adapter.skipUnattributedPlayEvent(ev, cause)
	}

	if strings.Contains(buf.String(), "level=WARN") {
		t.Errorf("one real client interleaved with client-less notifications escalated: %q\nAn absent identifier is a recognisable condition, not a second absent client, and treating it as one satisfies the spread rule by itself", buf.String())
	}
}

func TestResolveStallCounter_thresholdAndRecovery(t *testing.T) {
	c := &resolveStallCounter{}
	ev := playingBy("mac-A", "100")

	// One below the threshold must stay quiet.
	for i := 1; i < resolveStallThreshold; i++ {
		if v := c.miss(ev, true); v.stalled {
			t.Fatalf("miss %d of %d reported a stall; the expected races (longest measured run: 12) must never escalate", v.consecutive, resolveStallThreshold)
		}
	}
	v := c.miss(ev, true)
	if !v.stalled || v.consecutive != resolveStallThreshold {
		t.Errorf("miss at the threshold = (%v, %d), want (true, %d)", v.stalled, v.consecutive, resolveStallThreshold)
	}
	if v.cause != causeSessionsUnreadable {
		t.Errorf("cause at the threshold = %q, want %q", v.cause, causeSessionsUnreadable)
	}
	if again := c.miss(ev, true); again.stalled {
		t.Error("a second stall was reported without an intervening success; the warn must fire once per stall")
	}

	r := c.success()
	if !r.recovered || r.after != resolveStallThreshold+1 {
		t.Errorf("success after a warned stall = (%v, %d), want (true, %d); recovery must be a positive log line, not the absence of one", r.recovered, r.after, resolveStallThreshold+1)
	}
	// The run is cleared, so the next stall must be able to fire again.
	for range resolveStallThreshold {
		v = c.miss(ev, true)
	}
	if !v.stalled {
		t.Error("the counter did not re-arm after recovery, so a second outage would be silent")
	}
}

func TestResolveStallCounter_distinctPairsDecideAnAbsenceRun(t *testing.T) {
	// One pair absent is that client or that item, however long it
	// repeats. This is the arm that stops a zombie or a stale tab paging.
	one := &resolveStallCounter{}
	for range resolveStallThreshold * 2 {
		if v := one.miss(playingBy("mac-A", "100"), false); v.stalled {
			t.Fatalf("a %d-long absence run on ONE (client, item) pair escalated; repetition is not spread", v.consecutive)
		}
	}

	// One short of the pair threshold is still not the join failing: a
	// household can have several stale devices at once, which is exactly
	// what the 2026-09-14 false alert was.
	near := &resolveStallCounter{}
	for i := range resolveAbsentPairThreshold - 1 {
		if v := near.miss(playingBy(fmt.Sprintf("mac-%d", i), "100"), false); v.stalled {
			t.Fatalf("%d distinct pairs escalated, one short of the %d-pair threshold", v.absentPairs, resolveAbsentPairThreshold)
		}
	}

	// At the threshold, no single client or item explains it.
	var v stallVerdict
	spread := &resolveStallCounter{}
	for i := range resolveAbsentPairThreshold {
		v = spread.miss(playingBy(fmt.Sprintf("mac-%d", i), "100"), false)
	}
	if !v.stalled {
		t.Errorf("%d distinct absent pairs did not escalate; nothing local explains a readable list carrying none of them", v.absentPairs)
	}
	if v.cause != causeAllClientsAbsent {
		t.Errorf("cause for a multi-pair absence run = %q, want %q", v.cause, causeAllClientsAbsent)
	}

	// A pair is (client, item), so one client cycling items counts too.
	items := &resolveStallCounter{}
	for i := range resolveAbsentPairThreshold {
		v = items.miss(playingBy("mac-A", fmt.Sprintf("%d", i)), false)
	}
	if !v.stalled {
		t.Error("one client absent for every item it played did not escalate; that client resolves for nothing, which the item axis is there to see")
	}
}

func TestResolveStallCounter_pausedEventsNeverJoinTheAbsentPairs(t *testing.T) {
	// A paused client has no new selection to attribute, so it cannot
	// contribute a pair however many distinct clients are paused.
	c := &resolveStallCounter{}
	for i := range resolveStallThreshold * 2 {
		ev := notify.PlayEvent{
			State: "paused", RatingKey: "722798",
			ClientIdentifier: fmt.Sprintf("zombie-%d", i),
		}
		if v := c.miss(ev, false); v.stalled {
			t.Fatalf("%d paused clients escalated the absence arm", v.absentPairs)
		}
	}

	// The unreadable arm must still count them: an unreadable session
	// list is unreadable whatever state the announcement carries.
	unreadable := &resolveStallCounter{}
	var v stallVerdict
	for range resolveStallThreshold {
		v = unreadable.miss(notify.PlayEvent{State: "paused", RatingKey: "1", ClientIdentifier: "mac-A"}, true)
	}
	if !v.stalled || v.cause != causeSessionsUnreadable {
		t.Errorf("a sustained unreadable run of paused events = (%v, %q), want (true, %q); excluding paused from the absence arm must not blind the read arm", v.stalled, v.cause, causeSessionsUnreadable)
	}
}

func TestResolveStallCounter_anEmptyClientIsNotASecondClient(t *testing.T) {
	// A notification carrying no clientIdentifier is one recognisable
	// condition, not a distinct client per event. Counting each as new
	// would make a run of them look like a failure across every client.
	c := &resolveStallCounter{}
	for range resolveStallThreshold * 2 {
		if v := c.miss(playingBy("", "100"), false); v.stalled {
			t.Fatalf("a %d-long run of client-less notifications escalated as if many clients were absent", v.consecutive)
		}
	}
}

func TestResolveStallCounter_recoveryCarriesHowLongTheStallStood(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &resolveStallCounter{}
		ev := playingBy("mac-A", "100")
		for range resolveStallThreshold {
			c.miss(ev, true)
		}
		time.Sleep(7 * time.Minute)
		c.miss(ev, true)
		time.Sleep(3 * time.Minute)
		if r := c.success(); !r.recovered || r.duration != 10*time.Minute {
			t.Errorf("success = (%v, %v), want (true, 10m0s) from the stall report to the success", r.recovered, r.duration)
		}
	})
}

func TestResolveStallCounter_successClearsTheAbsentPairs(t *testing.T) {
	// A success ends the run, so pairs seen before it must not combine
	// with pairs seen after into a false spread.
	c := &resolveStallCounter{}
	for i := range resolveAbsentPairThreshold - 1 {
		c.miss(playingBy(fmt.Sprintf("before-%d", i), "100"), false)
	}
	c.success()
	for i := range resolveAbsentPairThreshold - 1 {
		if v := c.miss(playingBy(fmt.Sprintf("after-%d", i), "100"), false); v.stalled {
			t.Fatalf("%d pairs escalated because pairs from BEFORE the last success were still counted", v.absentPairs)
		}
	}
}

func TestResolveStallCounter_successWithoutStallIsNotRecovery(t *testing.T) {
	c := &resolveStallCounter{}
	c.miss(playingBy("mac-A", "100"), false) // a normal race, well below the threshold

	if c.success().recovered {
		t.Error("a success after an ordinary sub-threshold race reported recovery; nothing warned, so nothing recovered")
	}
}

func TestResolveStallCounter_nilCountsNothing(t *testing.T) {
	// The resolver is exercised by tests that build no composition root,
	// so a nil counter must be inert rather than panic.
	var c *resolveStallCounter
	for range resolveStallThreshold + 1 {
		if v := c.miss(playingBy("mac-A", "100"), true); v.stalled {
			t.Fatal("a nil counter escalated")
		}
	}
	if c.success().recovered {
		t.Error("a nil counter reported recovery")
	}
}

func TestResolvePlayEventUser_unresolvedSessionCountsTowardStall(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[]}}`))
	}))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)
	counter := &resolveStallCounter{}
	adapter := &notifyAdapter{
		cfg:           &config{},
		client:        plexclient.NewFromHTTP(base, masked.NewSecret("test-token"), plexclient.Options{HTTP: srv.Client()}),
		resolveStalls: counter,
	}

	// The session list reads fine and carries nothing, so each lookup is
	// an absence. Driving only the production resolver must reach the
	// stall, rather than needing the counter's own API to get there.
	buf := captureLogs(t, slog.LevelDebug)
	for i := range resolveAbsentPairThreshold {
		adapter.resolvePlayEventUser(t.Context(),
			notify.PlayEvent{State: "playing", RatingKey: "100", ClientIdentifier: fmt.Sprintf("mac-%d", i)})
	}
	if !strings.Contains(buf.String(), "user resolution stalled") {
		t.Errorf("session-lookup absences did not accumulate toward the stall signal: %q\nA real lookup failure must reach the threshold through the production resolver", buf.String())
	}
	if !strings.Contains(buf.String(), "cause="+string(causeAllClientsAbsent)) {
		t.Errorf("cause was not %q; every client was absent from a list the resolver could read: %q", causeAllClientsAbsent, buf.String())
	}
}

func TestResolvePlayEventUser_successClearsTheStallRun(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[` +
			`{"User":{"id":"9","title":"bob"},"Player":{"machineIdentifier":"mac-B"}}]}}`))
	}))
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)
	counter := &resolveStallCounter{}
	adapter := &notifyAdapter{
		cfg:           &config{},
		client:        plexclient.NewFromHTTP(base, masked.NewSecret("test-token"), plexclient.Options{HTTP: srv.Client()}),
		resolveStalls: counter,
	}
	// A start race: the event is unattributed, then the same client
	// resolves on a later notification, which is how production recovers.
	adapter.skipUnattributedPlayEvent(notify.PlayEvent{ClientIdentifier: "mac-B"}, errUnattributedNoClient)

	if _, _, ok := adapter.resolvePlayEventUser(t.Context(),
		notify.PlayEvent{State: "playing", RatingKey: "100", ClientIdentifier: "mac-B"}); !ok {
		t.Fatal("resolvePlayEventUser did not attribute a resolvable session")
	}
	if v := counter.miss(playingBy("mac-B", "100"), false); v.stalled || v.consecutive != 1 {
		t.Errorf("run after a success = (%v, %d), want (false, 1); a success must clear the run or transient races accumulate into a false stall", v.stalled, v.consecutive)
	}
}

// ---------------------------------------------------------------------------
// isFatalStartupError (degraded-start classifier)
// ---------------------------------------------------------------------------

func TestIsFatalStartupError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"bad token 401 is fatal", &plex.HTTPStatusError{Code: 401, Method: "GET", Path: "/myplex/account"}, true},
		{"forbidden 403 is fatal", &plex.HTTPStatusError{Code: 403, Method: "GET", Path: "/"}, true},
		{"other 4xx is fatal", &plex.HTTPStatusError{Code: 400, Method: "GET", Path: "/"}, true},
		{"503 is transient", &plex.HTTPStatusError{Code: 503, Method: "GET", Path: "/"}, false},
		{"500 is transient", &plex.HTTPStatusError{Code: 500, Method: "GET", Path: "/"}, false},
		{"a repeating 501 is fatal", &plex.HTTPStatusError{Code: 501, Method: "GET", Path: "/"}, true},
		{"429 rate limited is fatal", &plex.HTTPStatusError{Code: 429, Method: "GET", Path: "/"}, true},
		{"408 request timeout is transient", &plex.HTTPStatusError{Code: 408, Method: "GET", Path: "/"}, false},
		{"an identity route this server does not serve is fatal", fmt.Errorf("connecting to plex server: %w", plexapi.ErrRouteNotServed), true},
		{"a 404 nothing Plex answered is fatal", &plex.HTTPStatusError{Code: 404, Method: "GET", Path: "/"}, true},
		{"a 200 answer the library does not call transient is fatal", fmt.Errorf("connecting to plex server: %w", &plexapi.UnknownAnswerError{Method: "GET", Path: "/", Code: 200}), true},
		{"a 404 read the library calls transient is not fatal", fmt.Errorf("connecting to plex server: %w", &plexapi.UnknownAnswerError{Method: "GET", Path: "/", Code: 404}), false},
		{"unknown CA is fatal", fmt.Errorf("connecting to plex server: %w", &url.Error{Op: "Get", URL: "https://plex:32400/", Err: x509.UnknownAuthorityError{}}), true},
		{"cert verification error is fatal", fmt.Errorf("connecting to plex server: %w", &url.Error{Op: "Get", URL: "https://plex:32400/", Err: &tls.CertificateVerificationError{Err: errors.New("x509: certificate has expired or is not yet valid")}}), true},
		{"a peer that does not speak TLS is fatal", fmt.Errorf("connecting to plex server: %w", &url.Error{Op: "Get", URL: "https://plex:32400/", Err: tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}}), true},
		{"a fatal TLS alert is fatal", fmt.Errorf("connecting to plex server: %w", &url.Error{Op: "Get", URL: "https://plex:32400/", Err: &net.OpError{Op: "remote error", Err: errors.New("tls: certificate required")}}), true},
		{"plain HTTP answer to https is fatal", fmt.Errorf("connecting to plex server: %w", &url.Error{Op: "Get", URL: "https://plex:32400/", Err: http.ErrSchemeMismatch}), true},
		{"connection refused is transient", fmt.Errorf("connecting to plex server: %w", &url.Error{Op: "Get", URL: "http://127.0.0.1:1/", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}), false},
		{"dns failure is transient", fmt.Errorf("connecting to plex server: %w", &url.Error{Op: "Get", URL: "https://plex:32400/", Err: &net.DNSError{Err: "no such host", Name: "plex", IsNotFound: true}}), false},
		{"wrapped 401 is fatal", fmt.Errorf("resolving admin user: %w", &plex.HTTPStatusError{Code: 401, Method: "GET", Path: "/myplex/account"}), true},
		{"nil is not fatal", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isFatalStartupError(tt.err); got != tt.want {
				t.Errorf("isFatalStartupError(%v) = %v, want %v", tt.err, got, tt.want)
			}
			// plexapi hands a transport error on reduced by httpclient.LogSafeError.
			if _, ok := errors.AsType[*url.Error](tt.err); ok {
				if got := isFatalStartupError(httpclient.LogSafeError(tt.err)); got != tt.want {
					t.Errorf("isFatalStartupError(LogSafeError(%v)) = %v, want %v", tt.err, got, tt.want)
				}
			}
		})
	}
}

func TestIsFatalStartupErrorFollowsIsTransient(t *testing.T) {
	for _, code := range []int{408, 429, 500, 501, 503, 511, 401} {
		statusErr := &plex.HTTPStatusError{Code: code, Method: "GET", Path: "/"}
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			if got, want := isFatalStartupError(statusErr), !statusErr.IsTransient(); got != want {
				t.Errorf("isFatalStartupError(%d) = %v, want %v (the inverse of plexapi IsTransient)", code, got, want)
			}
		})
	}
}

func TestCheckCacheDirStopsOnAMissingFolder(t *testing.T) {
	rec := capture.Default(t)
	dir := filepath.Join(t.TempDir(), "config")
	drained := false
	if code, ok := checkCacheDir(t.Context(), dir, cache.CheckDir, func() { drained = true }); code != 1 || ok || !drained {
		t.Errorf("checkCacheDir(a missing folder) = code %d, ok %v, drained %v; want 1, false, true", code, ok, drained)
	}
	var errs []slog.Record
	for _, r := range rec.Records() {
		if r.Level == slog.LevelError {
			errs = append(errs, r)
		}
	}
	if len(errs) != 1 {
		t.Fatalf("checkCacheDir(a missing folder) logged %d ERROR lines, want 1: %v", len(errs), rec.Messages())
	}
	if want := "cache directory cannot be used"; errs[0].Message != want {
		t.Errorf("the ERROR line reads %q, want %q", errs[0].Message, want)
	}
	var cause error
	errs[0].Attrs(func(a slog.Attr) bool {
		if a.Key == "error" {
			cause, _ = a.Value.Any().(error)
		}
		return true
	})
	if !errors.Is(cause, fs.ErrNotExist) {
		t.Errorf("the ERROR line's error = %v, want the missing folder's cause", cause)
	}
}

func TestCheckCacheDirStopsOnShutdown(t *testing.T) {
	rec := capture.Default(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	drained := false
	if code, ok := checkCacheDir(ctx, t.TempDir(), cache.CheckDir, func() { drained = true }); code != 0 || ok || !drained {
		t.Errorf("checkCacheDir(a cancelled start) = code %d, ok %v, drained %v; want 0, false, true", code, ok, drained)
	}
	if n := rec.CountLevel(slog.LevelError, ""); n != 0 {
		t.Errorf("a shutdown before the check logged %d ERROR lines: %v", n, rec.Messages())
	}
}

func TestCheckCacheDirStopsOnShutdownDuringAPassingCheck(t *testing.T) {
	rec := capture.Default(t)
	ctx, cancel := context.WithCancel(t.Context())
	check := func(context.Context, string) error {
		cancel()
		return nil
	}
	drained := false
	if code, ok := checkCacheDir(ctx, t.TempDir(), check, func() { drained = true }); code != 0 || ok || !drained {
		t.Errorf("checkCacheDir(a shutdown during a passing check) = code %d, ok %v, drained %v; want 0, false, true", code, ok, drained)
	}
	if n := rec.CountLevel(slog.LevelError, ""); n != 0 {
		t.Errorf("a shutdown during a passing check logged %d ERROR lines: %v", n, rec.Messages())
	}
	if n := rec.CountExact("shutdown requested during startup"); n != 1 {
		t.Errorf("a shutdown during a passing check logged %d shutdown lines, want 1: %v", n, rec.Messages())
	}
}

// inheritedEnv returns the parent's environment without the entries whose
// name, upper-cased, starts with one of prefixes. Windows ignores the case of
// a name, so an inherited plex_url_file would otherwise configure a child.
func inheritedEnv(prefixes []string) []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		upper := strings.ToUpper(name) + "="
		drop := false
		for _, p := range prefixes {
			drop = drop || strings.HasPrefix(upper, p)
		}
		if !drop {
			env = append(env, kv)
		}
	}
	return env
}

// TestLoadConfigRefusalIsOneErrorRecord runs loadConfig in a child and
// requires each refusal to exit 1 with empty stdout and a stderr of exactly
// one ERROR record with only the listed attributes, after the WARN a row names
// in before. Under LOG_LEVEL=error+1 a record shows only if it is logged
// before LOG_LEVEL applies.
func TestLoadConfigRefusalIsOneErrorRecord(t *testing.T) {
	const (
		token     = "sentinel-record-token"
		proxyPass = "sentinel-proxy-pass"
		proxyHost = "sentinel-proxy-host.example"
	)
	missingBase := "plex-token-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	missing := filepath.Join(t.TempDir(), missingBase)
	cases := []struct {
		name   string
		env    []string
		before string
		record string
	}{
		{
			name:   "blank PLEX_URL_FILE beside a working token",
			env:    []string{"PLEX_URL_FILE=", "PLEX_TOKEN=" + token},
			before: `msg=envx.secret.key_ignored key=PLEX_URL file_key=PLEX_URL_FILE`,
			record: `msg="required environment variable is missing or unreadable" key=PLEX_URL error="secret PLEX_URL from PLEX_URL_FILE: secret file path is blank; set PLEX_URL_FILE to the secret file's path, or unset it to use PLEX_URL"`,
		},
		{
			name:   "blank PLEX_TOKEN_FILE beside PLEX_TOKEN",
			env:    []string{"PLEX_TOKEN=" + token, "PLEX_TOKEN_FILE="},
			before: `msg=envx.secret.key_ignored key=PLEX_TOKEN file_key=PLEX_TOKEN_FILE`,
			record: `msg="required environment variable is missing or unreadable" key=PLEX_TOKEN error="secret PLEX_TOKEN from PLEX_TOKEN_FILE: secret file path is blank; set PLEX_TOKEN_FILE to the secret file's path, or unset it to use PLEX_TOKEN"`,
		},
		{
			name:   "missing PLEX_TOKEN_FILE beside PLEX_TOKEN",
			env:    []string{"PLEX_TOKEN=" + token, "PLEX_TOKEN_FILE=" + missing},
			before: `msg=envx.secret.key_ignored key=PLEX_TOKEN file_key=PLEX_TOKEN_FILE`,
			// The reason after "open: " is the platform's own wording.
			record: `msg="required environment variable is missing or unreadable" key=PLEX_TOKEN error="secret PLEX_TOKEN from PLEX_TOKEN_FILE: secret file could not be read: open: [^"\r\n]+; point PLEX_TOKEN_FILE at a readable regular file"`,
		},
		{
			name:   "empty PLEX_TOKEN",
			env:    []string{"PLEX_TOKEN="},
			record: `msg="required environment variable is missing or unreadable" key=PLEX_TOKEN error="secret PLEX_TOKEN: secret is blank \(no visible character\); set PLEX_TOKEN to the secret, or PLEX_TOKEN_FILE to its file's path"`,
		},
		{
			name:   "empty PLEX_URL",
			env:    []string{"PLEX_URL=", "PLEX_TOKEN=" + token},
			record: `msg="required environment variable is missing or unreadable" key=PLEX_URL error="secret PLEX_URL: secret is blank \(no visible character\); set PLEX_URL to the secret, or PLEX_URL_FILE to its file's path"`,
		},
		{
			name:   "whitespace-only PLEX_TOKEN",
			env:    []string{"PLEX_TOKEN=   "},
			record: `msg="required environment variable is missing or unreadable" key=PLEX_TOKEN error="secret PLEX_TOKEN: secret is blank \(no visible character\); set PLEX_TOKEN to the secret, or PLEX_TOKEN_FILE to its file's path"`,
		},
		{
			name:   "a byte-order mark alone in PLEX_URL",
			env:    []string{"PLEX_URL=\ufeff", "PLEX_TOKEN=" + token},
			record: `msg="required environment variable is missing or unreadable" key=PLEX_URL error="secret PLEX_URL: secret is blank \(no visible character\); set PLEX_URL to the secret, or PLEX_URL_FILE to its file's path"`,
		},
		{
			name:   "HTTPS_PROXY without a scheme",
			env:    []string{"PLEX_TOKEN=" + token, "HTTPS_PROXY=user:" + proxyPass + "@" + proxyHost + ":3128"},
			record: `msg="invalid proxy setting" error="environment variable HTTPS_PROXY: not a valid proxy setting"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, stdout, err := runConfigChild(t, append([]string{"PLEX_URL=http://plex:32400", "LOG_LEVEL=error+1"}, tc.env...))
			exitErr, ok := errors.AsType[*exec.ExitError](err)
			if !ok || exitErr.ExitCode() != 1 {
				t.Fatalf("loadConfig child = %v, want exit status 1; stderr %q, stdout %q", err, out, stdout)
			}
			if stdout != "" {
				t.Errorf("stdout %q, want it empty", stdout)
			}
			before := ""
			if tc.before != "" {
				before = `time=\S+ level=WARN ` + regexp.QuoteMeta(tc.before) + `\n`
			}
			want := regexp.MustCompile(`\A` + before + `time=\S+ level=ERROR ` + tc.record + `\n\z`)
			if !want.MatchString(out) {
				t.Errorf("stderr %q, want exactly one ERROR record, after the WARN a row names, matching %q", out, want)
			}
			if strings.Contains(out, "unrecognized reason") {
				t.Errorf("stderr %q, want a recognized open failure reason", out)
			}
			for _, secret := range []string{token, missingBase, filepath.Dir(missing), proxyPass, proxyHost} {
				if strings.Contains(out, secret) {
					t.Errorf("stderr %q carries %q", out, secret)
				}
			}
		})
	}
}

// setPlexEnv sets PLEX_URL to url and PLEX_TOKEN to a test token, and unsets
// both _FILE variables, which would otherwise win or, blank, stop the start.
func setPlexEnv(t *testing.T, url string) {
	t.Helper()
	t.Setenv("PLEX_URL", url)
	t.Setenv("PLEX_TOKEN", "test-token")
	unsetEnv(t, "PLEX_URL_FILE")
	unsetEnv(t, "PLEX_TOKEN_FILE")
	unsetProxyEnv(t)
}

// unsetProxyEnv removes both spellings of the proxy settings, so an inherited
// proxy neither stops an in-process loadConfig nor configures it.
func unsetProxyEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"http_proxy", "HTTP_PROXY", "https_proxy", "HTTPS_PROXY", "no_proxy", "NO_PROXY"} {
		unsetEnv(t, k)
	}
}

// unsetEnv removes key for the test and restores it afterwards. An empty
// KEY_FILE is a configuration error to envx, so a test that wants the KEY
// channel alone removes the variable rather than blanking it.
func unsetEnv(t *testing.T, key string) {
	t.Helper()
	t.Setenv(key, "")
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unset %s: %v", key, err)
	}
}

// configChild selects TestLoadConfigProcess's child mode. A flag rather than an
// environment variable, so an inherited variable cannot turn an ordinary suite
// run into a child.
var configChild = flag.Bool("plex-language-sync.config-child", false,
	"run loadConfig once as a test's child process")

// TestLoadConfigProcess calls loadConfig once under configChild, for the tests
// that run it in a child process, and does nothing otherwise.
func TestLoadConfigProcess(t *testing.T) {
	if *configChild {
		loadConfig()
	}
}

// configEnvPrefixes are the inherited variables runConfigChild drops, so only
// the row's entries configure the child.
var configEnvPrefixes = []string{
	"PLEX_", "LOG_LEVEL=", "GORACE=", "UPDATE_LEVEL=", "UPDATE_STRATEGY=", "SUBTITLE_MATCH_TIER=",
	"DEEP_SCAN_INTERVAL=", "TRIGGER_ON_PLAY=", "TRIGGER_ON_SCAN=", "LEARN_LANGUAGE_PROFILES=",
	"HTTP_PROXY=", "HTTPS_PROXY=", "NO_PROXY=", "KEY_PATH=",
}

// runConfigChild runs TestLoadConfigProcess in a child whose environment is
// inheritedEnv(configEnvPrefixes) plus env. It returns the
// child's stderr, its stdout and cmd.Run's error.
func runConfigChild(t *testing.T, env []string) (stderr, stdout string, err error) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	cmd := exec.Command(os.Args[0], "-test.run=^TestLoadConfigProcess$", "-test.count=1", "-plex-language-sync.config-child")
	cmd.Env = append(inheritedEnv(configEnvPrefixes), "GORACE=atexit_sleep_ms=0")
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	return errBuf.String(), outBuf.String(), err
}

// TestLoadConfigWarningsOmitTheValue sets every warn-and-fall-back setting to
// a token and requires each warning to name its setting and default while the
// token appears nowhere in the output, since a miswired Compose entry such as
// LOG_LEVEL=${PLEX_TOKEN} would otherwise print the token.
func TestLoadConfigWarningsOmitTheValue(t *testing.T) {
	const token = "sentinel-misplaced-token"
	keys := []string{
		"LOG_LEVEL", "UPDATE_LEVEL", "UPDATE_STRATEGY", "SUBTITLE_MATCH_TIER", "DEEP_SCAN_INTERVAL",
		"TRIGGER_ON_PLAY", "TRIGGER_ON_SCAN", "LEARN_LANGUAGE_PROFILES",
	}
	env := []string{"PLEX_URL=http://plex:32400", "PLEX_TOKEN=x"}
	for _, k := range keys {
		env = append(env, k+"="+token)
	}
	out, stdout, err := runConfigChild(t, env)
	if err != nil {
		t.Fatalf("loadConfig child = %v, want success; stderr %q, stdout %q", err, out, stdout)
	}
	const boolWant = `reason="want true/1/yes/on or false/0/no/off"`
	records := map[string]string{
		`msg="invalid LOG_LEVEL, using default"`:                             `want="debug, info, warn or error, optionally with an offset such as warn+1" default=info`,
		`msg="invalid UPDATE_LEVEL, defaulting to show"`:                     `want="show or season"`,
		`msg="invalid UPDATE_STRATEGY, defaulting to all"`:                   `want="all or next"`,
		`msg="cannot parse SUBTITLE_MATCH_TIER, using default"`:              `want="identical, same-language, other-region, other-script, intelligible or shared-literacy" default=other-region`,
		`msg="cannot parse interval, using default" name=DEEP_SCAN_INTERVAL`: `default=24h0m0s`,
	}
	for _, k := range []string{"TRIGGER_ON_PLAY", "TRIGGER_ON_SCAN", "LEARN_LANGUAGE_PROFILES"} {
		records[`msg=envx.value.malformed key=`+k] = boolWant
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	for head, attrs := range records {
		want := " level=WARN " + head + " " + attrs
		if !slices.ContainsFunc(lines, func(l string) bool { return strings.HasSuffix(l, want) }) {
			t.Errorf("stderr %q, want a record ending %q", out, want)
		}
	}
	if all := out + stdout; strings.Contains(all, token) || strings.Contains(all, "value=") {
		t.Errorf("output %q carries the rejected value", all)
	}
}

// TestLoadSchedulerIntervalNegativeOmitsTheValue covers the negative-duration
// warning, which a token cannot reach through TestLoadConfigWarningsOmitTheValue.
func TestLoadSchedulerIntervalNegativeOmitsTheValue(t *testing.T) {
	buf := captureLogs(t, slog.LevelInfo)
	t.Setenv("DEEP_SCAN_INTERVAL", "-1234567h")
	if got, on := loadSchedulerInterval(); got != defaultSchedulerInterval || !on {
		t.Errorf("loadSchedulerInterval() = %v, %t, want the default, enabled", got, on)
	}
	out := buf.String()
	if !strings.Contains(out, `msg="interval is negative, using default" name=DEEP_SCAN_INTERVAL`) || strings.Contains(out, "1234567") {
		t.Errorf("negative interval warning %q, want the message without the value", out)
	}
}

func TestLoadConfigBoolSettings(t *testing.T) {
	keys := []string{"TRIGGER_ON_PLAY", "TRIGGER_ON_SCAN", "LEARN_LANGUAGE_PROFILES"}
	read := func() []bool {
		cfg := loadConfig()
		return []bool{cfg.triggerOnPlay, cfg.triggerOnScan, cfg.languageProfiles}
	}
	for _, tc := range []struct {
		val  string
		want bool
	}{
		{"maybe", true},
		{" off ", false},
		{"NO", false},
		{"Yes", true},
	} {
		t.Run(tc.val, func(t *testing.T) {
			setPlexEnv(t, "http://plex:32400")
			for _, key := range keys {
				t.Setenv(key, tc.val)
			}
			for i, got := range read() {
				if got != tc.want {
					t.Errorf("%s=%q read as %t, want %t", keys[i], tc.val, got, tc.want)
				}
			}
		})
	}
	for i, key := range keys {
		t.Run(key+" off alone", func(t *testing.T) {
			setPlexEnv(t, "http://plex:32400")
			for _, k := range keys {
				t.Setenv(k, "")
			}
			t.Setenv(key, "false")
			for j, got := range read() {
				if want := j != i; got != want {
					t.Errorf("%s=false: %s read as %t, want %t", key, keys[j], got, want)
				}
			}
		})
	}
}

// TestLogConfigHidesFreeFormSettings pins that the banner reports the CA path,
// KEY_PATH and the listen address as configured or unset, and the ignore lists as
// counts, so a token or its file's path set in one of them is not printed.
func TestLogConfigHidesFreeFormSettings(t *testing.T) {
	const token, path = "sentinel-banner-token", "/run/secrets/sentinel-token-file"
	buf := captureLogs(t, slog.LevelInfo)
	t.Setenv("KEY_PATH", path)
	logConfig(&config{
		plexToken: masked.NewSecret("x"), caCertPath: path, metricsListenAddr: token + ":9471",
		ignoreLabels: []string{token, "PLS_IGNORE"}, ignoreLibraries: []string{path},
	})
	out := buf.String()
	for _, w := range []string{"ca_cert_path=configured", "key_path=configured", "metrics_listen_addr=configured", "ignore_labels=2", "ignore_libraries=1"} {
		if !strings.Contains(out, w) {
			t.Errorf("logConfig = %q, want %q", out, w)
		}
	}
	if strings.Contains(out, token) || strings.Contains(out, path) {
		t.Errorf("logConfig = %q, carries a setting's value", out)
	}
	buf = captureLogs(t, slog.LevelInfo)
	t.Setenv("KEY_PATH", "")
	logConfig(&config{plexToken: masked.NewSecret("x"), keyPath: path})
	for _, w := range []string{"ca_cert_path=unset", "key_path=unset", "metrics_listen_addr=unset", "ignore_labels=0", "ignore_libraries=0"} {
		if out := buf.String(); !strings.Contains(out, w) {
			t.Errorf("logConfig(unset) = %q, want %q", out, w)
		}
	}
}

// TestLogConfigHidesPlexURL pins that the banner shows plex_url as configured,
// for an address carrying an X-Plex-Token query and for a token given as the
// address.
func TestLogConfigHidesPlexURL(t *testing.T) {
	const token = "sentinel-banner-token"
	for _, u := range []string{"https://plex.example:32400/?X-Plex-Token=" + token, token} {
		buf := captureLogs(t, slog.LevelInfo)
		logConfig(&config{plexURL: u, plexToken: masked.NewSecret("x")})
		out := buf.String()
		if strings.Contains(out, token) || !strings.Contains(out, "plex_url=configured") {
			t.Errorf("logConfig(plexURL %q) = %q, want plex_url=configured and no token", u, out)
		}
	}
}
