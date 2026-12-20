package cache

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/sealed/v2"
	"github.com/cplieger/go/slogx/capture"
)

// loadDir inspects dir and loads it into c, as the start does.
func loadDir(t *testing.T, c *Cache, dir string) error {
	t.Helper()
	snap, err := Inspect(t.Context(), dir)
	if err != nil {
		return err
	}
	c.Load(snap)
	return nil
}

// accepted is a smallest file each name accepts: its key, null.
var accepted = map[string]string{
	legacyCacheFile: `{"processed_episodes":null,"language_profiles":null,"user_tokens":null}`,
	profilesFile:    `{"language_profiles":null}`,
	tokensFile:      `{"user_tokens":null}`,
	stateFile:       `{"processed_episodes":null}`,
}

// entryOf reads what is at path without following a link: the digest of a
// regular file's bytes, or the type of anything else, so a test can tell the
// start left it as it was.
func entryOf(t *testing.T, path string) string {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", filepath.Base(path), err)
	}
	if !fi.Mode().IsRegular() {
		return fi.Mode().Type().String()
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// digestOf is entryOf's answer for a regular file holding content.
func digestOf(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// Every cache file the start finds must load, or the start stops on it, names
// it and changes nothing.
func TestInspect_eachOutcome(t *testing.T) {
	t.Parallel()
	type row struct {
		setup func(t *testing.T, path string)
		want  error // nil with refused false: accepted
		name  string
		// refused: a *FileError, matching want when want is set
		refused bool
	}
	write := func(content string) func(t *testing.T, path string) {
		return func(t *testing.T, path string) {
			t.Helper()
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, file := range []string{legacyCacheFile, profilesFile, tokensFile, stateFile} {
		rows := []row{
			{name: "accepted", setup: write(accepted[file])},
			{name: "not JSON", setup: write("{not json"), want: errNotObject, refused: true},
			{name: "empty", setup: write(""), want: errNotObject, refused: true},
			{name: "a top-level null", setup: write("null"), want: errNotObject, refused: true},
			{name: "an array", setup: write("[]"), want: errNotObject, refused: true},
			{name: "an object without its key", setup: write(`{"applied":{}}`), refused: true},
			{name: "a link", want: filesafe.ErrSymlinkTarget, refused: true, setup: func(t *testing.T, path string) {
				t.Helper()
				target := path + ".target"
				write(accepted[file])(t, target)
				if err := os.Symlink(filepath.Base(target), path); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			}},
			{name: "a folder", want: filesafe.ErrNotRegular, refused: true, setup: func(t *testing.T, path string) {
				t.Helper()
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			}},
			{name: "over the cap", want: filesafe.ErrFileTooLarge, refused: true, setup: func(t *testing.T, path string) {
				t.Helper()
				write(accepted[file])(t, path)
				if err := os.Truncate(path, maxCacheSize+1); err != nil {
					t.Fatal(err)
				}
			}},
		}
		for _, tc := range rows {
			t.Run(file+" "+tc.name, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				path := filepath.Join(dir, file)
				tc.setup(t, path)
				before := entryOf(t, path)
				snap, err := Inspect(t.Context(), dir)
				if !tc.refused {
					if err != nil {
						t.Fatalf("Inspect() = %v, want %s accepted", err, file)
					}
					defer snap.Close()
					if !snap.present(file) {
						t.Errorf("Inspect() did not record %s as present", file)
					}
					return
				}
				fe, ok := errors.AsType[*FileError](err)
				if !ok || fe.Name != file {
					t.Fatalf("Inspect() = %v, want a refusal of %s", err, file)
				}
				if tc.want != nil && !errors.Is(err, tc.want) {
					t.Errorf("Inspect() = %v, want it to match %v", err, tc.want)
				}
				if fe.Fix() == "" || !strings.Contains(fe.Fix(), file) {
					t.Errorf("Fix() = %q, want the remedy that names %s", fe.Fix(), file)
				}
				if after := entryOf(t, path); after != before {
					t.Errorf("the refused %s changed", file)
				}
			})
		}
	}
}

// IsFileName knows the four files Inspect reads and no other name.
func TestIsFileName(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{
		legacyCacheFile: true, profilesFile: true, tokensFile: true, stateFile: true,
		"keys": false, "profiles.json.tmp": false, "": false,
	} {
		if got := IsFileName(name); got != want {
			t.Errorf("IsFileName(%q) = %v, want %v", name, got, want)
		}
	}
}

// A file filesafe saw replaced while it opened is refused, never read as
// missing, so a restore landing during the start stops it rather than start
// that section empty. Not parallel: it stubs a seam.
func TestInspect_refusesAReplacementMidOpen(t *testing.T) {
	dir := savedWithAProfile(t)
	stubSeam(t, &openRegular, func(root *os.Root, name string) (*os.File, os.FileInfo, error) {
		if name == stateFile {
			return nil, nil, fmt.Errorf("%w: %w", filesafe.ErrRaced, fs.ErrNotExist)
		}
		return filesafe.OpenRegularInRootNoFollow(root, name)
	})
	_, err := Inspect(t.Context(), dir)
	fe, ok := errors.AsType[*FileError](err)
	if !ok || fe.Name != stateFile || !errors.Is(err, filesafe.ErrRaced) {
		t.Errorf("Inspect() with %s replaced mid-open = %v, want its refusal matching filesafe.ErrRaced", stateFile, err)
	}
}

// A read that fails after a good open stops the start, names the file by its
// base name alone and keeps its bytes. Not parallel: it stubs a seam.
func TestInspect_refusesAReadFailureAfterAGoodOpen(t *testing.T) {
	dir := savedWithAProfile(t)
	before := entryOf(t, filepath.Join(dir, profilesFile))
	stubSeam(t, &readBounded, func(ctx context.Context, f *os.File, n int64) ([]byte, error) {
		if filepath.Base(f.Name()) == profilesFile {
			return nil, &fs.PathError{Op: "read", Path: f.Name(), Err: syscall.EIO}
		}
		return filesafe.ReadBoundedFile(ctx, f, n)
	})
	_, err := Inspect(t.Context(), dir)
	fe, ok := errors.AsType[*FileError](err)
	if !ok || fe.Name != profilesFile || !errors.Is(err, syscall.EIO) {
		t.Fatalf("Inspect() with a failing read of %s = %v, want its refusal matching EIO", profilesFile, err)
	}
	if strings.Contains(err.Error(), dir) {
		t.Errorf("the refusal %q carries the folder's path", err)
	}
	if after := entryOf(t, filepath.Join(dir, profilesFile)); after != before {
		t.Errorf("the refused %s changed", profilesFile)
	}
}

// A refusal of another user's file keeps its bytes, so the operator's restore
// under the wrong owner survives for a chown. Not parallel: it stubs a seam.
func TestInspect_refusesACacheFileAnotherUserOwnsAndKeepsIt(t *testing.T) {
	dir := savedWithAProfile(t)
	before := entryOf(t, filepath.Join(dir, profilesFile))
	stubSeam(t, &checkDataFile, checkProfilesFile(func() (*filesafe.Reach, error) {
		return nil, filesafe.ErrNotOwned
	}))
	_, err := Inspect(t.Context(), dir)
	fe, ok := errors.AsType[*FileError](err)
	if !ok || fe.Name != profilesFile || !errors.Is(err, filesafe.ErrNotOwned) {
		t.Errorf("Inspect() with another user's %s = %v, want its refusal matching filesafe.ErrNotOwned", profilesFile, err)
	}
	if after := entryOf(t, filepath.Join(dir, profilesFile)); after != before {
		t.Errorf("the refused %s changed", profilesFile)
	}
}

// A cache.json written by a release before the split (all three sections and
// the retired last_scheduler_run, as MarshalIndent wrote them) loads and is
// migrated.
func TestInspect_acceptsAPreSplitCacheJSON(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const preSplit = `{
  "processed_episodes": {
    "timeline:9": 1700000000
  },
  "language_profiles": {
    "1": {
      "jpn": "eng"
    }
  },
  "user_tokens": {
    "2": "plain-tok"
  },
  "last_scheduler_run": 1700000000
}`
	if err := os.WriteFile(filepath.Join(dir, legacyCacheFile), []byte(preSplit), 0o600); err != nil {
		t.Fatal(err)
	}
	c := newSealed()
	if err := loadDir(t, c, dir); err != nil {
		t.Fatalf("Load() of a pre-split cache.json = %v", err)
	}
	// The 2023 dedup key is past the 24 h window, so the migration save prunes it.
	if c.data.LanguageProfiles["1"]["jpn"] != "eng" {
		t.Errorf("migrated profiles = %v, want the pre-split section", c.data.LanguageProfiles)
	}
	for _, name := range splitNames {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("the migration did not write %s: %v", name, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, legacyCacheFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("cache.json is still there after its migration (lstat: %v)", err)
	}
}

// previousKeyToken returns a Sealer whose previous key sealed "t2" as stored,
// so a start that opens stored owes a reseal.
func previousKeyToken(t *testing.T) (s *sealed.Sealer, stored string) {
	t.Helper()
	ctx := t.Context()
	kf, err := sealed.OpenKeyFile(ctx, filepath.Join(t.TempDir(), "keys", "key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kf.Close() })
	if err := kf.Create(ctx); err != nil {
		t.Fatal(err)
	}
	s = kf.Sealer()
	if stored, err = s.SealAtRest(tokenPurpose, []byte("t2")); err != nil {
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
	return s, stored
}

// The start writes only what it owes: the split files a legacy cache.json
// still supplies, and tokens.json for a reseal. A file it accepted and owes
// nothing is left byte for byte, an unknown field a newer release wrote
// included.
func TestLoad_writesOnlyWhatTheStartOwes(t *testing.T) {
	t.Parallel()
	const legacy = `{"processed_episodes":{"timeline:1":2000000000},"language_profiles":{"1":{"jpn":"LEGACY"}},"user_tokens":null}`
	const state = `{"processed_episodes":{"timeline:9":2000000000},"from_a_newer_release":1}`
	const profiles = `{"language_profiles":{"1":{"jpn":"SPLIT"}},"from_a_newer_release":1}`
	for _, tc := range []struct {
		files     map[string]string // the folder before the start; tokens.json "RESEAL" holds a previous-key token
		name      string
		rewritten []string
		kept      []string
	}{
		{
			name:      "a migration and a reseal",
			files:     map[string]string{legacyCacheFile: legacy, tokensFile: "RESEAL", stateFile: state},
			rewritten: []string{profilesFile, tokensFile},
			kept:      []string{stateFile},
		},
		{
			name:      "a migration only",
			files:     map[string]string{legacyCacheFile: legacy, stateFile: state},
			rewritten: []string{profilesFile, tokensFile},
			kept:      []string{stateFile},
		},
		{
			name:      "a reseal only",
			files:     map[string]string{profilesFile: profiles, tokensFile: "RESEAL", stateFile: state},
			rewritten: []string{tokensFile},
			kept:      []string{profilesFile, stateFile},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, stored := previousKeyToken(t)
			dir := t.TempDir()
			written := map[string]string{}
			for name, content := range tc.files {
				if content == "RESEAL" {
					content = `{"user_tokens":{"2":"` + stored + `"}}`
				}
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				written[name] = digestOf(content)
			}
			c := New()
			c.SetSealer(s)
			if err := loadDir(t, c, dir); err != nil {
				t.Fatalf("Load() = %v", err)
			}
			for _, name := range tc.kept {
				if got := entryOf(t, filepath.Join(dir, name)); got != written[name] {
					t.Errorf("the start rewrote %s, which it accepted and owed nothing", name)
				}
			}
			for _, name := range tc.rewritten {
				if got := entryOf(t, filepath.Join(dir, name)); got == written[name] {
					t.Errorf("the start did not write %s, which it owed", name)
				}
			}
			if tc.files[tokensFile] == "RESEAL" {
				if _, current, err := s.OpenAtRest(tokenPurpose, readTokens(t, dir)["2"]); err != nil || !current {
					t.Errorf("tokens.json after the start opens current=%v, err=%v; want the current key", current, err)
				}
			}
			if _, ok := tc.files[legacyCacheFile]; ok {
				if _, err := os.Lstat(filepath.Join(dir, legacyCacheFile)); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("cache.json is still there once the split set is on disk (lstat: %v)", err)
				}
			}
			if c.data.LanguageProfiles["1"]["jpn"] == "" {
				t.Errorf("profiles = %v, want the section the start read", c.data.LanguageProfiles)
			}
		})
	}
}

// cache.json stays until every split file is known to be on disk for good;
// the next start that accepts the whole split set confirms it and retires the
// legacy file without rewriting a split file. Not parallel: it stubs a seam
// and swaps the default logger.
func TestLoad_keepsTheLegacyFileUntilTheSplitSetIsDurable(t *testing.T) {
	dir := t.TempDir()
	legacyWrite(t, dir, cacheData{LanguageProfiles: map[string]map[string]string{"1": {"jpn": "eng"}}})
	prev := writeInRoot
	t.Cleanup(func() { writeInRoot = prev })
	writeInRoot = func(ctx context.Context, root *os.Root, name string, data []byte, opts ...filesafe.WriteOption) (filesafe.Result, error) {
		res, err := filesafe.WriteFileInRoot(ctx, root, name, data, opts...)
		res.Durable = false
		return res, err
	}
	rec := capture.Default(t)
	if err := loadDir(t, newSealed(), dir); err != nil {
		t.Fatalf("Load() = %v", err)
	}
	if n := rec.CountExact("cache.legacy.kept"); n != 1 {
		t.Errorf("logged %d cache.legacy.kept lines with no folder sync confirmed, want 1: %v", n, rec.Messages())
	}
	if _, err := os.Lstat(filepath.Join(dir, legacyCacheFile)); err != nil {
		t.Fatalf("cache.json went before the split set was durable: %v", err)
	}
	split := map[string]string{}
	for _, name := range splitNames {
		split[name] = entryOf(t, filepath.Join(dir, name))
	}

	writeInRoot = prev
	again := newSealed()
	if err := loadDir(t, again, dir); err != nil {
		t.Fatalf("the next Load() = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, legacyCacheFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the next start kept cache.json beside a complete split set (lstat: %v)", err)
	}
	for name, want := range split {
		if got := entryOf(t, filepath.Join(dir, name)); got != want {
			t.Errorf("the next start rewrote %s", name)
		}
	}
	if again.data.LanguageProfiles["1"]["jpn"] != "eng" {
		t.Errorf("profiles = %v, want the migrated section", again.data.LanguageProfiles)
	}
}

// A cache.json replaced after the start read it is not the file the start may
// retire: it stays, with one WARN. Not parallel: it swaps the default logger.
func TestLoad_keepsALegacyFileReplacedSinceTheStartReadIt(t *testing.T) {
	dir := savedWithAProfile(t)
	legacyWrite(t, dir, cacheData{LanguageProfiles: map[string]map[string]string{"1": {"jpn": "STALE"}}})
	snap, err := Inspect(t.Context(), dir)
	if err != nil {
		t.Fatalf("Inspect() = %v", err)
	}
	restored := filepath.Join(dir, "restored.json")
	if err := os.WriteFile(restored, []byte(accepted[legacyCacheFile]), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(restored, filepath.Join(dir, legacyCacheFile)); err != nil {
		t.Fatal(err)
	}
	rec := capture.Default(t)
	newSealed().Load(snap)
	if got := entryOf(t, filepath.Join(dir, legacyCacheFile)); got != digestOf(accepted[legacyCacheFile]) {
		t.Error("cache.json is not the file put there after the start read it")
	}
	if n := rec.CountExact("cache.legacy.kept"); n != 1 {
		t.Errorf("logged %d cache.legacy.kept lines, want 1: %v", n, rec.Messages())
	}
}

// A value of the wrong type stops the start without quoting it: json's own
// text names a number from the file, which the refusal's log line must not.
func TestInspect_refusesAWrongTypeWithoutQuotingIt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, stateFile), []byte(`{"processed_episodes":{"k":1e999}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Inspect(t.Context(), dir)
	fe, ok := errors.AsType[*FileError](err)
	if !ok || fe.Name != stateFile || !errors.Is(err, errWrongType) {
		t.Fatalf("Inspect() = %v, want a refusal of %s matching errWrongType", err, stateFile)
	}
	if _, ok := errors.AsType[*json.UnmarshalTypeError](err); !ok {
		t.Errorf("Inspect() = %v, want json's error behind the refusal", err)
	}
	if strings.Contains(err.Error(), "1e999") || !strings.Contains(err.Error(), "at byte ") {
		t.Errorf("the refusal %q quotes the file's value or gives no byte offset", err)
	}
}

// A decode failure json gives no offset for is told by its reason alone.
func TestJSONFaultWithoutAnOffset(t *testing.T) {
	t.Parallel()
	cause := errors.New("a cause json did not place")
	err := jsonFault(errWrongType, cause)
	if got, want := err.Error(), errWrongType.Error(); got != want {
		t.Errorf("jsonFault(...).Error() = %q, want %q", got, want)
	}
	if !errors.Is(err, errWrongType) || !errors.Is(err, cause) {
		t.Errorf("jsonFault(...) = %v, want it to match the reason and the cause", err)
	}
}

func legacyBesideSplit(t *testing.T) string {
	t.Helper()
	dir := savedWithAProfile(t)
	legacyWrite(t, dir, cacheData{LanguageProfiles: map[string]map[string]string{"1": {"jpn": "STALE"}}})
	return dir
}

// keptLegacy loads snap and checks cache.json is still there and the start
// said why, as reason. Callers must not be parallel: it swaps the default
// logger.
func keptLegacy(t *testing.T, c *Cache, snap *Snapshot, dir, reason string) {
	t.Helper()
	rec := capture.Default(t)
	c.Load(snap)
	if _, err := os.Lstat(filepath.Join(dir, legacyCacheFile)); err != nil {
		t.Errorf("cache.json went: %v", err)
	}
	if n := rec.CountExact("cache.legacy.kept"); n != 1 {
		t.Fatalf("logged %d cache.legacy.kept lines, want 1: %v", n, rec.Messages())
	}
	if got, _ := rec.AttrValueExact("cache.legacy.kept", "reason"); got != reason {
		t.Errorf("cache.legacy.kept reason = %q, want %q", got, reason)
	}
}

// A reseal the start owed and could not write leaves the old tokens.json, which
// no reopen may vouch for: cache.json stays. Not parallel: it stubs a seam.
func TestLoad_keepsTheLegacyFileWhenAnOwedWriteFails(t *testing.T) {
	s, stored := previousKeyToken(t)
	dir := legacyBesideSplit(t)
	writeTokens(t, dir, map[string]string{"2": stored})
	stubSeam(t, &writeInRoot, func(ctx context.Context, root *os.Root, name string, data []byte, opts ...filesafe.WriteOption) (filesafe.Result, error) {
		if name == tokensFile {
			return filesafe.Result{}, syscall.ENOSPC
		}
		return filesafe.WriteFileInRoot(ctx, root, name, data, opts...)
	})
	snap, err := Inspect(t.Context(), dir)
	if err != nil {
		t.Fatalf("Inspect() = %v", err)
	}
	c := New()
	c.SetSealer(s)
	keptLegacy(t, c, snap, dir, "tokens.json is not known to be on disk")
}

// A split file replaced after the start read it is not the file the start
// accepted: cache.json stays. Not parallel: it swaps the default logger.
func TestLoad_keepsTheLegacyFileBesideAReplacedSplitFile(t *testing.T) {
	dir := legacyBesideSplit(t)
	snap, err := Inspect(t.Context(), dir)
	if err != nil {
		t.Fatalf("Inspect() = %v", err)
	}
	restored := filepath.Join(dir, "restored.json")
	if err := os.WriteFile(restored, []byte(accepted[stateFile]), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(restored, filepath.Join(dir, stateFile)); err != nil {
		t.Fatal(err)
	}
	keptLegacy(t, newSealed(), snap, dir, "state.json changed since the start read it")
}

// With the folder's sync unconfirmed, cache.json stays. Not parallel: it stubs
// a seam.
func TestLoad_keepsTheLegacyFileWhileTheFolderSyncIsUnconfirmed(t *testing.T) {
	dir := legacyBesideSplit(t)
	stubSeam(t, &syncDirInRoot, func(*os.Root, string, ...filesafe.SyncDirOption) (filesafe.SyncDirResult, error) {
		return filesafe.SyncDirResult{}, nil
	})
	snap, err := Inspect(t.Context(), dir)
	if err != nil {
		t.Fatalf("Inspect() = %v", err)
	}
	keptLegacy(t, newSealed(), snap, dir, "cannot sync the cache folder")
}

// A split file the start cannot sync is not known to be on disk: cache.json
// stays. Not parallel: it stubs a seam.
func TestLoad_keepsTheLegacyFileWhenASplitFileCannotSync(t *testing.T) {
	dir := legacyBesideSplit(t)
	snap, err := Inspect(t.Context(), dir)
	if err != nil {
		t.Fatalf("Inspect() = %v", err)
	}
	stubSeam(t, &openRegular, func(root *os.Root, name string) (*os.File, os.FileInfo, error) {
		f, info, err := filesafe.OpenRegularInRootNoFollow(root, name)
		if err == nil && name == stateFile {
			_ = f.Close() // a closed descriptor's Sync fails
		}
		return f, info, err
	})
	keptLegacy(t, newSealed(), snap, dir, "cannot sync state.json")
}

// A removal whose folder sync is unconfirmed still says so on both completion
// lines. Not parallel: it stubs a seam and swaps the default logger.
func TestLoad_reportsAnUnsyncedLegacyRemoval(t *testing.T) {
	for _, tc := range []struct {
		setup func(t *testing.T) string
		line  capture.Message
	}{
		{line: "cache migrated to split layout", setup: func(t *testing.T) string {
			t.Helper()
			dir := t.TempDir()
			legacyWrite(t, dir, cacheData{LanguageProfiles: map[string]map[string]string{"1": {"jpn": "eng"}}})
			return dir
		}},
		{line: "cache: removed stale legacy cache.json (split layout is authoritative)", setup: legacyBesideSplit},
	} {
		t.Run(string(tc.line), func(t *testing.T) {
			dir := tc.setup(t)
			calls := 0
			stubSeam(t, &syncDirInRoot, func(root *os.Root, name string, opts ...filesafe.SyncDirOption) (filesafe.SyncDirResult, error) {
				calls++
				if calls > 1 {
					return filesafe.SyncDirResult{}, syscall.EIO
				}
				return filesafe.SyncDirInRoot(root, name, opts...)
			})
			rec := capture.Default(t)
			if err := loadDir(t, newSealed(), dir); err != nil {
				t.Fatalf("Load() = %v", err)
			}
			if _, err := os.Lstat(filepath.Join(dir, legacyCacheFile)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("cache.json is still there (lstat: %v)", err)
			}
			if got, _ := rec.AttrValueExact(tc.line, "removal_synced"); got != "false" {
				t.Errorf("%s removal_synced = %q, want false: %v", tc.line, got, rec.Messages())
			}
		})
	}
}
