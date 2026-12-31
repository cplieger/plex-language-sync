package obs

import (
	"context"
	"testing"

	"github.com/cplieger/go/apptest/alertrules"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/plex-language-sync/internal/store"
)

// Released names every alert alerts/promql.yaml has shipped, so renaming or
// dropping one is a decision in this table.
func TestPromQLRules(t *testing.T) {
	t.Parallel()
	alertrules.CheckPromQL(t, "../../alerts", alertrules.PromQL{
		Codes: store.Codes,
		Read:  func(context.Context) ([]health.Condition, map[string][]string, error) { return nil, nil, nil },
		NoRule: map[string]string{
			"store_end_unknown":   "the app ends and starts again, which PlexLanguageSyncDown sees when it goes on",
			"store_saves_failing": "PlexLanguageSyncCacheSaveFailed counts each failed save",
			"store_log_long":      "the log shrinks by itself, and store_disk_low tells when it does not fit",
			"backup_failed":       "PlexLanguageSyncBackupLate tells it when the next tries fail too",
			"backup_folder_gone":  "PlexLanguageSyncBackupLate tells it when the folder stays away",
			"backup_old_stay":     "it costs room alone, which store_disk_low tells",
		},
		Build: func(_ testing.TB, read alertrules.ConditionRead) *measure.Registry {
			m := New("test")
			m.Conditions(store.Codes, read)
			return m.reg
		},
		Released: map[string]string{
			"PlexLanguageSyncDown":                "",
			"PlexLanguageSyncDeepScanStalled":     "",
			"PlexLanguageSyncWebSocketDown":       "",
			"PlexLanguageSyncResolutionStalled":   "",
			"PlexLanguageSyncTokenRefreshStalled": "",
			"PlexLanguageSyncCacheSaveFailed":     "",
			"PlexLanguageSyncBackupLate":          "",
			"PlexLanguageSyncStoreDamaged":        "",
			"PlexLanguageSyncStoreNoRoom":         "",
		},
	})
}
