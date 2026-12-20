package streams

import (
	"fmt"
	"testing"

	"github.com/cplieger/langtag/v3"
	"github.com/cplieger/plexapi/v4"
	"pgregory.net/rapid"
)

func TestScoreAudioStream(t *testing.T) {
	tests := []struct {
		name    string
		ref, s  Stream
		wantMin int
	}{
		{
			name:    "same codec adds 5",
			ref:     Stream{Codec: "eac3"},
			s:       Stream{Codec: "eac3"},
			wantMin: 5,
		},
		{
			name:    "different codec adds 0",
			ref:     Stream{Codec: "eac3"},
			s:       Stream{Codec: "aac"},
			wantMin: 0,
		},
		{
			name:    "same channel layout adds 3",
			ref:     Stream{AudioChannelLayout: "5.1(side)"},
			s:       Stream{AudioChannelLayout: "5.1(side)"},
			wantMin: 3,
		},
		{
			name:    "low channel ref prefers more channels",
			ref:     Stream{Channels: 2},
			s:       Stream{Channels: 6},
			wantMin: 2,
		},
		{
			name:    "high channel ref no bonus",
			ref:     Stream{Channels: 6},
			s:       Stream{Channels: 2},
			wantMin: 0,
		},
		{
			name:    "matching titles add score",
			ref:     Stream{Title: "English", DisplayTitle: "English (EAC3 5.1)"},
			s:       Stream{Title: "English", DisplayTitle: "English (EAC3 5.1)"},
			wantMin: 10,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := scoreAudio(&tt.ref, &tt.s)
			if got != tt.wantMin {
				t.Errorf("scoreAudio() = %d, want %d", got, tt.wantMin)
			}
		})
	}
}

// --- Tests: scoreSubtitle ---

func TestScoreSubtitleStream(t *testing.T) {
	t.Run("nil ref returns 0", func(t *testing.T) {
		got := scoreSubtitle(nil, &Stream{})
		if got != 0 {
			t.Errorf("scoreSubtitle(nil) = %d, want 0", got)
		}
	})

	t.Run("matching forced and HI adds 6", func(t *testing.T) {
		ref := &Stream{Forced: true, HearingImpaired: true}
		s := &Stream{Forced: true, HearingImpaired: true}
		got := scoreSubtitle(ref, s)
		if got < 6 {
			t.Errorf("scoreSubtitle() = %d, want >= 6", got)
		}
	})

	t.Run("mismatched forced loses 3", func(t *testing.T) {
		ref := &Stream{Forced: true}
		s := &Stream{Forced: false}
		got := scoreSubtitle(ref, s)
		// forced mismatch: no +3 for forced, but +3 for HI match (both false)
		if got > 4 {
			t.Errorf("scoreSubtitle() = %d, want <= 4", got)
		}
	})

	t.Run("matching codec adds 1", func(t *testing.T) {
		ref := &Stream{Codec: "srt"}
		s := &Stream{Codec: "srt"}
		// +3 forced match (both false) +3 HI match (both false) +1 codec
		got := scoreSubtitle(ref, s)
		if got != 7 {
			t.Errorf("scoreSubtitle() = %d, want 7", got)
		}
	})
}

func TestTitleMatchScore(t *testing.T) {
	t.Run("all titles match", func(t *testing.T) {
		ref := &Stream{
			Title: "English", DisplayTitle: "English (EAC3)",
			ExtendedDisplayTitle: "English (EAC3 5.1)",
		}
		s := &Stream{
			Title: "English", DisplayTitle: "English (EAC3)",
			ExtendedDisplayTitle: "English (EAC3 5.1)",
		}
		got := titleMatchScore(ref, s)
		if got != 15 {
			t.Errorf("titleMatchScore() = %d, want 15", got)
		}
	})

	t.Run("no titles match", func(t *testing.T) {
		ref := &Stream{Title: "English"}
		s := &Stream{Title: "Japanese"}
		got := titleMatchScore(ref, s)
		if got != 0 {
			t.Errorf("titleMatchScore() = %d, want 0", got)
		}
	})

	t.Run("empty titles no match", func(t *testing.T) {
		ref := &Stream{}
		s := &Stream{}
		got := titleMatchScore(ref, s)
		if got != 0 {
			t.Errorf("titleMatchScore() = %d, want 0", got)
		}
	})
}

// --- Tests: selectByLanguage ---

