// config.go owns application configuration and env-var parsing for
// the composition root.
//
// The env-var contract (names, defaults, boolean parsing, _FILE secret
// handling, Go-duration DEEP_SCAN_INTERVAL parsing) is stable; the
// in-memory representation may evolve freely.

package main

import (
	"cmp"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cplieger/go/envx/v3"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/masked"
	"github.com/cplieger/go/slogx"
	"github.com/cplieger/langtag/v3"
	"github.com/cplieger/plex-language-sync/internal/tracksync"
)

// ---------------------------------------------------------------------------
// Defaults
// ---------------------------------------------------------------------------

const (
	defaultUpdateLevel       = tracksync.LevelShow
	defaultUpdateStrategy    = tracksync.StrategyAll
	defaultSchedulerInterval = 24 * time.Hour
)

// defaultSubtitleTier is the furthest a subtitle substitution reaches unless
// SUBTITLE_MATCH_TIER says otherwise. langtag defines other-region as "one
// language in two regional standards CLDR rates apart", so a pt-BR choice gets
// pt-PT subtitles, and an es-419 choice es-ES, when an episode has nothing
// closer. langtag owns what each tier accepts:
// https://github.com/cplieger/langtag#tiers
const defaultSubtitleTier = langtag.TierOtherRegion

// Default ignore labels applied when IGNORE_LABELS is not set.
const (
	labelPALIgnore = "PAL_IGNORE"
	labelPLSIgnore = "PLS_IGNORE"
)

// ---------------------------------------------------------------------------
// Configuration
// ---------------------------------------------------------------------------

type config struct {
	proxy             func(*http.Request) (*url.URL, error) // from HTTP_PROXY, HTTPS_PROXY, NO_PROXY; nil dials direct
	hostPolicy        *httpserver.HostPolicy                // the ops listener's Host allowlist, from ALLOWED_HOSTS
	plexURL           string
	plexToken         masked.Secret
	updateLevel       string // "show" or "season"
	updateStrategy    string // "all" or "next"
	caCertPath        string
	keyPath           string // the key file that seals user tokens; absolute
	metricsListenAddr string // empty: no ops listener
	ignoreLabels      []string
	ignoreLibraries   []string
	schedulerInterval time.Duration // deep-analysis cadence; 0 = disabled
	logLevel          slog.Level    // level installed from LOG_LEVEL
	subtitleTier      langtag.Tier  // furthest language distance for a subtitle match
	triggerOnPlay     bool
	triggerOnScan     bool
	schedulerEnabled  bool
	languageProfiles  bool
}

// loadConfig reads environment variables into a config value, applying
// the defaults and validation rules. On missing required vars or a
// malformed proxy setting it emits slog.Error and terminates the process
// via os.Exit(1).
func loadConfig() config {
	// Install the configured handler BEFORE the first envx read so a
	// malformed value warns through it rather than Go's pre-setup default
	// logger. The required settings, the proxy and ALLOWED_HOSTS are read at
	// this INFO level, before LOG_LEVEL applies, so no threshold can hide their
	// refusal or a dropped entry.
	levelVar := slogx.Setup(slogx.Options{Level: slog.LevelInfo})
	plexURL := requireEnv("PLEX_URL").Reveal()
	plexToken := requireEnv("PLEX_TOKEN")
	proxy := loadProxy()
	hostPolicy := loadHostPolicy()
	rawLevel := envx.String("LOG_LEVEL")
	logLevel, recognized := slogx.ParseLevel(rawLevel, slog.LevelInfo)
	if !recognized {
		slog.Warn("invalid LOG_LEVEL, using default",
			"want", "debug, info, warn or error, optionally with an offset such as warn+1", "default", "info")
	}
	levelVar.Set(logLevel)

	cfg := config{
		proxy:            proxy,
		hostPolicy:       hostPolicy,
		plexURL:          plexURL,
		plexToken:        plexToken,
		updateLevel:      cmp.Or(envx.String("UPDATE_LEVEL"), defaultUpdateLevel),
		updateStrategy:   cmp.Or(envx.String("UPDATE_STRATEGY"), defaultUpdateStrategy),
		triggerOnPlay:    loadBool("TRIGGER_ON_PLAY", true),
		triggerOnScan:    loadBool("TRIGGER_ON_SCAN", true),
		languageProfiles: loadBool("LEARN_LANGUAGE_PROFILES", true),
		logLevel:         logLevel,
		caCertPath:       envx.String("PLEX_CA_CERT_PATH"),
		subtitleTier:     loadSubtitleTier(),
	}
	cfg.keyPath = loadKeyPath()
	cfg.schedulerInterval, cfg.schedulerEnabled = loadSchedulerInterval()
	cfg.metricsListenAddr = loadMetricsListenAddr()

	if v := os.Getenv("IGNORE_LABELS"); v != "" {
		cfg.ignoreLabels = splitTrim(v)
	} else {
		cfg.ignoreLabels = []string{labelPALIgnore, labelPLSIgnore}
	}
	if v := os.Getenv("IGNORE_LIBRARIES"); v != "" {
		cfg.ignoreLibraries = splitTrim(v)
	}

	if cfg.updateLevel != tracksync.LevelShow && cfg.updateLevel != tracksync.LevelSeason {
		slog.Warn("invalid UPDATE_LEVEL, defaulting to show", "want", "show or season")
		cfg.updateLevel = defaultUpdateLevel
	}
	if cfg.updateStrategy != tracksync.StrategyAll && cfg.updateStrategy != tracksync.StrategyNext {
		slog.Warn("invalid UPDATE_STRATEGY, defaulting to all", "want", "all or next")
		cfg.updateStrategy = defaultUpdateStrategy
	}

	return cfg
}

