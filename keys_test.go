package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/go/sealed/v2"
	"github.com/cplieger/go/slogx/capture"
	"github.com/cplieger/plex-language-sync/internal/cache"
)

// writeTokensFile writes a tokens.json holding tokens as stored values.
func writeTokensFile(t *testing.T, dir string, tokens map[string]string) {
	t.Helper()
	raw, err := json.Marshal(map[string]map[string]string{"user_tokens": tokens})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tokens.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// With no key file the start decides from the cache it read: sealed tokens in
// tokens.json are an outage, a refused cache file stops the start, and
// anything else is a first start that creates the key. Neither stop creates a
// key or changes a cache file.
// Not parallel: openKeysAndCache logs through the process-global default logger.
func TestOpenKeysAndCacheWithNoKey(t *testing.T) {
	sealedTok, err := sealed.NewEphemeral().SealAtRest("plex-language-sync.user-token", []byte("t"))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		tokens     map[string]string
		files      map[string]string
		name       string
		wantLog    string
		wantOK     bool
		wantCreate bool
	}{
		{name: "first start creates the key file", wantOK: true, wantCreate: true},
		{
			name:   "upgrade from the old format creates the key file",
			tokens: map[string]string{"1": "enc:AAAA"}, wantOK: true, wantCreate: true,
		},
		{
			name:   "a legacy cache.json's plaintext tokens are a first start",
			files:  map[string]string{"cache.json": `{"processed_episodes":{},"language_profiles":{},"user_tokens":{"1":"plain"}}`},
			wantOK: true, wantCreate: true,
		},
		{
			name:    "sealed tokens with no key file is an outage",
			tokens:  map[string]string{"1": sealedTok},
			wantLog: "keys.open.missing",
		},
		{
			name:    "a damaged tokens.json stops the start",
			files:   map[string]string{"tokens.json": "{not json"},
			wantLog: "cache.file.refused",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := capture.Default(t)
			dir := t.TempDir()
			if tc.tokens != nil {
				writeTokensFile(t, dir, tc.tokens)
			}
			for name, content := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			before := cacheFiles(t, dir)
			path := filepath.Join(dir, "keys", "key")

			kf, snap, ok := openKeysAndCache(t.Context(), path, dir)
			if ok {
				t.Cleanup(func() { snap.Close(); closeKeys(kf) })
			}
			if ok != tc.wantOK {
				t.Fatalf("openKeysAndCache() ok = %v, want %v: %v", ok, tc.wantOK, rec.Records())
			}
			_, statErr := os.Stat(path)
			if created := statErr == nil; created != tc.wantCreate {
				t.Errorf("key file created = %v, want %v", created, tc.wantCreate)
			}
			if tc.wantOK && kf.Sealer().KeyIDs().Current == "" {
				t.Error("openKeysAndCache() returned a key file holding no key")
			}
			if tc.wantOK {
				return
			}
			if n := rec.CountLevel(slog.LevelError, ""); n != 1 || rec.CountExact(tc.wantLog) != 1 {
				t.Errorf("logged %v, want one ERROR, %s", rec.Messages(), tc.wantLog)
			}
			if after := cacheFiles(t, dir); !maps.Equal(after, before) {
				t.Errorf("the stopped start changed the cache files: %v, want %v", after, before)
			}
		})
	}
}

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