func TestSelectByLanguage(t *testing.T) {
	streams := []*Stream{
		{ID: 1, LanguageCode: "eng"},
		{ID: 2, LanguageCode: "jpn"},
		{ID: 3, LanguageCode: "eng"},
	}
	got := selectByLanguage(streams, "eng", langtag.TierIdentical)
	if len(got) != 2 {
		t.Fatalf("expected 2, got %d", len(got))
	}
	if got[0].ID != 1 || got[1].ID != 3 {
		t.Errorf("unexpected IDs: %d, %d", got[0].ID, got[1].ID)
	}

	got = selectByLanguage(streams, "kor", langtag.TierIdentical)
	if len(got) != 0 {
		t.Errorf("expected 0 for kor, got %d", len(got))
	}
}

// --- Tests: filterByBoolPref ---

func TestFilterByBoolPref(t *testing.T) {
	streams := []*Stream{
		{ID: 1, Forced: true},
		{ID: 2, Forced: false},
		{ID: 3, Forced: true},
	}

	t.Run("filters to matching", func(t *testing.T) {
		got := filterByBoolPref(streams, true, func(s *Stream) bool { return s.Forced })
		if len(got) != 2 {
			t.Fatalf("expected 2, got %d", len(got))
		}
	})

	t.Run("returns all when none match", func(t *testing.T) {
		all := []*Stream{{ID: 1, Forced: false}}
		got := filterByBoolPref(all, true, func(s *Stream) bool { return s.Forced })
		if len(got) != 1 {
			t.Fatalf("expected 1 (fallback to all), got %d", len(got))
		}
	})
}

// --- Tests: bestByScore ---

func TestBestByScore(t *testing.T) {
	streams := []*Stream{
		{ID: 1, Channels: 2},
		{ID: 2, Channels: 6},
		{ID: 3, Channels: 4},
	}
	got := bestByScore(streams, func(s *Stream) int { return s.Channels })
	if got.ID != 2 {
		t.Errorf("expected ID=2 (highest channels), got ID=%d", got.ID)
	}
}

func TestBestByScoreEmpty(t *testing.T) {
	t.Parallel()
	got := bestByScore(nil, func(s *Stream) int { return s.Channels })
	if got != nil {
		t.Errorf("bestByScore(nil) = %v, want nil", got)
	}
}

func TestScoreAudioStreamChannelPreference(t *testing.T) {
	t.Run("low channel ref prefers higher channels", func(t *testing.T) {
		ref := &Stream{Channels: 2}
		low := &Stream{Channels: 2}
		high := &Stream{Channels: 6}
		scoreLow := scoreAudio(ref, low)
		scoreHigh := scoreAudio(ref, high)
		if scoreHigh <= scoreLow {
			t.Errorf("6ch (%d) should score higher than 2ch (%d) for 2ch ref", scoreHigh, scoreLow)
		}
	})

	t.Run("high channel ref no bonus for lower", func(t *testing.T) {
		ref := &Stream{Channels: 8, Codec: "eac3", AudioChannelLayout: "7.1"}
		s := &Stream{Channels: 2, Codec: "aac", AudioChannelLayout: "stereo"}
		score := scoreAudio(ref, s)
		if score != 0 {
			t.Errorf("expected 0 for lower channels with high ref and different codec/layout, got %d", score)
		}
	})
}

// --- Tests: scoreSubtitle comprehensive ---

func TestScoreSubtitleStreamComprehensive(t *testing.T) {
	t.Run("all fields match", func(t *testing.T) {
		ref := &Stream{
			Forced: true, HearingImpaired: true, Codec: "srt",
			Title: "English", DisplayTitle: "English SDH",
			ExtendedDisplayTitle: "English SDH (SRT)",
		}
		s := &Stream{
			Forced: true, HearingImpaired: true, Codec: "srt",
			Title: "English", DisplayTitle: "English SDH",
			ExtendedDisplayTitle: "English SDH (SRT)",
		}
		got := scoreSubtitle(ref, s)
		// Expected: forced(3) + HI(3) + codec(1) + title(5) + display(5) + extended(5).
		if got != 22 {
			t.Errorf("all match score = %d, want 22", got)
		}
	})

	t.Run("nothing matches", func(t *testing.T) {
		ref := &Stream{Forced: true, HearingImpaired: true, Codec: "srt"}
		s := &Stream{Forced: false, HearingImpaired: false, Codec: "ass"}
		got := scoreSubtitle(ref, s)
		if got != 0 {
			t.Errorf("nothing match score = %d, want 0", got)
		}
	})
}

