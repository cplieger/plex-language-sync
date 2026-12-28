package obs

import (
	"testing"

	"github.com/cplieger/go/apptest/alertrules"
	"github.com/cplieger/go/measure/v3"
)

// Released names every alert alerts/promql.yaml has shipped, so renaming or
// dropping one is a decision in this table.
func TestPromQLRules(t *testing.T) {
	t.Parallel()
	alertrules.CheckPromQL(t, "../../alerts", alertrules.PromQL{
		Build: func(testing.TB, alertrules.ConditionRead) *measure.Registry {
			m := New("test")
			m.BackupLate(func() bool { return false })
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
		},
	})
}