// loadSubtitleTier parses SUBTITLE_MATCH_TIER, warning and falling back to the
// default on an unrecognized value, which is how UPDATE_LEVEL and
// UPDATE_STRATEGY already behave.
//
// The fallback matters more than it looks. langtag.ParseTier returns TierNone
// for input it does not recognize, and TierNone as a floor means "no
// relationship", so a typo must not be passed through: the library refuses such
// a floor outright, and this app substitutes the documented default so a
// mistyped value degrades to normal behavior rather than to no matching at all.
func loadSubtitleTier() langtag.Tier {
	raw := envx.String("SUBTITLE_MATCH_TIER")
	if raw == "" {
		return defaultSubtitleTier
	}
	tier, ok := langtag.ParseTier(raw)
	if !ok {
		slog.Warn("cannot parse SUBTITLE_MATCH_TIER, using default",
			"want", "identical, same-language, other-region, other-script, intelligible or shared-literacy",
			"default", defaultSubtitleTier.String())
		return defaultSubtitleTier
	}
	return tier
}

// logConfig emits the loaded configuration at INFO. A free-form setting it
// shows is logged as configured or unset, or as a count for a list, because a
// miswired Compose entry can put the token, or its file's path, in any of
// them; plex_url can also carry an X-Plex-Token query.
func logConfig(cfg *config) {
	slog.Info("configuration loaded",
		"plex_url", "configured",
		"plex_token", "configured",
		"update_level", cfg.updateLevel,
		"update_strategy", cfg.updateStrategy,
		"subtitle_match_tier", cfg.subtitleTier.String(),
		"trigger_on_play", cfg.triggerOnPlay,
		"trigger_on_scan", cfg.triggerOnScan,
		"scheduler_enabled", cfg.schedulerEnabled,
		"learn_language_profiles", cfg.languageProfiles,
		"deep_scan_interval", cfg.schedulerInterval.String(),
		"ignore_labels", len(cfg.ignoreLabels),
		"ignore_libraries", len(cfg.ignoreLibraries),
		"log_level", cfg.logLevel.String(),
		"ca_cert_path", configuredOrUnset(cfg.caCertPath),
		"key_path", configuredOrUnset(envx.String("KEY_PATH")), // cfg.keyPath holds the default when unset
		"metrics_listen_addr", configuredOrUnset(cfg.metricsListenAddr))
}

func configuredOrUnset(v string) string {
	if v == "" {
		return "unset"
	}
	return "configured"
}

// ---------------------------------------------------------------------------
// Environment helpers
// ---------------------------------------------------------------------------

// requireEnv returns KEY through envx.Secret (envx owns the KEY_FILE rules),
// trimmed, and exits on any error or a value blank after the trim. PLEX_URL
// and PLEX_TOKEN carry no meaningful edge whitespace, so the trim lives here
// rather than in envx. The normalized value is returned as a masked.Secret.
func requireEnv(key envx.Key) masked.Secret {
	s, err := envx.Secret(key)
	if err != nil {
		slog.Error("required environment variable is missing or unreadable", "key", string(key), "error", err)
		os.Exit(1)
	}
	v := strings.TrimSpace(s.Reveal())
	if v == "" {
		slog.Error("required environment variable is blank", "key", string(key))
		os.Exit(1)
	}
	return masked.NewSecret(v)
}

