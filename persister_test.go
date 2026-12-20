package main

import (
	"maps"
	"testing"

	"github.com/cplieger/go/sealed/v2"
	"github.com/cplieger/plex-language-sync/internal/cache"
	"github.com/cplieger/plex-language-sync/internal/streams"
)

// Once the shutdown save begins, a deep scan's late save writes nothing, so no
// write lands after the last snapshot or outside the key file's lease.
func TestPersisterAdmitsNoSaveAfterTheShutdownSave(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := cache.New()
	c.SetSealer(sealed.NewEphemeral())
	p := &persister{cache: c, dir: dir}
	if err := p.final(); err != nil {
		t.Fatalf("final() = %v", err)
	}
	before := cacheFiles(t, dir)
	c.LearnLanguageProfile("1", streams.LanguageChoice{Audio: "jpn", Subtitle: "eng"})
	if err := p.save(); err != nil {
		t.Errorf("save() after final() = %v, want nil", err)
	}
	if after := cacheFiles(t, dir); !maps.Equal(after, before) {
		t.Error("a save after the shutdown save wrote the cache")
	}
}
