package deepscan

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/cplieger/go/apptest/alertrules"
	"github.com/cplieger/go/core/slogx"
	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/plex-language-sync/internal/recent"
	"github.com/cplieger/plex-language-sync/internal/testsupport/fakeapi"
)

// passLog runs one deep-analysis pass against plx and returns what the
// production handler wrote at LOG_LEVEL=info, the level the LogQL rules need.
func passLog(t *testing.T, plx plexReader) []string {
	t.Helper()
	var buf bytes.Buffer
	h, _, _ := slogx.NewHandler(slogx.Options{Output: &buf, Format: slogx.Text, Level: slog.LevelInfo})
	capture.SwapDefault(t, slog.New(h))
	sched := New(Config{Enable: true}, &Deps{
		Plex: plx, Seeded: new(recent.Keys), Stamp: testStamp(t),
		UserClient: func(string) EpisodeReader { return nil }, Sync: &fakeSyncer{},
	})
	sched.deepAnalysisCore(t.Context())
	return strings.Split(strings.TrimSpace(buf.String()), "\n")
}

// The deadman of alerts/logql.yaml resets only on a complete pass: an aborted
// pass leaves its window unswept, so it must not count as a heartbeat. Not
// parallel: it swaps the process-global default logger.
func TestDeepScanStalledRuleMatchesCompletePassesOnly(t *testing.T) {
	tests := []struct {
		plx  plexReader
		name string
		want int
	}{
		{name: "complete pass", plx: &fakeapi.Plex{}, want: 1},
		{name: "incomplete pass", plx: &fetchErrPlex{Plex: &fakeapi.Plex{}, historyErr: errors.New("boom")}, want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines := passLog(t, tt.plx)
			got := 0
			for _, line := range lines {
				if alertrules.Matches(t, "../../alerts/logql.yaml", "PlexLanguageSyncDeepScanStalled", line) {
					got++
				}
			}
			if got != tt.want {
				t.Errorf("%d lines match the deadman, want %d; log:\n%s", got, tt.want, strings.Join(lines, "\n"))
			}
		})
	}
}
