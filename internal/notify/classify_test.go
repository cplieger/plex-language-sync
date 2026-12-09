package notify

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/coder/websocket"
	"github.com/cplieger/plex-language-sync/internal/plex"
)

// TestClassifyError covers the substring-free, typed-sentinel
// classification path. Each case wraps the typed sentinel with %w so
// classifyError resolves via errors.Is rather than err.Error()
// substring matching.
func TestClassifyError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, reasonUnknown},
		{
			"read_limit wrapped",
			fmt.Errorf("websocket read: %w", errReadLimit),
			reasonReadLimit,
		},
		{
			"dial_failed wrapped",
			fmt.Errorf("%w: connection refused", errDialFailed),
			reasonDialFailed,
		},
		{
			"server_close wrapped",
			fmt.Errorf("%w: EOF", errServerClose),
			reasonServerClose,
		},
		{
			"read_error wrapped",
			fmt.Errorf("%w: i/o timeout", errReadError),
			reasonReadError,
		},
		{"unknown", errors.New("something else"), reasonUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := classifyError(tt.err); got != tt.want {
				t.Errorf("classifyError(%v) = %q, want %q", tt.err, got, tt.want)
			}
		})
	}
}

// A dial that runs out of time is a dial failure, whatever the deadline.
func TestClassifyError_DialDeadlineIsADialFailure(t *testing.T) {
	t.Parallel()
	err := fmt.Errorf("%w: %w", errDialFailed, context.DeadlineExceeded)
	if got := classifyError(err); got != reasonDialFailed {
		t.Errorf("classifyError(%v) = %q, want %q", err, got, reasonDialFailed)
	}
}

// TestClassifyError_CloseError proves the typed matching on
// *websocket.CloseError works end-to-end without any substring
// matching on the error text.
func TestClassifyError_CloseError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		want string
		code websocket.StatusCode
	}{
		{"normal_closure_1000", reasonServerClose, websocket.StatusNormalClosure},
		{"going_away_1001", reasonServerClose, websocket.StatusGoingAway},
		{"abnormal_closure_1006", reasonServerClose, websocket.StatusAbnormalClosure},
		{"protocol_error_1002", reasonUnknown, websocket.StatusProtocolError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := websocket.CloseError{Code: tt.code, Reason: "fixture"}
			if got := classifyError(err); got != tt.want {
				t.Errorf("classifyError(CloseError{%d}) = %q, want %q", tt.code, got, tt.want)
			}
			// Also verify matching when wrapped.
			wrapped := fmt.Errorf("surrounding context: %w", err)
			if got := classifyError(wrapped); got != tt.want {
				t.Errorf("classifyError(wrapped CloseError{%d}) = %q, want %q",
					tt.code, got, tt.want)
			}
		})
	}
}

// TestIsRelevantPlayEvent mirrors the table-driven assertions the main
// package used to own before the extraction.
func TestIsRelevantPlayEvent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		ev   PlayEvent
		want bool
	}{
		{"playing with key", PlayEvent{State: "playing", RatingKey: "123"}, true},
		{"paused with key", PlayEvent{State: "paused", RatingKey: "456"}, true},
		{"stopped with key", PlayEvent{State: "stopped", RatingKey: "789"}, false},
		{"playing empty key", PlayEvent{State: "playing", RatingKey: ""}, false},
		{"empty state with key", PlayEvent{State: "", RatingKey: "123"}, false},
		{"buffering with key", PlayEvent{State: "buffering", RatingKey: "123"}, false},
		{"both empty", PlayEvent{State: "", RatingKey: ""}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := IsRelevantPlayEvent(tt.ev); got != tt.want {
				t.Errorf("IsRelevantPlayEvent(%+v) = %v, want %v", tt.ev, got, tt.want)
			}
		})
	}
}

func TestIsPausedPlayEvent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		ev   PlayEvent
		want bool
	}{
		{"paused", PlayEvent{State: "paused", RatingKey: "123"}, true},
		{"playing", PlayEvent{State: "playing", RatingKey: "123"}, false},
		{"stopped", PlayEvent{State: "stopped", RatingKey: "123"}, false},
		{"buffering", PlayEvent{State: "buffering", RatingKey: "123"}, false},
		{"empty state", PlayEvent{State: "", RatingKey: "123"}, false},
		{"capitalised is not the wire value", PlayEvent{State: "Paused", RatingKey: "123"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := IsPausedPlayEvent(tt.ev); got != tt.want {
				t.Errorf("IsPausedPlayEvent(%+v) = %v, want %v", tt.ev, got, tt.want)
			}
		})
	}
}

func TestBuildTimelineCacheKey(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		itemID string
		want   string
	}{
		{name: "typical", itemID: "1234", want: "timeline:1234"},
		{name: "empty", itemID: "", want: "timeline:"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := BuildTimelineCacheKey(tt.itemID)
			if got != tt.want {
				t.Errorf("BuildTimelineCacheKey(%q) = %q, want %q", tt.itemID, got, tt.want)
			}
		})
	}
}

func TestIsRelevantTimelineEntry(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		entry TimelineEntry
		want  bool
	}{
		{
			"episode metadata created",
			TimelineEntry{Type: plex.MetadataTypeEpisode, MetadataState: stateCreated, ItemID: "123"},
			true,
		},
		{
			"episode metadata updated",
			TimelineEntry{Type: plex.MetadataTypeEpisode, MetadataState: stateUpdated, ItemID: "456"},
			true,
		},
		{
			"episode media created",
			TimelineEntry{Type: plex.MetadataTypeEpisode, MediaState: stateCreated, ItemID: "789"},
			true,
		},
		{
			"episode media updated",
			TimelineEntry{Type: plex.MetadataTypeEpisode, MediaState: stateUpdated, ItemID: "101"},
			true,
		},
		{
			"non-episode type",
			TimelineEntry{Type: 1, MetadataState: stateCreated, ItemID: "123"},
			false,
		},
		{
			"episode no relevant state",
			TimelineEntry{Type: plex.MetadataTypeEpisode, MetadataState: "deleted", ItemID: "123"},
			false,
		},
		{
			"episode created but empty ID",
			TimelineEntry{Type: plex.MetadataTypeEpisode, MetadataState: stateCreated, ItemID: ""},
			false,
		},
		{"all empty", TimelineEntry{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := IsRelevantTimelineEntry(&tt.entry); got != tt.want {
				t.Errorf("IsRelevantTimelineEntry(%+v) = %v, want %v", tt.entry, got, tt.want)
			}
		})
	}
}

func TestTimelineAction(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		want  string
		entry TimelineEntry
	}{
		{name: "metadata created", entry: TimelineEntry{MetadataState: stateCreated}, want: "scan_new"},
		{name: "media created", entry: TimelineEntry{MediaState: stateCreated}, want: "scan_new"},
		{
			name:  "both created",
			entry: TimelineEntry{MetadataState: stateCreated, MediaState: stateCreated},
			want:  "scan_new",
		},
		{name: "metadata updated", entry: TimelineEntry{MetadataState: stateUpdated}, want: "scan_updated"},
		{name: "media updated", entry: TimelineEntry{MediaState: stateUpdated}, want: "scan_updated"},
		{name: "neither", entry: TimelineEntry{}, want: "scan_updated"},
		{
			name:  "metadata created media updated",
			entry: TimelineEntry{MetadataState: stateCreated, MediaState: stateUpdated},
			want:  "scan_new",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := TimelineAction(&tt.entry); got != tt.want {
				t.Errorf("TimelineAction(%+v) = %q, want %q", tt.entry, got, tt.want)
			}
		})
	}
}