func TestBestByScoreSingle(t *testing.T) {
	streams := []*Stream{{ID: 1}}
	got := bestByScore(streams, func(s *Stream) int { return 0 })
	if got.ID != 1 {
		t.Errorf("expected ID=1, got ID=%d", got.ID)
	}
}

// --- Tests: selectByLanguage empty language ---

func TestSelectByLanguageEmptyCode(t *testing.T) {
	streams := []*Stream{
		{ID: 1, LanguageCode: "eng"},
		{ID: 2, LanguageCode: ""},
	}
	got := selectByLanguage(streams, "", langtag.TierIdentical)
	if len(got) != 1 || got[0].ID != 2 {
		t.Errorf("expected stream with empty language code, got %v", got)
	}
}

// --- Tests: titleMatchScore partial matches ---

func TestTitleMatchScorePartial(t *testing.T) {
	ref := &Stream{
		Title:                "English",
		DisplayTitle:         "English (EAC3)",
		ExtendedDisplayTitle: "English (EAC3 5.1)",
	}
	s := &Stream{
		Title:                "English",
		DisplayTitle:         "English (AAC)",
		ExtendedDisplayTitle: "English (AAC Stereo)",
	}
	got := titleMatchScore(ref, s)
	if got != 5 {
		t.Errorf("only Title matches, expected 5, got %d", got)
	}
}

func TestScoreAudioStreamNonNegative(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		ref := &Stream{
			Codec:                rapid.StringMatching(`[a-z0-9]{0,10}`).Draw(t, "ref_codec"),
			AudioChannelLayout:   rapid.StringMatching(`[a-z0-9.()]{0,15}`).Draw(t, "ref_layout"),
			Channels:             rapid.IntRange(0, 16).Draw(t, "ref_channels"),
			Title:                rapid.StringMatching(`[A-Za-z ]{0,20}`).Draw(t, "ref_title"),
			DisplayTitle:         rapid.StringMatching(`[A-Za-z ]{0,20}`).Draw(t, "ref_display"),
			ExtendedDisplayTitle: rapid.StringMatching(`[A-Za-z ]{0,30}`).Draw(t, "ref_ext"),
		}
		s := &Stream{
			Codec:                rapid.StringMatching(`[a-z0-9]{0,10}`).Draw(t, "s_codec"),
			AudioChannelLayout:   rapid.StringMatching(`[a-z0-9.()]{0,15}`).Draw(t, "s_layout"),
			Channels:             rapid.IntRange(0, 16).Draw(t, "s_channels"),
			Title:                rapid.StringMatching(`[A-Za-z ]{0,20}`).Draw(t, "s_title"),
			DisplayTitle:         rapid.StringMatching(`[A-Za-z ]{0,20}`).Draw(t, "s_display"),
			ExtendedDisplayTitle: rapid.StringMatching(`[A-Za-z ]{0,30}`).Draw(t, "s_ext"),
		}
		score := scoreAudio(ref, s)
		if score < 0 {
			t.Errorf("scoreAudio() = %d, want >= 0", score)
		}
	})
}

func TestScoreSubtitleStreamNonNegative(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		ref := &Stream{
			Forced:               rapid.Bool().Draw(t, "ref_forced"),
			HearingImpaired:      rapid.Bool().Draw(t, "ref_hi"),
			Codec:                rapid.StringMatching(`[a-z]{0,5}`).Draw(t, "ref_codec"),
			Title:                rapid.StringMatching(`[A-Za-z ]{0,20}`).Draw(t, "ref_title"),
			DisplayTitle:         rapid.StringMatching(`[A-Za-z ]{0,20}`).Draw(t, "ref_display"),
			ExtendedDisplayTitle: rapid.StringMatching(`[A-Za-z ]{0,30}`).Draw(t, "ref_ext"),
		}
		s := &Stream{
			Forced:               rapid.Bool().Draw(t, "s_forced"),
			HearingImpaired:      rapid.Bool().Draw(t, "s_hi"),
			Codec:                rapid.StringMatching(`[a-z]{0,5}`).Draw(t, "s_codec"),
			Title:                rapid.StringMatching(`[A-Za-z ]{0,20}`).Draw(t, "s_title"),
			DisplayTitle:         rapid.StringMatching(`[A-Za-z ]{0,20}`).Draw(t, "s_display"),
			ExtendedDisplayTitle: rapid.StringMatching(`[A-Za-z ]{0,30}`).Draw(t, "s_ext"),
		}
		score := scoreSubtitle(ref, s)
		if score < 0 {
			t.Errorf("scoreSubtitle() = %d, want >= 0", score)
		}
	})
}

