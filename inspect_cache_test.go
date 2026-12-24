package main

import (
	"context"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cplieger/go/slogx/capture"
	"github.com/cplieger/plex-language-sync/internal/cache"
)

// cacheFiles reads every file directly in dir, by name.
func cacheFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[e.Name()] = string(raw)
	}
	return files
}

// A refused cache file beside a migration the start would owe stops the start
// with exit 1 and one ERROR that names the file and its remedy, never the
// folder's path, and writes no cache file. Not parallel: it swaps the default
// logger.
func TestInspectCacheStopsOnARefusedFileBeforeAnyWrite(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"cache.json":    `{"processed_episodes":{},"language_profiles":{"1":{"jpn":"eng"}},"user_tokens":null}`,
		"profiles.json": "{not json",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before := cacheFiles(t, dir)
	rec := capture.Default(t)
	drained := false
	_, code, ok := inspectCache(t.Context(), dir, func() { drained = true })
	if ok || code != 1 || !drained {
		t.Fatalf("inspectCache() = code %d, ok %v, drained %v; want 1, false, true", code, ok, drained)
	}
	if n := rec.CountLevel(slog.LevelError, ""); n != 1 || rec.CountExact("cache.file.refused") != 1 {
		t.Errorf("logged %v, want one ERROR, cache.file.refused", rec.Messages())
	}
	for key, want := range map[capture.AttrName]string{
		"file": "profiles.json",
		"fix":  (&cache.FileError{Name: "profiles.json"}).Fix(),
	} {
		if got, _ := rec.AttrValueExact("cache.file.refused", key); got != want {
			t.Errorf("cache.file.refused %s = %q, want %q", key, got, want)
		}
	}
	if got, _ := rec.AttrValueExact("cache.file.refused", "error"); got == "" || strings.Contains(got, dir) {
		t.Errorf("cache.file.refused error = %q, want the cause without the folder's path", got)
	}
	if after := cacheFiles(t, dir); !maps.Equal(after, before) {
		t.Errorf("the stopped start changed the cache files: %v, want %v", after, before)
	}
}

// Not parallel: inspectCache logs through the process-global default logger.
func TestInspectCacheShutdownLogsNoError(t *testing.T) {
	rec := capture.Default(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	drained := false
	_, code, ok := inspectCache(ctx, dir, func() { drained = true })
	if ok || code != 0 || !drained {
		t.Fatalf("inspectCache(cancelled) = code %d, ok %v, drained %v; want 0, false, true", code, ok, drained)
	}
	if n := rec.CountLevel(slog.LevelError, ""); n != 0 {
		t.Errorf("a shutdown during the read logged %d ERROR lines: %v", n, rec.Messages())
	}
}