// A refused cache file stops the start with one ERROR that names the file and
// its remedy, never the folder's path. Not parallel: openKeysAndCache logs
// through the process-global default logger.
func TestOpenKeysAndCacheNamesTheRefusedFileAndItsFix(t *testing.T) {
	rec := capture.Default(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := openKeysAndCache(t.Context(), filepath.Join(dir, "keys", "key"), dir); ok {
		t.Fatal("openKeysAndCache() accepted a state.json holding null")
	}
	for key, want := range map[capture.AttrName]string{
		"file": "state.json",
		"fix":  "stop the container, then delete state.json: it only records which episodes were handled lately",
	} {
		if got, _ := rec.AttrValueExact("cache.file.refused", key); got != want {
			t.Errorf("cache.file.refused %s = %q, want %q", key, got, want)
		}
	}
	if got, _ := rec.AttrValueExact("cache.file.refused", "error"); got == "" || strings.Contains(got, dir) {
		t.Errorf("cache.file.refused error = %q, want the cause without the folder's path", got)
	}
}

// The cache is read under the key file's lease, so a start that waits for a
// stopping container reads what that container saved last. Not parallel: it
// swaps the key file seam and the default logger.
func TestOpenKeysAndCacheReadsAfterTheLease(t *testing.T) {
	capture.Default(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "keys", "key")
	old, first, ok := openKeysAndCache(t.Context(), path, dir)
	if !ok {
		t.Fatal("the first start failed")
	}
	first.Close()
	writeProfiles := func(lang string) {
		t.Helper()
		raw := `{"language_profiles":{"1":{"jpn":"` + lang + `"}}}`
		tmp := filepath.Join(dir, "profiles.tmp")
		if err := os.WriteFile(tmp, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, filepath.Join(dir, "profiles.json")); err != nil {
			t.Fatal(err)
		}
	}
	writeProfiles("before-stop")

	waiting := make(chan struct{})
	prev := openKeyFileAt
	t.Cleanup(func() { openKeyFileAt = prev })
	openKeyFileAt = func(ctx context.Context, p string, opts ...sealed.KeyFileOption) (*sealed.KeyFile, error) {
		close(waiting)
		return prev(ctx, p, opts...)
	}
	type result struct {
		kf   *sealed.KeyFile
		snap *cache.Snapshot
		ok   bool
	}
	done := make(chan result, 1)
	go func() {
		kf, snap, ok := openKeysAndCache(t.Context(), path, dir)
		done <- result{kf, snap, ok}
	}()
	<-waiting
	// The stopping container's shutdown save, then its close.
	writeProfiles("saved-at-stop")
	closeKeys(old)

	r := <-done
	if !r.ok {
		t.Fatal("the next start failed")
	}
	defer closeKeys(r.kf)
	c := cache.New()
	c.SetSealer(r.kf.Sealer())
	c.Load(r.snap)
	if got, _ := c.SubtitleLangForAudio("1", "jpn"); got != "saved-at-stop" {
		t.Errorf("the next start loaded the profile %q, want the one saved before the lease was released", got)
	}
}

// A lease that is never released stops the start with keys.open.failed, and
// the cache is neither read nor changed. Not parallel: it shortens the wait
// and swaps the default logger.
func TestOpenKeysAndCacheStopsWhenTheLeaseNeverFrees(t *testing.T) {
	rec := capture.Default(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "keys", "key")
	holder, first, ok := openKeysAndCache(t.Context(), path, dir)
	if !ok {
		t.Fatal("the first start failed")
	}
	first.Close()
	defer closeKeys(holder)
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := cacheFiles(t, dir)
	prev := keyFileWait
	keyFileWait = 200 * time.Millisecond
	t.Cleanup(func() { keyFileWait = prev })

	if _, _, ok := openKeysAndCache(t.Context(), path, dir); ok {
		t.Fatal("a second start succeeded while the first holds the key file")
	}
	if n := rec.CountExact("keys.open.failed"); n != 1 {
		t.Errorf("logged %v, want keys.open.failed once", rec.Messages())
	}
	if got, _ := rec.AttrValueExact("keys.open.failed", "error"); !strings.Contains(got, sealed.ErrKeyFileInUse.Error()) {
		t.Errorf("keys.open.failed error = %q, want the key file in use", got)
	}
	if n := rec.CountExact("cache.file.refused"); n != 0 {
		t.Errorf("the start read the cache without the lease: %v", rec.Messages())
	}
	if after := cacheFiles(t, dir); !maps.Equal(after, before) {
		t.Errorf("the stopped start changed the cache files: %v, want %v", after, before)
	}
}

// Not parallel: openKeysAndCache logs through the process-global default logger.
func TestOpenKeysReopensTheSameKey(t *testing.T) {
	capture.Default(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "keys", "key")

	first, snap, ok := openKeysAndCache(t.Context(), path, dir)
	if !ok {
		t.Fatal("first openKeysAndCache() failed")
	}
	snap.Close()
	v, err := first.Sealer().SealAtRest("p", []byte("t"))
	if err != nil {
		t.Fatal(err)
	}
	closeKeys(first)

	again, snap, ok := openKeysAndCache(t.Context(), path, dir)
	if !ok {
		t.Fatal("second openKeysAndCache() failed")
	}
	snap.Close()
	defer closeKeys(again)
	if _, _, err := again.Sealer().OpenAtRest("p", v); err != nil {
		t.Errorf("the reopened key file does not open what the first sealed: %v", err)
	}
}

// Not parallel: openStartupState logs through the process-global default logger.
func TestOpenStartupStateShutdownLogsNoError(t *testing.T) {
	rec := capture.Default(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	drained := false

	_, _, code, ok := openStartupState(ctx, filepath.Join(t.TempDir(), "keys", "key"), t.TempDir(), func() { drained = true })
	if ok || code != 0 || !drained {
		t.Fatalf("openStartupState(cancelled) = code %d, ok %v, drained %v; want 0, false, true", code, ok, drained)
	}
	if n := rec.CountLevel(slog.LevelError, ""); n != 0 {
		t.Errorf("a shutdown during the open logged %d ERROR lines: %v", n, rec.Messages())
	}
}

// A key folder that group and others can enter is the operator's setup: the key
// file is created in it, and the creation warns of the folder's reach with no part
// of its path.
// Not parallel: openKeysAndCache logs through the process-global default logger.
func TestOpenKeysReportsAFolderOthersCanReach(t *testing.T) {
	rec := capture.Default(t)
	dir := t.TempDir()
	keys := filepath.Join(dir, "dirmarker")
	if err := os.Mkdir(keys, 0o700); err != nil {
		t.Fatal(err)
	}
	// Mkdir applies the umask, so widen the mode after it.
	if err := os.Chmod(keys, 0o755); err != nil {
		t.Fatal(err)
	}
	kf, snap, ok := openKeysAndCache(t.Context(), filepath.Join(keys, "filemarker"), dir)
	if !ok {
		t.Fatalf("openKeysAndCache() failed, want the key file created: %v", rec.Records())
	}
	t.Cleanup(func() { snap.Close(); closeKeys(kf) })
	if _, err := os.Stat(filepath.Join(keys, "filemarker")); err != nil {
		t.Errorf("the key file is not on disk: %v", err)
	}
	const reachable = "filesafe: private directory is not shown owner-only"
	if reach, found := rec.AttrValueExact(reachable, "reach"); !found || reach == "" {
		t.Errorf("%s reach = %q (found %v), want the folder's reach: %v", reachable, reach, found, rec.Messages())
	}
	for _, r := range rec.Records() {
		if r.Message == reachable && r.Level != slog.LevelWarn {
			t.Errorf("%s logged at %v, want WARN", reachable, r.Level)
		}
	}
	for _, r := range rec.Records() {
		r.Attrs(func(a slog.Attr) bool {
			for _, part := range []string{dir, "dirmarker", "filemarker"} {
				if strings.Contains(a.Value.String(), part) {
					t.Errorf("%s %s = %q carries %q", r.Message, a.Key, a.Value, part)
				}
			}
			return true
		})
	}
}

// Not parallel: openKeysAndCache logs through the process-global default logger.
func TestOpenKeysLogsTheSealedErrorWithoutThePath(t *testing.T) {
	privateDir := func(t *testing.T, keys string) {
		t.Helper()
		if err := os.Mkdir(keys, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	keyFile := func(text string) func(t *testing.T, keys string) {
		return func(t *testing.T, keys string) {
			t.Helper()
			privateDir(t, keys)
			if err := os.WriteFile(filepath.Join(keys, "filemarker"), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	cases := []struct {
		prepare func(t *testing.T, keys string)
		name    string
		msg     capture.Message
		want    string
		absent  string
	}{
		{
			name: "a file where the folder belongs",
			prepare: func(t *testing.T, keys string) {
				t.Helper()
				if err := os.WriteFile(keys, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			msg:  "keys.open.failed",
			want: "sealed: key file: not a directory",
		},
		{
			name:    "a version of nine digits",
			prepare: keyFile("sealed-key/v123456789\n"),
			msg:     "keys.open.failed",
			want:    "sealed: not a key file this release reads: line 1: sealed-key/v123456789, this release reads sealed-key/v1",
		},
		{
			name:    "a version of ten digits",
			prepare: keyFile("sealed-key/v1234567890\n"),
			msg:     "keys.open.failed",
			want:    "sealed: not a key file this release reads: line 1: not a key file version line",
			absent:  "1234567890",
		},
		{
			name:    "a key line in another format",
			prepare: keyFile("sealed-key/v1\ncurrent linemarker\n"),
			msg:     "keys.open.failed",
			want:    "sealed: not a key file this release reads: line 2: id not 32 hex digits",
			absent:  "linemarker",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := capture.Default(t)
			dir := t.TempDir()
			keys := filepath.Join(dir, "dirmarker")
			tc.prepare(t, keys)

			kf, snap, ok := openKeysAndCache(t.Context(), filepath.Join(keys, "filemarker"), dir)
			if ok {
				snap.Close()
				closeKeys(kf)
				t.Fatal("openKeysAndCache() succeeded, want a failure")
			}
			text, found := rec.AttrValueExact(tc.msg, "error")
			if !found {
				t.Fatalf("logged %v, want %s with an error", rec.Messages(), tc.msg)
			}
			if text != tc.want {
				t.Errorf("%s error = %q, want %q", tc.msg, text, tc.want)
			}
			if setting, _ := rec.AttrValueExact(tc.msg, "setting"); setting != "KEY_PATH" {
				t.Errorf("%s setting = %q, want KEY_PATH", tc.msg, setting)
			}
			for _, r := range rec.Records() {
				r.Attrs(func(a slog.Attr) bool {
					for _, part := range []string{dir, "dirmarker", "filemarker", tc.absent} {
						if part != "" && strings.Contains(a.Value.String(), part) {
							t.Errorf("%s %s = %q carries %q", r.Message, a.Key, a.Value, part)
						}
					}
					return true
				})
			}
		})
	}
}

// rotatedKey creates the key file at path, seals "t2" under it, rotates it and
// releases it, returning the token as stored: a start that opens it owes a
// reseal.
func rotatedKey(t *testing.T, path string) (stored string) {
	t.Helper()
	ctx := t.Context()
	kf, err := sealed.OpenKeyFile(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer closeKeys(kf)
	if err := kf.Create(ctx); err != nil {
		t.Fatal(err)
	}
	if stored, err = kf.Sealer().SealAtRest("plex-language-sync.user-token", []byte("t2")); err != nil {
		t.Fatal(err)
	}
	none := func(context.Context, sealed.ResealInput) (sealed.ResealPending, error) {
		return sealed.ResealPending{}, nil
	}
	hook := sealed.ResealHook{
		Pending: none,
		Reseal:  func(context.Context, sealed.ResealInput) (int, error) { return 0, nil },
	}
	var stdout, stderr bytes.Buffer
	in := sealed.RotateInput{KeyFile: kf, Hooks: map[string]sealed.ResealHook{"plex-language-sync.tokens": hook}}
	if code := sealed.RunRotateKey(ctx, in, nil, &stdout, &stderr); code != 0 {
		t.Fatalf("RunRotateKey() = %d, stderr %s", code, stderr.String())
	}
	return stored
}

// A refused cache file beside a migration or a reseal the start would owe
// stops the start with exit 1 and one refusal, writes no cache file and, with
// no key, creates none. Not parallel: it swaps the default logger.
func TestOpenStartupStateStopsOnARefusedFileBeforeAnyWrite(t *testing.T) {
	for _, tc := range []struct {
		files   func(t *testing.T, keyPath string) map[string]string
		name    string
		refused string
		hasKey  bool
	}{
		{
			name: "a migration owed beside a damaged profiles.json", refused: "profiles.json",
			files: func(*testing.T, string) map[string]string {
				return map[string]string{
					"cache.json":    `{"processed_episodes":{},"language_profiles":{"1":{"jpn":"eng"}},"user_tokens":null}`,
					"profiles.json": "{not json",
				}
			},
		},
		{
			name: "a reseal owed beside a damaged state.json", refused: "state.json", hasKey: true,
			files: func(t *testing.T, keyPath string) map[string]string {
				t.Helper()
				return map[string]string{
					"tokens.json": `{"user_tokens":{"2":"` + rotatedKey(t, keyPath) + `"}}`,
					"state.json":  "null",
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			keyPath := filepath.Join(t.TempDir(), "keys", "key")
			for name, content := range tc.files(t, keyPath) {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			before := cacheFiles(t, dir)
			rec := capture.Default(t)
			drained := false
			_, _, code, ok := openStartupState(t.Context(), keyPath, dir, func() { drained = true })
			if ok || code != 1 || !drained {
				t.Fatalf("openStartupState() = code %d, ok %v, drained %v; want 1, false, true", code, ok, drained)
			}
			if n := rec.CountLevel(slog.LevelError, ""); n != 1 || rec.CountExact("cache.file.refused") != 1 {
				t.Errorf("logged %v, want one ERROR, cache.file.refused", rec.Messages())
			}
			if got, _ := rec.AttrValueExact("cache.file.refused", "file"); got != tc.refused {
				t.Errorf("cache.file.refused file = %q, want %q", got, tc.refused)
			}
			if got, _ := rec.AttrValueExact("cache.file.refused", "fix"); got != (&cache.FileError{Name: tc.refused}).Fix() {
				t.Errorf("cache.file.refused fix = %q, want %s's", got, tc.refused)
			}
			if after := cacheFiles(t, dir); !maps.Equal(after, before) {
				t.Errorf("the stopped start changed the cache files: %v, want %v", after, before)
			}
			_, err := os.Lstat(keyPath)
			if tc.hasKey && err != nil || !tc.hasKey && !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("key file lstat = %v, want it present %v", err, tc.hasKey)
			}
		})
	}
}