func TestScoreAudioStreamSelfMaximal(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := &Stream{
			Codec:                rapid.StringMatching(`[a-z0-9]{1,10}`).Draw(t, "codec"),
			AudioChannelLayout:   rapid.StringMatching(`[a-z0-9.()]{1,15}`).Draw(t, "layout"),
			Channels:             rapid.IntRange(3, 16).Draw(t, "channels"),
			Title:                rapid.StringMatching(`[A-Za-z]{1,20}`).Draw(t, "title"),
			DisplayTitle:         rapid.StringMatching(`[A-Za-z]{1,20}`).Draw(t, "display"),
			ExtendedDisplayTitle: rapid.StringMatching(`[A-Za-z]{1,30}`).Draw(t, "ext"),
		}
		selfScore := scoreAudio(s, s)
		other := &Stream{
			Codec:                rapid.StringMatching(`[a-z0-9]{1,10}`).Draw(t, "other_codec"),
			AudioChannelLayout:   rapid.StringMatching(`[a-z0-9.()]{1,15}`).Draw(t, "other_layout"),
			Channels:             rapid.IntRange(1, s.Channels).Draw(t, "other_channels"),
			Title:                rapid.StringMatching(`[A-Za-z]{1,20}`).Draw(t, "other_title"),
			DisplayTitle:         rapid.StringMatching(`[A-Za-z]{1,20}`).Draw(t, "other_display"),
			ExtendedDisplayTitle: rapid.StringMatching(`[A-Za-z]{1,30}`).Draw(t, "other_ext"),
		}
		otherScore := scoreAudio(s, other)
		if otherScore > selfScore {
			t.Errorf("scoreAudio(s, other)=%d > scoreAudio(s, s)=%d",
				otherScore, selfScore)
		}
	})
}

func TestTitleMatchScoreSelfMaximal(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := &Stream{
			Title:                rapid.StringMatching(`[A-Za-z]{1,20}`).Draw(t, "title"),
			DisplayTitle:         rapid.StringMatching(`[A-Za-z]{1,20}`).Draw(t, "display"),
			ExtendedDisplayTitle: rapid.StringMatching(`[A-Za-z]{1,30}`).Draw(t, "ext"),
		}
		selfScore := titleMatchScore(s, s)
		if selfScore != 15 {
			t.Errorf("titleMatchScore(s, s) = %d, want 15 (all non-empty titles match)", selfScore)
		}
	})
}

func TestFilterByBoolPrefAllMatch(t *testing.T) {
	streams := []*Stream{
		{ID: 1, Forced: true},
		{ID: 2, Forced: true},
	}
	got := filterByBoolPref(streams, true, func(s *Stream) bool { return s.Forced })
	if len(got) != 2 {
		t.Errorf("filterByBoolPref all match: got %d, want 2", len(got))
	}
}

func TestFilterByBoolPrefNoneMatch(t *testing.T) {
	streams := []*Stream{
		{ID: 1, Forced: false},
		{ID: 2, Forced: false},
	}
	got := filterByBoolPref(streams, true, func(s *Stream) bool { return s.Forced })
	// None match desired=true, so returns original list.
	if len(got) != 2 {
		t.Errorf("filterByBoolPref none match: got %d, want 2 (fallback)", len(got))
	}
}

