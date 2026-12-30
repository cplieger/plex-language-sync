package main

import (
	"cmp"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/cplieger/go/core/envx"
	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/core/slogx"
	"github.com/cplieger/go/core/urlform"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/scheduler/v3"
	"github.com/cplieger/langtag/v3"
	"github.com/cplieger/plex-language-sync/internal/store"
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
	allowedHosts      []string                              // the host names the ops listener answers, from ALLOWED_HOSTS
	plexURL           string
	plexToken         masked.Secret
	updateLevel       string // "show" or "season"
	updateStrategy    string // "all" or "next"
	caCertPath        string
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
	nightly           store.Nightly
}

// loadConfig reads environment variables into a config value, applying
// the defaults and validation rules. On a required variable that is
// missing, blank or unreadable, or a malformed proxy setting, it emits
// slog.Error and terminates the process via os.Exit(1).
func loadConfig() config {
	// The handler goes in before the first envx read, so a malformed value warns
	// through it. The required settings, the proxy and ALLOWED_HOSTS are read at
	// INFO, before LOG_LEVEL applies, so no threshold hides a refusal.
	levelVar := slogx.Setup(slogx.Options{Level: slog.LevelInfo, Cause: httpclient.CauseWord})
	plexURL := requireEnv(envx.K("PLEX_URL")).Reveal()
	plexToken := requireEnv(envx.K("PLEX_TOKEN"))
	proxy := loadProxy()
	rawLevel := envx.String(envx.K("LOG_LEVEL"))
	logLevel, recognized := slogx.ParseLevel(rawLevel, slog.LevelInfo)
	if !recognized {
		slog.Warn("invalid LOG_LEVEL, using default",
			"want", "debug, info, warn or error, optionally with an offset such as warn+1", "default", "info")
	}
	levelVar.Set(logLevel)

	cfg := config{
		proxy:            proxy,
		allowedHosts:     httpserver.SplitHostSetting(os.Getenv("ALLOWED_HOSTS")),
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
	cfg.schedulerInterval, cfg.schedulerEnabled = loadSchedulerInterval()
	cfg.metricsListenAddr = loadMetricsListenAddr()
	cfg.nightly = loadNightly()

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

// logConfig emits the loaded configuration at INFO. It shows a setting once the
// app has understood it as what it asks for, of plex_url the server alone, and
// the free texts as a count: a miswired Compose entry can put the token, or its
// file's path, in any of them.
func logConfig(cfg *config) {
	slog.Info("configuration loaded",
		"plex_url", urlform.LogOrigin(cfg.plexURL),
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
		"backup_hour", backupHour(cfg.nightly),
		"backup_keep", cfg.nightly.Keep,
		"log_level", cfg.logLevel.String(),
		"ca_cert_path", understood(cfg.caCertPath, filepath.IsAbs(cfg.caCertPath)),
		"metrics_listen_addr", understood(cfg.metricsListenAddr, false)) // the listener tells it
}

func backupHour(n store.Nightly) string {
	if n.Off {
		return "off"
	}
	return strconv.Itoa(n.Hour)
}

func understood(v string, is bool) string {
	switch {
	case v == "":
		return "unset"
	case is:
		return v
	}
	return "configured"
}

// ---------------------------------------------------------------------------
// Environment helpers
// ---------------------------------------------------------------------------

func requireEnv(key envx.Key) masked.Secret {
	s, err := envx.Secret(key)
	if err != nil {
		slog.Error("required environment variable is missing or unreadable", "key", key.String(), "error", err)
		os.Exit(1)
	}
	raw := s.Reveal()
	// Plex addresses and tokens carry no meaningful surrounding whitespace.
	v := strings.TrimSpace(raw)
	if v != raw {
		slog.Warn("surrounding whitespace removed from a setting", "key", key.String())
	}
	return masked.NewSecret(v)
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

// loadNightly reads BACKUP_HOUR and BACKUP_KEEP.
func loadNightly() store.Nightly {
	n := store.Nightly{Shared: sharedBackups, Hour: 2, Keep: 7}
	switch raw := strings.TrimSpace(envx.String(envx.K("BACKUP_HOUR"))); strings.ToLower(raw) {
	case "":
	case "off", "disabled":
		n.Off = true
	default:
		hour, err := strconv.Atoi(raw)
		if err != nil || hour < 0 || hour > 23 {
			slog.Warn("invalid BACKUP_HOUR, using default", "want", "0 to 23, or off", "default", n.Hour)
			break
		}
		n.Hour = hour
	}
	if keep := envx.Int(envx.K("BACKUP_KEEP"), n.Keep); keep > 0 {
		n.Keep = keep
	} else {
		slog.Warn("invalid BACKUP_KEEP, using default", "want", "1 or more; BACKUP_HOUR=off makes none", "default", n.Keep)
	}
	return n
}

// loadMetricsListenAddr reads METRICS_LISTEN_ADDR, the opt-in address of the
// /metrics and /healthz listener; empty means no listener and no port.
func loadMetricsListenAddr() string {
	return httpserver.ListenAddr(os.Getenv("METRICS_LISTEN_ADDR"), "")
}
