// Package metrictest reads one series of an obs.Metrics for tests. Import from
// _test.go files only.
package metrictest

import (
	"testing"

	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/plex-language-sync/internal/obs"
)

// Value returns the value of the counter or gauge series of family whose label
// values are labelValues, in the family's declared order. It fails the test
// when the family or the series does not exist, or the family is neither a
// counter nor a gauge.
func Value(t testing.TB, m *obs.Metrics, family string, labelValues ...string) float64 {
	t.Helper()
	fams, err := m.Gather(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	f, ok := measure.Find(fams, family)
	if !ok {
		t.Fatalf("no family %s", family)
	}
	if f.Type != measure.TypeCounter && f.Type != measure.TypeGauge {
		t.Fatalf("%s is a %s, not a counter or a gauge", family, f.Type)
	}
	s, ok := f.Sample(labelValues...)
	if !ok {
		t.Fatalf("%s has no series %q", family, labelValues)
	}
	return s.Value
}