func TestFindSubtitleByLanguage(t *testing.T) {
	t.Parallel()
	eng := &Stream{ID: 1, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng"}
	jpn := &Stream{ID: 2, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "jpn"}
	fra := &Stream{ID: 3, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "fra"}

	tests := []struct {
		name     string
		langCode string
		streams  []*Stream
		wantID   int
		wantNil  bool
	}{
		{name: "finds english", streams: []*Stream{eng, jpn, fra}, langCode: "eng", wantID: 1, wantNil: false},
		{name: "finds japanese", streams: []*Stream{eng, jpn, fra}, langCode: "jpn", wantID: 2, wantNil: false},
		{name: "finds french", streams: []*Stream{eng, jpn, fra}, langCode: "fra", wantID: 3, wantNil: false},
		{name: "not found", streams: []*Stream{eng, jpn}, langCode: "kor", wantID: 0, wantNil: true},
		{name: "empty streams", streams: nil, langCode: "eng", wantID: 0, wantNil: true},
		{name: "empty language", streams: []*Stream{eng}, langCode: "", wantID: 0, wantNil: true},
		{name: "returns first match", streams: []*Stream{
			{ID: 10, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng"},
			{ID: 11, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng"},
		}, langCode: "eng", wantID: 10, wantNil: false},
		{name: "prefers ASS over SRT", streams: []*Stream{
			{ID: 10, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng", Codec: "srt"},
			{ID: 11, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng", Codec: "ass"},
		}, langCode: "eng", wantID: 11, wantNil: false},
		{name: "prefers ASS over PGS", streams: []*Stream{
			{ID: 10, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng", Codec: "pgs"},
			{ID: 11, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng", Codec: "ass"},
		}, langCode: "eng", wantID: 11, wantNil: false},
		{name: "prefers PGS over SRT", streams: []*Stream{
			{ID: 10, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng", Codec: "srt"},
			{ID: 11, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng", Codec: "pgs"},
		}, langCode: "eng", wantID: 11, wantNil: false},
		{name: "prefers vobsub over SRT", streams: []*Stream{
			{ID: 10, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng", Codec: "srt"},
			{ID: 11, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng", Codec: "vobsub"},
		}, langCode: "eng", wantID: 11, wantNil: false},
		{name: "prefers vtt over an unknown codec", streams: []*Stream{
			{ID: 10, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng", Codec: ""},
			{ID: 11, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng", Codec: "vtt"},
		}, langCode: "eng", wantID: 11, wantNil: false},
		{name: "prefers smi over an unknown codec", streams: []*Stream{
			{ID: 10, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng", Codec: "subrip"},
			{ID: 11, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng", Codec: "smi"},
		}, langCode: "eng", wantID: 11, wantNil: false},
		{name: "prefers idx over SRT", streams: []*Stream{
			{ID: 10, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng", Codec: "srt"},
			{ID: 11, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng", Codec: "idx"},
		}, langCode: "eng", wantID: 11, wantNil: false},
		{name: "unknown codec loses to SRT", streams: []*Stream{
			{ID: 10, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng", Codec: ""},
			{ID: 11, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng", Codec: "srt"},
		}, langCode: "eng", wantID: 11, wantNil: false},
		{name: "same codec picks first", streams: []*Stream{
			{ID: 10, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng", Codec: "srt"},
			{ID: 11, StreamType: plexapi.StreamTypeSubtitle, LanguageCode: "eng", Codec: "srt"},
		}, langCode: "eng", wantID: 10, wantNil: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := FindSubtitleByLanguage(tt.streams, tt.langCode, langtag.TierIdentical)
			if tt.wantNil {
				if got != nil {
					t.Errorf("FindSubtitleByLanguage(streams, %q) = stream %d, want nil",
						tt.langCode, got.ID)
				}
				return
			}
			if got == nil {
				t.Fatalf("FindSubtitleByLanguage(streams, %q) = nil, want stream %d",
					tt.langCode, tt.wantID)
			}
			if int(got.ID) != tt.wantID {
				t.Errorf("FindSubtitleByLanguage(streams, %q).ID = %d, want %d",
					tt.langCode, got.ID, tt.wantID)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Property-based tests for extracted functions
// ---------------------------------------------------------------------------

func TestSubtitleScore(t *testing.T) {
	t.Parallel()
	tests := []struct {
		codec string
		want  int
	}{
		{"ass", 3},
		{"ssa", 3},
		{"ASS", 3},
		{"pgs", 2},
		{"vobsub", 2},
		{"idx", 2},
		{"dvb_subtitle", 2},
		{"srt", 1},
		{"smi", 1},
		{"vtt", 1},
		{"webvtt", 1},
		{"mov_text", 1},
		{"", 0},
		{"unknown", 0},
		{"dvdsub", 0},
		{"subrip", 0},
		{"hdmv_pgs_subtitle", 0},
	}
	for _, tt := range tests {
		t.Run(tt.codec, func(t *testing.T) {
			t.Parallel()
			if got := subtitleScore(&Stream{StreamType: plexapi.StreamTypeSubtitle, Codec: tt.codec}); got != tt.want {
				t.Errorf("subtitleScore(subtitle %q) = %d, want %d", tt.codec, got, tt.want)
			}
		})
	}
	if got := subtitleScore(&Stream{StreamType: plexapi.StreamTypeAudio, Codec: "srt"}); got != 0 {
		t.Errorf("subtitleScore(audio %q) = %d, want 0", "srt", got)
	}
}

func TestFindSubtitleByLanguageNeverPanics(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		nStreams := rapid.IntRange(0, 5).Draw(t, "n_streams")
		streams := make([]*Stream, nStreams)
		for i := range nStreams {
			streams[i] = &Stream{
				ID:           plexapi.FlexInt(rapid.IntRange(1, 1000).Draw(t, fmt.Sprintf("id_%d", i))),
				StreamType:   3,
				LanguageCode: rapid.StringMatching(`[a-z]{0,3}`).Draw(t, fmt.Sprintf("lang_%d", i)),
			}
		}
		langCode := rapid.StringMatching(`[a-z]{0,3}`).Draw(t, "target_lang")
		floor := langtag.TierIdentical
		result := FindSubtitleByLanguage(streams, langCode, floor)
		if result == nil {
			return
		}
		// The invariant is acceptance, not string equality. Two spellings of one
		// language canonicalize together, so a target of "eng" legitimately
		// returns a stream coded "en"; asserting the raw strings match was
		// falsifiable and passed only because the generator rarely drew a
		// colliding pair.
		if want, ok := langtag.Parse(langCode); ok {
			if !langtag.Prefer(want).Match(result.Lang(), floor) {
				t.Errorf("FindSubtitleByLanguage(target %q, floor %v) returned lang %q, which is not within the floor",
					langCode, floor, result.Lang())
			}
			return
		}
		// A target langtag cannot read falls back to exact comparison on the
		// coarse field, so there the raw strings really must agree.
		if result.LanguageCode != langCode {
			t.Errorf("FindSubtitleByLanguage(unreadable target %q) returned lang %q, want the same code",
				langCode, result.LanguageCode)
		}
	})
}

func TestFindSubtitleByLanguage_ReturnsHighestCodecScorePBT(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		codecs := []string{"srt", "ass", "ssa", "pgs", "vobsub", "webvtt", "mov_text", ""}
		n := rapid.IntRange(1, 10).Draw(t, "n")
		candidates := make([]*Stream, n)
		for i := range n {
			candidates[i] = &Stream{
				ID:           plexapi.FlexInt(i + 1),
				StreamType:   3,
				LanguageCode: rapid.SampledFrom([]string{"eng", "fra", "kor"}).Draw(t, fmt.Sprintf("lang_%d", i)),
				Codec:        rapid.SampledFrom(codecs).Draw(t, fmt.Sprintf("codec_%d", i)),
			}
		}
		targetLang := rapid.SampledFrom([]string{"eng", "fra", "kor"}).Draw(t, "target")
		got := FindSubtitleByLanguage(candidates, targetLang, langtag.TierIdentical)
		if got == nil {
			for _, s := range candidates {
				if s.LanguageCode == targetLang {
					t.Errorf("FindSubtitleByLanguage returned nil but candidate ID=%d has language %q", s.ID, targetLang)
				}
			}
			return
		}
		if got.LanguageCode != targetLang {
			t.Errorf("returned stream lang=%q, want %q", got.LanguageCode, targetLang)
		}
		gotScore := subtitleScore(got)
		for _, s := range candidates {
			if s.LanguageCode != targetLang {
				continue
			}
			if subtitleScore(s) > gotScore {
				t.Errorf("FindSubtitleByLanguage picked codec=%q (score=%d) but candidate ID=%d codec=%q has score=%d",
					got.Codec, gotScore, s.ID, s.Codec, subtitleScore(s))
			}
		}
	})
}

func TestSelectByLanguage_InvariantPBT(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		langs := []string{"eng", "jpn", "kor", "fra", ""}
		n := rapid.IntRange(0, 12).Draw(t, "n")
		streams := make([]*Stream, n)
		for i := range n {
			streams[i] = &Stream{
				ID:           plexapi.FlexInt(i + 1),
				LanguageCode: rapid.SampledFrom(langs).Draw(t, fmt.Sprintf("lang_%d", i)),
			}
		}
		target := rapid.SampledFrom(langs).Draw(t, "target")
		got := selectByLanguage(streams, target, langtag.TierIdentical)
		for _, s := range got {
			if s.LanguageCode != target {
				t.Errorf("selectByLanguage(%q): returned stream ID=%d has lang=%q", target, s.ID, s.LanguageCode)
			}
		}
		expected := 0
		for _, s := range streams {
			if s.LanguageCode == target {
				expected++
			}
		}
		if len(got) != expected {
			t.Errorf("selectByLanguage(%q): got %d streams, want %d", target, len(got), expected)
		}
	})
}

// ---------------------------------------------------------------------------
// Comparator-boundary tests for the scoring rules
// ---------------------------------------------------------------------------

// TestScoreAudio_PreferMoreChannelsBoundaries pins the exact comparator
// boundaries of the prefer_more_channels rule. The rule adds 2 only when
// 0 < ref.Channels < 3 and s.Channels > ref.Channels.
//
// given a reference/candidate pair sitting exactly on a comparator boundary
// when scoreAudio is computed with no other matching fields
// then the channel bonus must NOT apply (score stays 0).
func TestScoreAudio_PreferMoreChannelsBoundaries(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		refChannels int
		sChannels   int
		want        int
	}{
		// ref.Channels==0 fails the `ref.Channels > 0` guard, so no bonus.
		{name: "ref channels at zero, candidate higher", refChannels: 0, sChannels: 2, want: 0},
		// ref.Channels==3 fails the `ref.Channels < 3` guard, so no bonus.
		{name: "ref channels at upper limit, candidate higher", refChannels: 3, sChannels: 4, want: 0},
		// Sanity anchor: 2 channels ref with a richer candidate DOES earn
		// the bonus, so the rule is genuinely exercised by the boundary
		// cases above (not dead code).
		{name: "ref channels in range, candidate higher earns bonus", refChannels: 2, sChannels: 6, want: 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ref := &Stream{Channels: tc.refChannels}
			s := &Stream{Channels: tc.sChannels}

			got := scoreAudio(ref, s)

			if got != tc.want {
				t.Errorf("scoreAudio(ref.Channels=%d, s.Channels=%d) = %d, want %d",
					tc.refChannels, tc.sChannels, got, tc.want)
			}
		})
	}
}

// TestBestByScore_SelectsHighestAmongNegativeScores pins the bestScore sentinel
// initialiser. When every candidate scores below zero except one at exactly 0,
// the sentinel must start strictly below the lowest possible score so the real
// maximum still wins; a sentinel of 0 or above would leave the score-0 stream
// at index 1 unable to overtake the default index 0.
func TestBestByScore_SelectsHighestAmongNegativeScores(t *testing.T) {
	t.Parallel()
	streams := []*Stream{{ID: 1}, {ID: 2}}
	scoreFn := func(s *Stream) int {
		if s.ID == 1 {
			return -10
		}
		return 0
	}

	got := bestByScore(streams, scoreFn)

	if got == nil || got.ID != 2 {
		t.Errorf("bestByScore with scores [-10, 0] = %v, want stream ID=2 (the 0-score max)", got)
	}
}

// TestBestByScore_TieGoesToEarliest pins the strict `>` comparator. Documented
// contract: "Ties go to the earlier entry." A `>=` comparator would instead let
// a later equal-scoring stream overwrite the earlier one.
func TestBestByScore_TieGoesToEarliest(t *testing.T) {
	t.Parallel()
	streams := []*Stream{{ID: 1}, {ID: 2}}
	scoreFn := func(_ *Stream) int { return 5 }

	got := bestByScore(streams, scoreFn)

	if got == nil || got.ID != 1 {
		t.Errorf("bestByScore with tied scores = %v, want stream ID=1 (earliest on tie)", got)
	}
}

// TestScoreAudioNilRef pins the defensive nil-ref contract symmetric to
// scoreSubtitle's (TestScoreSubtitleStream/"nil ref returns 0"). scoreAudio
// guards `if ref == nil { return 0 }` and it is the one branch left uncovered
// in the package (go tool cover reports scoreAudio at 66.7%). A mutant dropping
// the guard would dereference a nil ref inside the audioScoreRules predicates
// and panic.
func TestScoreAudioNilRef(t *testing.T) {
	t.Parallel()
	if got := scoreAudio(nil, &Stream{Codec: "eac3", Channels: 6}); got != 0 {
		t.Errorf("scoreAudio(nil, s) = %d, want 0", got)
	}
}