// loadKeyPath reads KEY_PATH, defaulting to a folder of its own inside
// cacheDir, since sealed refuses a key file in a folder others can enter and
// makes that folder at 0700. A relative path exits, naming the key and not the
// value.
func loadKeyPath() string {
	path := cmp.Or(envx.String("KEY_PATH"), filepath.Join(cacheDir, "keys", "key"))
	if !filepath.IsAbs(path) {
		slog.Error("invalid KEY_PATH", "want", "an absolute path")
		os.Exit(1)
	}
	return path
}

// loadProxy reads the outbound proxy and exits on a refusal, whose text
// envx.Proxy owns.
func loadProxy() func(*http.Request) (*url.URL, error) {
	proxy, err := envx.Proxy(httpclient.ProxyFunc)
	if err != nil {
		slog.Error("invalid proxy setting", "error", err)
		os.Exit(1)
	}
	return proxy
}

// loadBool reads a boolean setting through envx.BoolStrict, whose error names
// the key and the accepted spellings but not the value, and falls back with a
// warning on a malformed one.
func loadBool(key envx.Key, fallback bool) bool {
	v, ok, err := envx.BoolStrict(key)
	if err != nil {
		slog.Warn("invalid boolean setting, using default", "key", string(key), "error", err, "default", fallback)
		return fallback
	}
	if !ok {
		return fallback
	}
	return v
}

func splitTrim(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// loadSchedulerInterval parses DEEP_SCAN_INTERVAL and reports the daily
// deep-analysis cadence and whether the scheduler runs at all. The value is a
// Go duration ("24h", "12h"), like the cplieger docker-*-scheduler images. The
// sentinels "off" and "disabled" (case-insensitive) or a zero duration ("0",
// "0s") disable the scheduler: the app then runs WebSocket-only, since the daily
// pass is a safety net over the real-time listener. Unset defaults to
// defaultSchedulerInterval, enabled. Any other parse failure falls back to the
// default (enabled) with a warning rather than refusing to start.
func loadSchedulerInterval() (interval time.Duration, enabled bool) {
	interval = defaultSchedulerInterval
	enabled = true
	raw := strings.TrimSpace(os.Getenv("DEEP_SCAN_INTERVAL"))
	if raw == "" {
		return interval, enabled
	}
	if lower := strings.ToLower(raw); lower == "off" || lower == "disabled" {
		return 0, false
	}
	d, err := time.ParseDuration(raw)
	switch {
	case err != nil:
		slog.Warn("cannot parse DEEP_SCAN_INTERVAL, using default",
			"want", "a Go duration such as 24h, or off", "default", defaultSchedulerInterval.String())
	case d == 0:
		// "0"/"0s" disables the daily safety-net pass.
		return 0, false
	case d < 0:
		// A negative duration is a likely typo, not a documented disable
		// sentinel (off/disabled/0/0s); warn and fall back to the default
		// rather than silently idling.
		slog.Warn("DEEP_SCAN_INTERVAL is negative, using default",
			"want", "a positive Go duration such as 24h, or off", "default", defaultSchedulerInterval.String())
	default:
		interval = d
	}
	return interval, enabled
}

// loadMetricsListenAddr reads METRICS_LISTEN_ADDR, the opt-in address of the
// /metrics and /healthz listener; empty means no listener and no port.
func loadMetricsListenAddr() string {
	return httpserver.ListenAddr(os.Getenv("METRICS_LISTEN_ADDR"), "")
}

// loadHostPolicy parses ALLOWED_HOSTS with the ops listener's loopback
// exemption. An entry no Host can match is dropped and logged by its one-based
// position, never its text, which can hold a credential; the other entries
// still apply, so a broken entry never stops the start.
func loadHostPolicy() *httpserver.HostPolicy {
	policy, refused := httpserver.ParseHostSetting("ALLOWED_HOSTS", httpserver.SplitHostSetting(os.Getenv("ALLOWED_HOSTS")), httpserver.WithLoopbackExempt(true))
	if len(refused.Setting) > 0 {
		positions := make([]int, len(refused.Setting))
		for i, index := range refused.Setting {
			positions[i] = index + 1
		}
		slog.Warn("ALLOWED_HOSTS entries dropped: give a bare host name or IP address, with no scheme, path or CIDR prefix",
			"setting", "ALLOWED_HOSTS", "positions", positions)
	}
	return policy
}
