// Package obs defines plex-language-sync's Prometheus metrics, served on the
// opt-in METRICS_LISTEN_ADDR listener under the prefix plex_language_sync_.
// Each labelled counter and gauge declares its values with measure.WithValues,
// so measure seeds every combination at 0 and its first event shows in
// increase().
//
// A nil *Metrics records nothing, so a collaborator built without one works.
package obs

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/measure/v3"
)

// TrackKind is the kind label of the track-update counter.
type TrackKind string

// The kinds of stream a track update writes.
const (
	TrackAudio    TrackKind = "audio"
	TrackSubtitle TrackKind = "subtitle"
)

// The causes of a user-resolution stall, the cause label of its gauge.
const (
	StallSessionsUnreadable = "sessions_unreadable"
	StallAllClientsAbsent   = "all_clients_absent"
)

var stallCauses = []string{StallSessionsUnreadable, StallAllClientsAbsent}

// Metrics holds the app's instruments and the registry that serves them.
type Metrics struct {
	reg               *measure.Registry
	wsConnected       *measure.Gauge
	wsReconnects      *measure.Counter
	scanLastSuccess   *measure.Gauge
	scanInterval      *measure.Gauge
	scanDeadline      *measure.Gauge
	scanRuns          *measure.LabeledCounter
	resolutionStalled *measure.LabeledGauge
	playEvents        *measure.LabeledCounter
	trackUpdates      *measure.LabeledCounter
	cacheFailures     *measure.Counter
	sharedUsers       *measure.Gauge
	refreshLast       *measure.Gauge
	refreshDeadline   *measure.Gauge
	// refreshGap is how long a successful token refresh may follow the last
	// one, set by TokenRefreshDue; 0 keeps the deadline at 0.
	refreshGap atomic.Int64
	// scanGap is how long a complete scan may follow the last one, set by
	// DeepScanDue; 0 keeps the deadline at 0.
	scanGap atomic.Int64
}

// New builds and registers every instrument, with each labelled series at 0.
// version is the release this process runs, the build_info label.
func New(version string) *Metrics {
	buildInfo := measure.NewInfo("build_info", "Always 1; the version label is the release this process runs.", []string{"version"})
	m := &Metrics{
		reg:          measure.NewRegistry("plex_language_sync"),
		wsConnected:  measure.NewGauge("websocket_connected", "1 while the Plex WebSocket notification stream is connected, else 0.", measure.UnitNone),
		wsReconnects: measure.NewCounter("websocket_reconnects_total", "Reconnect attempts after the Plex WebSocket stream dropped or failed to connect.", measure.UnitCount),
		scanLastSuccess: measure.NewGauge("deep_scan_last_success_timestamp_seconds",
			"Unix time the last complete deep scan finished, read from the last-run record at startup; 0 when none was ever recorded.",
			measure.UnitSeconds),
		scanInterval: measure.NewGauge("deep_scan_interval_seconds", "DEEP_SCAN_INTERVAL in seconds; 0 when the deep scan is off.", measure.UnitSeconds),
		scanDeadline: measure.NewGauge("deep_scan_deadline_timestamp_seconds",
			"Unix time by which the next complete deep scan is due; 0 while the deep scan is off.", measure.UnitSeconds),
		scanRuns: measure.NewLabeledCounter("deep_scan_runs_total",
			"Deep scans finished, by result: complete covered its whole window, incomplete stopped early.", measure.UnitCount, []string{"result"},
			measure.WithValues("result", "complete", "incomplete")),
		resolutionStalled: measure.NewLabeledGauge("user_resolution_stalled",
			"1 while no play event can be attributed to a user, by cause, else 0.", measure.UnitNone, []string{"cause"},
			measure.WithValues("cause", stallCauses...)),
		playEvents: measure.NewLabeledCounter("play_events_total",
			"Play events handled, by outcome: attributed to a user, or skipped as unattributable.", measure.UnitCount, []string{"outcome"},
			measure.WithValues("outcome", "attributed", "skipped")),
		trackUpdates: measure.NewLabeledCounter("track_updates_total",
			"Stream selection writes to Plex, by kind (audio, subtitle) and result (set, failed).", measure.UnitCount, []string{"kind", "result"},
			measure.WithValues("kind", string(TrackAudio), string(TrackSubtitle)), measure.WithValues("result", "set", "failed")),
		cacheFailures: measure.NewCounter("cache_save_failures_total", "Failed saves and reads of what the app learned in /data.", measure.UnitCount),
		sharedUsers:   measure.NewGauge("shared_users", "Shared Plex users the app currently follows, besides the admin.", measure.UnitNone),
		refreshLast: measure.NewGauge("token_refresh_last_success_timestamp_seconds",
			"Unix time plex.tv last returned the shared users' tokens; 0 before the first success.", measure.UnitSeconds),
		refreshDeadline: measure.NewGauge("token_refresh_deadline_timestamp_seconds",
			"Unix time by which the next successful shared-user token refresh is due; 0 before the first refresh starts.", measure.UnitSeconds),
	}
	m.reg.MustRegister(buildInfo, m.wsConnected, m.wsReconnects, m.scanLastSuccess, m.scanInterval, m.scanDeadline, m.scanRuns,
		m.resolutionStalled, m.playEvents, m.trackUpdates, m.cacheFailures, m.sharedUsers, m.refreshLast, m.refreshDeadline)
	buildInfo.Set(version)
	return m
}

