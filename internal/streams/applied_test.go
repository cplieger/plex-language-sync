package streams

import "testing"

func TestSourceValuesStartAtOne(t *testing.T) {
	// The zero Source marks a basis that was never set; the persisted
	// values must not shift.
	if SourceIntent != 1 || SourceHousehold != 2 || SourceProfile != 3 {
		t.Errorf("Source values = %d, %d, %d, want 1, 2, 3", SourceIntent, SourceHousehold, SourceProfile)
	}
}
