package main

import (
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

// refusals counts the settings that stop the start. Each is told before the app
// ends, so three mistakes take one start.
type refusals int

func (r *refusals) add(msg string, attrs ...any) {
	*r++
	slog.Error(msg, attrs...)
}

// misspelled refuses a setting whose value the app does not understand, where its
// default could delete something. The line never has the value, as in takesDefault.
func (r *refusals) misspelled(key envx.Key, want string) {
	r.add("a setting has a value the app does not understand", "key", key.String(), "want", want)
}

// takesDefault warns of a setting whose value the app does not understand, and
// says what counts in its place. The line never has the value, which can be a
// misplaced secret.
func takesDefault(key envx.Key, want, def string) {
	slog.Warn("a setting has a value the app does not understand, using its default",
		"key", key.String(), "want", want, "default", def)
}

func setupLog() *slog.LevelVar {
	level, _ := slogx.Setup(slogx.Options{Level: slog.LevelInfo, Format: slogx.Text, Cause: httpclient.CauseWord})
	return level
}

// loadConfig reads environment variables into a config value, applying the
// defaults, which also take the place of a value the app does not understand. It
// ends the process via os.Exit(1), after an ERROR for each, when a setting it
// needs is missing or unreadable, or when the default could delete backups.
func loadConfig() config {
	// The handler goes in before the first envx read, so a malformed value is told
	// through it. LOG_LEVEL applies last, so no threshold hides a refusal or a default.
	levelVar := setupLog()
	var r refusals
	cfg := config{
		plexURL:          requireEnv(&r, envx.K("PLEX_URL")).Reveal(),
		plexToken:        requireEnv(&r, envx.K("PLEX_TOKEN")),
		proxy:            loadProxy(&r),
		allowedHosts:     httpserver.SplitHostSetting(os.Getenv("ALLOWED_HOSTS")),
		updateLevel:      oneOf(envx.K("UPDATE_LEVEL"), defaultUpdateLevel, tracksync.LevelSeason),
		updateStrategy:   oneOf(envx.K("UPDATE_STRATEGY"), defaultUpdateStrategy, tracksync.StrategyNext),
		triggerOnPlay:    onOff(envx.K("TRIGGER_ON_PLAY")),
		triggerOnScan:    onOff(envx.K("TRIGGER_ON_SCAN")),
		languageProfiles: onOff(envx.K("LEARN_LANGUAGE_PROFILES")),
		caCertPath:       envx.String(envx.K("PLEX_CA_CERT_PATH")),
		subtitleTier:     loadSubtitleTier(),
		nightly:          loadNightly(&r),
	}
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

	level, recognized := slogx.ParseLevel(envx.String(envx.K("LOG_LEVEL")), slog.LevelInfo)
	if !recognized {
		slog.Warn("invalid LOG_LEVEL, using default",
			"want", "debug, info, warn or error, optionally with an offset such as warn+1", "default", "info")
	}
	if r > 0 {
		os.Exit(1)
	}
	levelVar.Set(level)
	cfg.logLevel = level
	return cfg
}

// oneOf reads a setting with two values, the first of them its default.
func oneOf(key envx.Key, first, second string) string {
	switch v := envx.String(key); v {
	case "":
		return first
	case first, second:
		return v
	}
	takesDefault(key, first+" or "+second, first)
	return first
}

// onOff reads a switch that is on when it is not set.
func onOff(key envx.Key) bool {
	v, set, err := envx.BoolStrict(key)
	if err != nil {
		takesDefault(key, "true, 1, yes or on, or false, 0, no or off", "true")
		return true
	}
	return v || !set
}

// loadSubtitleTier parses SUBTITLE_MATCH_TIER.
func loadSubtitleTier() langtag.Tier {
	raw := envx.String(envx.K("SUBTITLE_MATCH_TIER"))
	if raw == "" {
		return defaultSubtitleTier
	}
	tier, ok := langtag.ParseTier(raw)
	if !ok {
		takesDefault(envx.K("SUBTITLE_MATCH_TIER"),
			"identical, same-language, other-region, other-script, intelligible or shared-literacy", defaultSubtitleTier.String())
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

func requireEnv(r *refusals, key envx.Key) masked.Secret {
	s, err := envx.Secret(key)
	if err != nil {
		r.add("required environment variable is missing or unreadable", "key", key.String(), "error", err)
		return masked.Secret{}
	}
	raw := s.Reveal()
	// Plex addresses and tokens carry no meaningful surrounding whitespace.
	v := strings.TrimSpace(raw)
	if v != raw {
		slog.Warn("surrounding whitespace removed from a setting", "key", key.String())
	}
	return masked.NewSecret(v)
}

// loadProxy reads the outbound proxy. envx.Proxy owns the text of a refusal.
func loadProxy(r *refusals) func(*http.Request) (*url.URL, error) {
	proxy, err := envx.Proxy(httpclient.ProxyFunc)
	if err != nil {
		r.add("invalid proxy setting", "error", err)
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
	raw := os.Getenv("DEEP_SCAN_INTERVAL")
	s := scheduler.ParseInterval(raw, defaultSchedulerInterval, scheduler.WithIntervalLogger(slog.New(slog.DiscardHandler)))
	if s.Mode != scheduler.ModeBuiltin {
		return 0, false
	}
	// ParseInterval answers what it cannot use with the default.
	raw = strings.TrimSpace(raw)
	if d, err := time.ParseDuration(raw); raw != "" && (err != nil || d <= 0) {
		takesDefault(envx.K("DEEP_SCAN_INTERVAL"), "a duration such as 24h, or off", s.Interval.String())
	}
	return s.Interval, true
}

// loadNightly reads BACKUP_HOUR and BACKUP_KEEP. Either one stops the start when it
// is not understood: with the default the next night would delete a backup, of which
// somebody wanted to keep more, or to make none with off. Without a nightly backup a
// wrong BACKUP_KEEP deletes nothing, so it takes its default.
func loadNightly(r *refusals) store.Nightly {
	n := store.Nightly{Shared: sharedBackups, Hour: 2, Keep: 7}
	switch raw := strings.TrimSpace(envx.String(envx.K("BACKUP_HOUR"))); strings.ToLower(raw) {
	case "":
	case "off", "disabled":
		n.Off = true
	default:
		hour, err := strconv.Atoi(raw)
		if err != nil || hour < 0 || hour > 23 {
			r.misspelled(envx.K("BACKUP_HOUR"), "0 to 23, or off")
			break
		}
		n.Hour = hour
	}
	switch keep, set, err := envx.IntStrict(envx.K("BACKUP_KEEP")); {
	case err != nil, set && keep < 1:
		const want = "1 or more; BACKUP_HOUR=off makes none"
		if n.Off {
			takesDefault(envx.K("BACKUP_KEEP"), want, strconv.Itoa(n.Keep))
			break
		}
		r.misspelled(envx.K("BACKUP_KEEP"), want)
	case set:
		n.Keep = keep
	}
	return n
}

// loadMetricsListenAddr reads METRICS_LISTEN_ADDR, the opt-in address of the
// /metrics and /healthz listener; empty means no listener and no port.
func loadMetricsListenAddr() string {
	return httpserver.ListenAddr(os.Getenv("METRICS_LISTEN_ADDR"), "")
}