// Handler serves the metrics page, Go runtime and process families included.
func (m *Metrics) Handler() http.Handler { return m.reg.Handler() }

// Gather reads the registry as structured families, and every sample a
// collector dropped as its error, as [measure.Registry.Gather] does.
//
//deadset:ignore DS1102 -- metrictest.Value reads series through it for the tests of every package that records a metric; production reads the page through Handler.
func (m *Metrics) Gather(ctx context.Context) ([]measure.Family, error) { return m.reg.Gather(ctx) }

// WebSocketConnected records whether the notification stream is connected.
func (m *Metrics) WebSocketConnected(connected bool) {
	if m != nil {
		m.wsConnected.Set(boolValue(connected))
	}
}

// WebSocketReconnect counts one reconnect attempt.
func (m *Metrics) WebSocketReconnect() {
	if m != nil {
		m.wsReconnects.Inc()
	}
}

// DeepScanInterval records the configured interval; pass 0 when the scan is off.
func (m *Metrics) DeepScanInterval(d time.Duration) {
	if m != nil {
		m.scanInterval.Set(d.Seconds())
	}
}

// DeepScanFinished counts one pass and, when it was complete, records at as
// the last complete scan and dates the deadline one gap after it.
func (m *Metrics) DeepScanFinished(complete bool, at time.Time) {
	if m == nil {
		return
	}
	if !complete {
		m.scanRuns.Inc("incomplete")
		return
	}
	m.scanLastSuccess.Set(float64(at.Unix()))
	m.scanRuns.Inc("complete")
	m.dueAfter(at)
}

// DeepScanDue keeps gap, how long a complete scan may follow the last one,
// and dates the deadline one gap after from, the last complete scan or the
// start. A non-positive gap, the scan off, leaves the deadline at 0.
func (m *Metrics) DeepScanDue(gap time.Duration, from time.Time) {
	if m == nil || gap <= 0 {
		return
	}
	m.scanGap.Store(int64(gap))
	m.dueAfter(from)
}

func (m *Metrics) dueAfter(last time.Time) {
	if gap := time.Duration(m.scanGap.Load()); gap > 0 {
		m.scanDeadline.Set(float64(last.Add(gap).Unix()))
	}
}

// DeepScanSeeded records at, a complete scan an earlier process finished, as
// the last complete scan without counting a run.
func (m *Metrics) DeepScanSeeded(at time.Time) {
	if m != nil {
		m.scanLastSuccess.Set(float64(at.Unix()))
	}
}

// ResolutionStalled raises the stall gauge for cause, one of the Stall
// constants.
func (m *Metrics) ResolutionStalled(cause string) {
	if m != nil {
		m.resolutionStalled.Set(1, cause)
	}
}

// ResolutionRecovered lowers the stall gauge for every cause.
func (m *Metrics) ResolutionRecovered() {
	if m == nil {
		return
	}
	for _, c := range stallCauses {
		m.resolutionStalled.Set(0, c)
	}
}

// PlayEvent counts one relevant play event by whether its user was attributed.
func (m *Metrics) PlayEvent(attributed bool) {
	if m == nil {
		return
	}
	if attributed {
		m.playEvents.Inc("attributed")
		return
	}
	m.playEvents.Inc("skipped")
}

// TrackUpdate counts one stream selection write.
func (m *Metrics) TrackUpdate(kind TrackKind, ok bool) {
	if m == nil {
		return
	}
	result := "failed"
	if ok {
		result = "set"
	}
	m.trackUpdates.Inc(string(kind), result)
}

// CacheFailed counts a failed save or read of what the app learned.
func (m *Metrics) CacheFailed() {
	if m != nil {
		m.cacheFailures.Inc()
	}
}

// Conditions adds the family of what is wrong with the store and its backups: a
// series for each of codes, 1 while read names it. read is asked when the page is.
func (m *Metrics) Conditions(codes health.Codes, read func(context.Context) ([]health.Condition, map[string][]string, error)) {
	d := measure.NewGaugeDesc("condition", "1 while the condition with this code holds, else 0.",
		measure.UnitNone, []string{"code", "id"}, measure.WithValues("code", codes.Names()...))
	m.reg.MustRegister(measure.NewCollector(func(ctx context.Context, e *measure.Emitter) error {
		active, configured, err := read(ctx)
		if err != nil {
			return err
		}
		for _, s := range codes.Series(active, configured) {
			e.Emit(d, boolValue(s.Active), s.Code, s.ID)
		}
		return nil
	}, d))
}

// SharedUsers records how many shared users the app follows.
func (m *Metrics) SharedUsers(n int) {
	if m != nil {
		m.sharedUsers.Set(float64(n))
	}
}

// TokenRefreshDue keeps gap, how long a successful token refresh may follow
// the last one, and dates the deadline one gap after from. A non-positive gap
// leaves the deadline at 0.
func (m *Metrics) TokenRefreshDue(gap time.Duration, from time.Time) {
	if m == nil || gap <= 0 {
		return
	}
	m.refreshGap.Store(int64(gap))
	m.refreshDeadline.Set(float64(from.Add(gap).Unix()))
}

// TokenRefreshed records at as the last successful token refresh and dates
// the deadline one gap after it.
func (m *Metrics) TokenRefreshed(at time.Time) {
	if m == nil {
		return
	}
	m.refreshLast.Set(float64(at.Unix()))
	if gap := time.Duration(m.refreshGap.Load()); gap > 0 {
		m.refreshDeadline.Set(float64(at.Add(gap).Unix()))
	}
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
