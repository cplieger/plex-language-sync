package fakeapi

import (
	"testing"

	"github.com/cplieger/plex-language-sync/internal/streams"
)

func TestCacheRoundTrip(t *testing.T) {
	t.Parallel()
	c := NewCache()

	// Processed dedup.
	if c.WasRecentlyProcessed("k1") {
		t.Error("fresh cache should not report k1 as processed")
	}
	c.MarkProcessed("k1")
	if !c.WasRecentlyProcessed("k1") {
		t.Error("after MarkProcessed, WasRecentlyProcessed should be true")
	}

	// Language profile round-trip.
	c.LearnLanguageProfile("user1", streams.LanguageChoice{Audio: "eng", Subtitle: "fra"})
	if got, ok := c.SubtitleLangForAudio("user1", "eng"); !ok || got != "fra" {
		t.Errorf("SubtitleLangForAudio = (%q, %v), want (fra, true)", got, ok)
	}
	if _, ok := c.SubtitleLangForAudio("user1", "nope"); ok {
		t.Error("unknown audio lang should return ok=false")
	}

	// Empty audioLang is ignored (matches internal/cache).
	c.LearnLanguageProfile("user1", streams.LanguageChoice{Audio: "", Subtitle: "fra"})
	if _, ok := c.SubtitleLangForAudio("user1", ""); ok {
		t.Error("empty audio lang should not be stored")
	}
}
