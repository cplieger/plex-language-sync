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
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/go/slogx"
	"github.com/cplieger/langtag/v3"
	"github.com/cplieger/plex-language-sync/internal/cache"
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
// the defaults and validation rules. On a required variable that is
// missing, blank or unreadable, or a malformed proxy setting, it emits
// slog.Error and terminates the process via os.Exit(1).
func loadConfig() config {
	// Install the configured handler BEFORE the first envx read so a
	// malformed value warns through it rather than Go's pre-setup default
	// logger. The required settings, the proxy and ALLOWED_HOSTS are read at
	// this INFO level, before LOG_LEVEL applies, so no threshold can hide their
	// refusal or a dropped entry.
	levelVar := slogx.Setup(slogx.Options{Level: slog.LevelInfo})
	plexURL := requireEnv(envx.K("PLEX_URL")).Reveal()
	plexToken := requireEnv(envx.K("PLEX_TOKEN"))
	proxy := loadProxy()
	hostPolicy := loadHostPolicy()
	rawLevel := envx.String(envx.K("LOG_LEVEL"))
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
		updateLevel:      cmp.Or(envx.String(envx.K("UPDATE_LEVEL")), defaultUpdateLevel),
		updateStrategy:   cmp.Or(envx.String(envx.K("UPDATE_STRATEGY")), defaultUpdateStrategy),
		triggerOnPlay:    envx.Bool(envx.K("TRIGGER_ON_PLAY"), true),
		triggerOnScan:    envx.Bool(envx.K("TRIGGER_ON_SCAN"), true),
		languageProfiles: envx.Bool(envx.K("LEARN_LANGUAGE_PROFILES"), true),
		logLevel:         logLevel,
		caCertPath:       envx.String(envx.K("PLEX_CA_CERT_PATH")),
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

// loadSubtitleTier parses SUBTITLE_MATCH_TIER, falling back to the default
// with a warning on an unrecognized value, since langtag refuses TierNone,
// ParseTier's answer for unknown input, as a floor.
func loadSubtitleTier() langtag.Tier {
	raw := envx.String(envx.K("SUBTITLE_MATCH_TIER"))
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
		"key_path", configuredOrUnset(envx.String(envx.K("KEY_PATH"))), // cfg.keyPath holds the default when unset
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

// requireEnv returns KEY through envx.Secret (envx owns the KEY_FILE rules,
// and refuses a value with no visible character) and exits on any error.
// PLEX_URL and PLEX_TOKEN carry no meaningful edge whitespace, so the value is
// trimmed here, once, and nothing downstream trims it again. A trim that
// changed the value logs one warning naming the key and none of the value.
func requireEnv(key envx.Key) masked.Secret {
	s, err := envx.Secret(key)
	if err != nil {
		slog.Error("required environment variable is missing or unreadable", "key", key.String(), "error", err)
		os.Exit(1)
	}
	raw := s.Reveal()
	v := strings.TrimSpace(raw)
	if v != raw {
		slog.Warn("surrounding whitespace removed from a setting", "key", key.String())
	}
	return masked.NewSecret(v)
}

// loadKeyPath reads KEY_PATH, defaulting to a key folder of its own inside
// cacheDir, which sealed asks 0700 for. A relative path, or one that takes a
// cache file's name, exits, naming the key and not the value.
func loadKeyPath() string {
	path := cmp.Or(envx.String(envx.K("KEY_PATH")), filepath.Join(cacheDir, "keys", "key"))
	if !filepath.IsAbs(path) {
		slog.Error("invalid KEY_PATH", "want", "an absolute path")
		os.Exit(1)
	}
	if takesCacheName(path) {
		slog.Error("invalid KEY_PATH", "want", "a path that is not a cache file in /config or under one")
		os.Exit(1)
	}
	return path
}

// takesCacheName reports whether the absolute path, cleaned, is a file the app
// writes in cacheDir or lies under one, as /config/state.json/key does.
func takesCacheName(path string) bool {
	rel, err := filepath.Rel(cacheDir, filepath.Clean(path))
	if err != nil || !filepath.IsLocal(rel) {
		return false
	}
	first, _, _ := strings.Cut(rel, string(filepath.Separator))
	return first == lastRunStampName || cache.IsFileName(first)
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

// loadSchedulerInterval reads DEEP_SCAN_INTERVAL through scheduler.ParseInterval,
// which owns its values; any mode but ModeBuiltin turns the deep scan off.
func loadSchedulerInterval() (interval time.Duration, enabled bool) {
	s := scheduler.ParseInterval(os.Getenv("DEEP_SCAN_INTERVAL"), defaultSchedulerInterval, scheduler.WithName("DEEP_SCAN_INTERVAL"))
	if s.Mode != scheduler.ModeBuiltin {
		return 0, false
	}
	return s.Interval, true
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
