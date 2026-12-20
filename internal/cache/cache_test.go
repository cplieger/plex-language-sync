package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/sealed/v2"
	"github.com/cplieger/go/slogx/capture"
	"github.com/cplieger/plex-language-sync/internal/streams"
	"github.com/cplieger/plex-language-sync/internal/testsupport/cachecontract"
	"pgregory.net/rapid"
)

// splitFiles lists the three split-layout file names, used by tests that
// assert per-file properties.
var splitFiles = []string{profilesFile, tokensFile, stateFile}

// --- Load: fresh dir / missing files ---

func TestCacheLoadFreshDirIsNil(t *testing.T) {
	t.Parallel()
	var c Cache
	// Empty temp dir — Load returns nil and initializes the maps.
	if err := c.Load(t.TempDir()); err != nil {
		t.Errorf("Load() on fresh dir = %v, want nil", err)
	}
	if c.data.ProcessedEpisodes == nil {
		t.Error("ProcessedEpisodes should be initialized even on a fresh dir")
	}
	if c.data.LanguageProfiles == nil {
		t.Error("LanguageProfiles should be initialized even on a fresh dir")
	}
	if c.data.UserTokens == nil {
		t.Error("UserTokens should be initialized even on a fresh dir")
	}
}

// --- Save / Load round-trip + on-disk guarantees ---

func TestCacheSaveLoadRoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	orig := newSealed()
	orig.data.ProcessedEpisodes = map[string]int64{
		"play:1:100": time.Now().Unix(),
	}
	orig.data.LanguageProfiles = map[string]map[string]string{
		"1": {"jpn": "eng", "eng": ""},
	}
	orig.data.UserTokens = map[string]string{"2": "t2"}

	if err := orig.Save(dir); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	for _, name := range splitFiles {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("Save() did not write %s: %v", name, err)
		}
	}
	loaded := newSealed()
	if err := loaded.Load(dir); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if loaded.data.LanguageProfiles["1"]["jpn"] != "eng" {
		t.Errorf("LanguageProfiles[1][jpn] = %q, want eng",
			loaded.data.LanguageProfiles["1"]["jpn"])
	}
	// An empty subtitle string ("no subtitles" for that audio language) must
	// survive the disk round-trip rather than being dropped on save or load.
	if got, ok := loaded.data.LanguageProfiles["1"]["eng"]; !ok || got != "" {
		t.Errorf("LanguageProfiles[1][eng] = %q (present=%v), want empty string present", got, ok)
	}
	if loaded.data.UserTokens["2"] != "t2" {
		t.Errorf("UserTokens[2] = %q, want t2", loaded.data.UserTokens["2"])
	}
}

// TestCacheLoadIgnoresRetiredMarkerKey pins the read-forward contract for
// files written by earlier versions: state.json (and the legacy cache.json)
// used to carry a last_scheduler_run key, and a file still holding it must
// load its live sections cleanly. Fails if the load path ever opts into
// strict decoding (DisallowUnknownFields).
func TestCacheLoadIgnoresRetiredMarkerKey(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	state := `{"processed_episodes":{"timeline:9":1700000000},"last_scheduler_run":1700000000}`
	if err := os.WriteFile(filepath.Join(dir, stateFile), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}

	c := newSealed()
	if err := c.Load(dir); err != nil {
		t.Errorf("Load() with a retired key in state.json = %v, want nil", err)
	}
	if len(c.data.ProcessedEpisodes) != 1 {
		t.Errorf("ProcessedEpisodes = %v, want the seeded entry loaded beside the retired key", c.data.ProcessedEpisodes)
	}
}

// TestLoadStateWithoutApplied pins that a state.json written before the
// applied section loads every dedup key and starts with no applied records.
func TestLoadStateWithoutApplied(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile(filepath.Join("testdata", "v2-state.json"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, stateFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	c := newSealed()
	if err := c.Load(dir); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	want := map[string]int64{
		"scheduler:1001":               1700000300,
		"streams:alice:1002:9001:9002": 1700000200,
		"streams:bob:1003:9011:0":      1700000250,
		"timeline:2001":                1700000100,
	}
	if !maps.Equal(c.data.ProcessedEpisodes, want) {
		t.Errorf("ProcessedEpisodes = %v, want %v", c.data.ProcessedEpisodes, want)
	}
	if c.data.Applied == nil || len(c.data.Applied) != 0 {
		t.Errorf("Applied = %v, want an empty non-nil map", c.data.Applied)
	}
	if _, ok := c.AppliedFor("alice", "1002"); ok {
		t.Error("AppliedFor on a file with no applied section = ok=true, want false")
	}
}

func TestCacheSaveLeavesNoTempFileOnSuccess(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newSealed()

	if err := c.Save(dir); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(splitFiles) {
		t.Errorf("directory contains %d entries, want %d (the split files only); found %v",
			len(entries), len(splitFiles), entries)
	}
	for _, e := range entries {
		switch e.Name() {
		case profilesFile, tokensFile, stateFile:
		default:
			t.Errorf("unexpected file %q left behind by Save", e.Name())
		}
	}
}

func TestCacheSaveEnforces0600Permissions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newSealed()
	c.data.UserTokens = map[string]string{"7": "secret-token"}

	if err := c.Save(dir); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	for _, name := range splitFiles {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		// Every cache file is user-only (tokens live in one of them and the
		// uniform mode keeps the contract simple). Reject group/other bits.
		if got := info.Mode().Perm() & 0o077; got != 0 {
			t.Errorf("%s perm = %v (group/other bits set), want 0600",
				name, info.Mode().Perm())
		}
	}
}

func TestCacheSaveRejectsBadDir(t *testing.T) {
	t.Parallel()
	// Parent is a regular file, so the write fails with ENOTDIR even as root.
	f := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}
	c := newSealed()
	if err := c.Save(filepath.Join(f, "subdir")); err == nil {
		t.Fatal("Save() under a file should return error, got nil")
	}
}

// The cache folder is the operator's mount: neither the start check nor a save
// creates a missing one.
func TestMissingFolderIsRefusedAndNotCreated(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "config")
	for name, run := range map[string]func() error{
		"CheckDir": func() error { return CheckDir(t.Context(), dir) },
		"Save":     func() error { return newSealed().Save(dir) },
	} {
		if err := run(); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s(%q) = %v, want an error matching fs.ErrNotExist", name, dir, err)
		}
		if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s(%q) left the folder behind (lstat: %v)", name, dir, err)
		}
	}
}

func TestCheckDir_rejectsDirUnderFile(t *testing.T) {
	t.Parallel()
	f := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}
	dir := filepath.Join(f, "config")
	if err := CheckDir(t.Context(), dir); err == nil {
		t.Errorf("CheckDir(%q) = nil, want an error for a directory under a regular file", dir)
	}
}

func TestCheckDir_rejectsASymlinkedFolder(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	link := filepath.Join(base, "config")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if err := CheckDir(t.Context(), link); !errors.Is(err, filesafe.ErrSymlinkTarget) {
		t.Errorf("CheckDir(a symlink) = %v, want an error matching filesafe.ErrSymlinkTarget", err)
	}
}

func TestCheckDir_rejectsAFileAtThePath(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckDir(t.Context(), path); !errors.Is(err, filesafe.ErrNotDirectory) {
		t.Errorf("CheckDir(a file) = %v, want an error matching filesafe.ErrNotDirectory", err)
	}
}

// stubSeam replaces one of the filesafe seams with fn; callers must not be
// parallel.
func stubSeam[F any](t *testing.T, seam *F, fn F) {
	t.Helper()
	prev := *seam
	*seam = fn
	t.Cleanup(func() { *seam = prev })
}

func TestCheckDir_refusesAnotherUsersFolderBeforeTheProbe(t *testing.T) {
	stubSeam(t, &checkDataDir, func(string) (*filesafe.Reach, error) {
		return nil, fmt.Errorf("check: %w", filesafe.ErrNotOwned)
	})
	probed := false
	stubSeam(t, &probeWritable, func(context.Context, string, ...filesafe.WriteOption) (filesafe.ProbeResult, error) {
		probed = true
		return filesafe.ProbeResult{}, nil
	})
	if err := CheckDir(t.Context(), t.TempDir()); !errors.Is(err, filesafe.ErrNotOwned) {
		t.Errorf("CheckDir(another user's folder) = %v, want an error matching filesafe.ErrNotOwned", err)
	}
	if probed {
		t.Error("CheckDir probed a folder another user owns")
	}
}

func savedWithAProfile(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	orig := newSealed()
	orig.data.LanguageProfiles = map[string]map[string]string{"1": {"jpn": "eng"}}
	orig.data.ProcessedEpisodes = map[string]int64{"ep": time.Now().Unix()}
	if err := orig.Save(dir); err != nil {
		t.Fatalf("Save() = %v", err)
	}
	return dir
}

func checkProfilesFile(answer func() (*filesafe.Reach, error)) func(*os.File) (*filesafe.Reach, error) {
	return func(f *os.File) (*filesafe.Reach, error) {
		if _, err := filesafe.CheckDataFile(f); err != nil {
			return nil, err
		}
		if filepath.Base(f.Name()) == profilesFile {
			return answer()
		}
		return nil, nil
	}
}

func TestFileExistsCountsOnlyARegularFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	regular := filepath.Join(dir, "regular.json")
	if err := os.WriteFile(regular, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink("regular.json", link); err != nil {
		t.Skipf("symlink: %v", err)
	}
	for path, want := range map[string]bool{regular: true, link: false, dir: false, filepath.Join(dir, "missing.json"): false} {
		if got := fileExists(path); got != want {
			t.Errorf("fileExists(%s) = %v, want %v", filepath.Base(path), got, want)
		}
	}
}

func TestCacheLoadRefusesALinkedFile(t *testing.T) {
	t.Parallel()
	dir := savedWithAProfile(t)
	if err := os.Rename(filepath.Join(dir, profilesFile), filepath.Join(dir, "elsewhere.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("elsewhere.json", filepath.Join(dir, profilesFile)); err != nil {
		t.Skipf("symlink: %v", err)
	}
	c := newSealed()
	if err := c.Load(dir); !errors.Is(err, filesafe.ErrSymlinkTarget) || !strings.Contains(err.Error(), profilesFile) {
		t.Errorf("Load() with a linked %s = %v, want its name and filesafe.ErrSymlinkTarget", profilesFile, err)
	}
	if len(c.data.LanguageProfiles) != 0 {
		t.Errorf("Load() read the profiles through the link: %v", c.data.LanguageProfiles)
	}
	if _, ok := c.data.ProcessedEpisodes["ep"]; !ok {
		t.Errorf("Load() lost state.json beside the refused file: %v", c.data.ProcessedEpisodes)
	}
}

// A wrong cache file stops the start and is left as it is, so the next save
// cannot replace data an operator restored under another owner.
func TestCheckDir_refusesACacheFileAnotherUserOwnsAndKeepsIt(t *testing.T) {
	dir := savedWithAProfile(t)
	before, err := os.ReadFile(filepath.Join(dir, profilesFile))
	if err != nil {
		t.Fatal(err)
	}
	stubSeam(t, &checkDataFile, checkProfilesFile(func() (*filesafe.Reach, error) {
		return nil, filesafe.ErrNotOwned
	}))
	probed := false
	stubSeam(t, &probeWritable, func(context.Context, string, ...filesafe.WriteOption) (filesafe.ProbeResult, error) {
		probed = true
		return filesafe.ProbeResult{}, nil
	})
	if err := CheckDir(t.Context(), dir); !errors.Is(err, filesafe.ErrNotOwned) || !strings.Contains(err.Error(), profilesFile) {
		t.Errorf("CheckDir with another user's %s = %v, want its name and filesafe.ErrNotOwned", profilesFile, err)
	}
	if probed {
		t.Error("CheckDir went on to the probe past a refused cache file")
	}
	if after, err := os.ReadFile(filepath.Join(dir, profilesFile)); err != nil || !bytes.Equal(after, before) {
		t.Errorf("the refused %s changed: %v", profilesFile, err)
	}
}

func TestCheckDir_refusesEachWrongCacheFile(t *testing.T) {
	for _, name := range []string{legacyCacheFile, profilesFile, tokensFile, stateFile} {
		t.Run(name+" another user's", func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			stubSeam(t, &checkDataFile, func(f *os.File) (*filesafe.Reach, error) {
				if filepath.Base(f.Name()) == name {
					return nil, filesafe.ErrNotOwned
				}
				return nil, nil
			})
			if err := CheckDir(t.Context(), dir); !errors.Is(err, filesafe.ErrNotOwned) || !strings.Contains(err.Error(), name) {
				t.Errorf("CheckDir with another user's %s = %v, want its name and filesafe.ErrNotOwned", name, err)
			}
		})
		t.Run(name+" a directory", func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := CheckDir(t.Context(), dir); !errors.Is(err, filesafe.ErrNotRegular) || !strings.Contains(err.Error(), name) {
				t.Errorf("CheckDir with a directory at %s = %v, want its name and filesafe.ErrNotRegular", name, err)
			}
		})
	}
}

func TestReachableTokensWarnOnceAcrossTheStart(t *testing.T) {
	dir := savedWithAProfile(t)
	wide := filesafe.Reach{Kind: filesafe.ReachFile, Principals: filesafe.PrincipalOtherBits}
	stubSeam(t, &checkDataFile, func(f *os.File) (*filesafe.Reach, error) {
		if filepath.Base(f.Name()) == tokensFile {
			return &wide, nil
		}
		return nil, nil
	})
	stubSeam(t, &checkDataDir, func(string) (*filesafe.Reach, error) { return nil, nil })
	stubProbe(t, filesafe.ProbeResult{Dir: dir})
	rec := capture.Default(t)
	if err := CheckDir(t.Context(), dir); err != nil {
		t.Fatalf("CheckDir = %v", err)
	}
	_ = HoldsSealedTokens(dir)
	if err := newSealed().Load(dir); err != nil {
		t.Fatalf("Load = %v", err)
	}
	if n := rec.CountExact(reachWide); n != 1 {
		t.Errorf("the start logged %d %s lines for a reachable %s, want 1: %v", n, reachWide, tokensFile, rec.Messages())
	}
}

func TestCacheLoadRefusesAFileAnotherUserOwns(t *testing.T) {
	dir := savedWithAProfile(t)
	stubSeam(t, &checkDataFile, checkProfilesFile(func() (*filesafe.Reach, error) {
		return nil, filesafe.ErrNotOwned
	}))
	c := newSealed()
	if err := c.Load(dir); !errors.Is(err, filesafe.ErrNotOwned) || !strings.Contains(err.Error(), profilesFile) {
		t.Errorf("Load() with another user's %s = %v, want its name and filesafe.ErrNotOwned", profilesFile, err)
	}
	if len(c.data.LanguageProfiles) != 0 {
		t.Errorf("Load() read another user's profiles: %v", c.data.LanguageProfiles)
	}
}

func TestCheckDir_refusesALinkedCacheFile(t *testing.T) {
	t.Parallel()
	dir := savedWithAProfile(t)
	if err := os.Rename(filepath.Join(dir, stateFile), filepath.Join(dir, "elsewhere.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("elsewhere.json", filepath.Join(dir, stateFile)); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if err := CheckDir(t.Context(), dir); !errors.Is(err, filesafe.ErrSymlinkTarget) || !strings.Contains(err.Error(), stateFile) {
		t.Errorf("CheckDir with a linked %s = %v, want its name and filesafe.ErrSymlinkTarget", stateFile, err)
	}
}

func TestCheckDir_warnsOfAReachableCacheFile(t *testing.T) {
	dir := savedWithAProfile(t)
	wide := filesafe.Reach{Kind: filesafe.ReachFile, Principals: filesafe.PrincipalOtherBits}
	stubSeam(t, &checkDataFile, checkProfilesFile(func() (*filesafe.Reach, error) { return &wide, nil }))
	stubProbe(t, filesafe.ProbeResult{Dir: dir})
	stubSeam(t, &checkDataDir, func(string) (*filesafe.Reach, error) { return nil, nil })
	rec := capture.Default(t)
	if err := CheckDir(t.Context(), dir); err != nil {
		t.Fatalf("CheckDir with a reachable %s = %v, want nil", profilesFile, err)
	}
	var lines []map[string]string
	for _, r := range rec.Records() {
		if r.Message != reachWide {
			continue
		}
		attrs := map[string]string{"level": r.Level.String()}
		r.Attrs(func(a slog.Attr) bool {
			attrs[a.Key] = a.Value.String()
			return true
		})
		lines = append(lines, attrs)
	}
	if len(lines) != 1 {
		t.Fatalf("Load() logged %d %s lines, want 1: %v", len(lines), reachWide, rec.Messages())
	}
	for key, want := range map[string]string{
		"level": "WARN", "code": "data_reach_wide", "id": "data_dir:data", "path_kind": "data",
		"grant": "other", "reach": wide.String(), "file": profilesFile,
	} {
		if got := lines[0][key]; got != want {
			t.Errorf("%s %s = %q, want %q", reachWide, key, got, want)
		}
	}
}

func TestCheckDir_rejectsReadOnlyDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	probe := filepath.Join(dir, ".writability-probe")
	if f, err := os.OpenFile(probe, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600); err == nil {
		_ = f.Close()
		_ = os.Remove(probe)
		t.Skip("this process writes through a 0o500 directory, so a read-only volume cannot be provoked")
	}
	if err := CheckDir(t.Context(), dir); err == nil {
		t.Errorf("CheckDir(%q) on a 0500 directory = nil, want an error", dir)
	}
}

// stubProbe replaces probeWritable with one returning res; callers must not
// be parallel.
func stubProbe(t *testing.T, res filesafe.ProbeResult) {
	t.Helper()
	prev := probeWritable
	probeWritable = func(context.Context, string, ...filesafe.WriteOption) (filesafe.ProbeResult, error) {
		return res, nil
	}
	t.Cleanup(func() { probeWritable = prev })
}

func TestCheckDir_teardownFailurePassesWithWarn(t *testing.T) {
	dir := t.TempDir()
	stubProbe(t, filesafe.ProbeResult{
		Dir: dir, Name: ".probe", Phase: filesafe.ProbePhaseRemove,
		Err: fs.ErrPermission, Leaked: true,
	})
	var err error
	out := captureSlog(t, func() { err = CheckDir(t.Context(), dir) })
	if err != nil {
		t.Errorf("CheckDir with only the probe's unlink failing = %v, want nil", err)
	}
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "stage=\"remove probe file\"") {
		t.Errorf("CheckDir with only the probe's unlink failing logged %q, want a WARN naming the remove stage", out)
	}
}

func TestCheckDir_aFailedWriteIsTheError(t *testing.T) {
	dir := t.TempDir()
	cause := fmt.Errorf("write probe file: %w", syscall.ENOSPC)
	stubProbe(t, filesafe.ProbeResult{Dir: dir, Phase: filesafe.ProbePhaseWrite, Err: cause})
	if err := CheckDir(t.Context(), dir); !errors.Is(err, syscall.ENOSPC) || err.Error() != cause.Error() {
		t.Errorf("CheckDir with a full filesystem = %v, want the probe's own error %v", err, cause)
	}
}

const reachWide = "cache.path.reach_wide"

// A file others can reach, or whose reach cannot be shown, is the operator's
// call: the start goes on with one warning carrying data_reach_wide's facts
// and no part of the path.
func TestCheckDir_warnsOfAReachAndGoesOn(t *testing.T) {
	for _, tc := range []struct {
		reach filesafe.Reach
		grant string
	}{
		{filesafe.Reach{Kind: filesafe.ReachFile, Principals: filesafe.PrincipalOwningGroup | filesafe.PrincipalEveryone}, "acl_everyone"},
		{filesafe.Reach{Kind: filesafe.ReachUnproven, Principals: filesafe.PrincipalGroupBits}, "unproven"},
	} {
		t.Run(tc.grant, func(t *testing.T) {
			const marker = "cachefoldermarker"
			dir := filepath.Join(t.TempDir(), marker)
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			stubProbe(t, filesafe.ProbeResult{Dir: dir, Reach: &tc.reach})
			rec := capture.Default(t)
			if err := CheckDir(t.Context(), dir); err != nil {
				t.Fatalf("CheckDir with a wide reach = %v, want nil", err)
			}
			var data []map[string]string
			for _, r := range rec.Records() {
				if strings.Contains(r.Message, marker) {
					t.Errorf("a line's message %q carries the folder's name", r.Message)
				}
				attrs := map[string]string{}
				r.Attrs(func(a slog.Attr) bool {
					attrs[a.Key] = a.Value.String()
					if strings.Contains(a.Key+"="+a.Value.String(), marker) {
						t.Errorf("%s %s = %q carries the folder's name", r.Message, a.Key, a.Value)
					}
					return true
				})
				if r.Message == reachWide && attrs["id"] == "data_dir:data" {
					if r.Level != slog.LevelWarn {
						t.Errorf("%s logged at %v, want WARN", reachWide, r.Level)
					}
					data = append(data, attrs)
				}
			}
			if len(data) != 1 {
				t.Fatalf("CheckDir logged %d %s lines for the data file, want 1: %v", len(data), reachWide, rec.Messages())
			}
			for key, want := range map[string]string{
				"code": "data_reach_wide", "path_kind": "data", "grant": tc.grant, "reach": tc.reach.String(),
			} {
				if got := data[0][key]; got != want {
					t.Errorf("%s %s = %q, want %q", reachWide, key, got, want)
				}
			}
		})
	}
}

// grantOf answers only values health's data_reach_wide code lists, widest
// class first.
func TestGrantOf(t *testing.T) {
	t.Parallel()
	code := health.DataReachWide()
	if code.Name != "data_reach_wide" {
		t.Fatalf("health.DataReachWide().Name = %q, want the code warnReach logs", code.Name)
	}
	var values []string
	for _, f := range code.Facts {
		if f.Name == "grant" {
			values = f.Values
		}
	}
	for _, tc := range []struct {
		name string
		r    filesafe.Reach
		want string
	}{
		{"unproven whatever it observed", filesafe.Reach{Kind: filesafe.ReachUnproven, Principals: filesafe.PrincipalEveryone}, "unproven"},
		{"everyone over a named user", filesafe.Reach{Kind: filesafe.ReachDir, Principals: filesafe.PrincipalNamedUser | filesafe.PrincipalEveryone}, "acl_everyone"},
		{"a named group over a named user", filesafe.Reach{Kind: filesafe.ReachDir, Principals: filesafe.PrincipalNamedUser | filesafe.PrincipalNamedGroup}, "acl_group"},
		{"the owning group", filesafe.Reach{Kind: filesafe.ReachFile, Principals: filesafe.PrincipalOwningGroup}, "acl_group"},
		{"a named user", filesafe.Reach{Kind: filesafe.ReachFile, Principals: filesafe.PrincipalNamedUser}, "acl_user"},
		{"other bits over group bits", filesafe.Reach{Kind: filesafe.ReachFile, Principals: filesafe.PrincipalGroupBits | filesafe.PrincipalOtherBits}, "other"},
		{"group bits", filesafe.Reach{Kind: filesafe.ReachDir, Principals: filesafe.PrincipalGroupBits}, "group"},
		{"no class named", filesafe.Reach{Kind: filesafe.ReachDir}, "unproven"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := grantOf(tc.r); got != tc.want {
				t.Errorf("grantOf(%v) = %q, want %q", tc.r, got, tc.want)
			}
			if !slices.Contains(values, tc.want) {
				t.Errorf("grant %q is not one of data_reach_wide's values %v", tc.want, values)
			}
		})
	}
}

// TestCacheSaveRejectsOverCapSection pins the write-side mirror of the
// loader's maxCacheSize bound: a section whose encoded payload exceeds the
// cap fails Save loudly (filesafe.ErrFileTooLarge through the per-file
// joined error) and leaves the previously saved file intact, instead of
// persisting a file the next boot's bounded read would refuse — silently
// resetting learned profiles.
func TestCacheSaveRejectsOverCapSection(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	orig := newSealed()
	orig.data.LanguageProfiles = map[string]map[string]string{"1": {"jpn": "eng"}}
	if err := orig.Save(dir); err != nil {
		t.Fatalf("seed Save() error = %v", err)
	}

	over := newSealed()
	// One value larger than the cap pushes the encoded profiles.json over
	// maxCacheSize; tokens.json and state.json stay small and still write.
	over.data.LanguageProfiles = map[string]map[string]string{
		"1": {"jpn": strings.Repeat("a", maxCacheSize+1)},
	}
	err := over.Save(dir)
	if err == nil {
		t.Fatal("Save() with an over-cap section = nil, want error")
	}
	if !errors.Is(err, filesafe.ErrFileTooLarge) {
		t.Errorf("Save() error = %v, want errors.Is(..., filesafe.ErrFileTooLarge)", err)
	}
	if !strings.Contains(err.Error(), profilesFile) {
		t.Errorf("Save() error = %q, want it to name %s", err.Error(), profilesFile)
	}

	// The previous profiles.json is untouched: filesafe rejects over-cap
	// content before the temp file ever replaces the target.
	loaded := newSealed()
	if err := loaded.Load(dir); err != nil {
		t.Fatalf("Load() after failed Save error = %v", err)
	}
	if got := loaded.data.LanguageProfiles["1"]["jpn"]; got != "eng" {
		t.Errorf("LanguageProfiles[1][jpn] after failed Save = %q, want eng (previous file intact)", got)
	}
}

// --- Per-section corruption isolation (the split layout's purpose) ---

// TestCacheLoadCorruptSectionIsolation pins the reason the cache is split
// across three files: corrupting ONE file resets ONLY its own section while
// the other two load intact, and Load surfaces the failure as a non-nil
// error. A regression that couples the sections again (one decode error
// resetting everything) fails the intact-section assertions.
func TestCacheLoadCorruptSectionIsolation(t *testing.T) {
	t.Parallel()
	seed := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		orig := newSealed()
		orig.data.ProcessedEpisodes = map[string]int64{"streams:1:100:1:2": time.Now().Unix()}
		orig.data.LanguageProfiles = map[string]map[string]string{"1": {"jpn": "eng"}}
		orig.data.UserTokens = map[string]string{"2": "t2"}
		if err := orig.Save(dir); err != nil {
			t.Fatalf("seed Save() error = %v", err)
		}
		return dir
	}

	cases := []struct {
		name    string
		corrupt string
		payload string
	}{
		{"corrupt profiles resets only profiles", profilesFile, "{not json"},
		{"corrupt tokens resets only tokens", tokensFile, "{not json"},
		{"empty state resets only state", stateFile, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := seed(t)
			if err := os.WriteFile(filepath.Join(dir, tc.corrupt), []byte(tc.payload), 0o600); err != nil {
				t.Fatal(err)
			}

			loaded := newSealed()
			if err := loaded.Load(dir); err == nil {
				t.Error("Load() with a corrupt section = nil, want the section's error surfaced")
			}

			gotProfiles := loaded.data.LanguageProfiles["1"]["jpn"] == "eng"
			gotTokens := loaded.data.UserTokens["2"] == "t2"
			gotState := len(loaded.data.ProcessedEpisodes) == 1

			if want := tc.corrupt != profilesFile; gotProfiles != want {
				t.Errorf("profiles survived = %v, want %v", gotProfiles, want)
			}
			if want := tc.corrupt != tokensFile; gotTokens != want {
				t.Errorf("tokens survived = %v, want %v", gotTokens, want)
			}
			if want := tc.corrupt != stateFile; gotState != want {
				t.Errorf("state survived = %v, want %v", gotState, want)
			}
		})
	}
}

// --- Legacy cache.json migration ---

// legacyWrite writes a pre-split union cache.json into dir.
func legacyWrite(t *testing.T, dir string, d cacheData) {
	t.Helper()
	raw, err := json.MarshalIndent(&d, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, legacyCacheFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestCacheLoadMigratesLegacyCacheJSON pins the migration contract: a
// pre-split cache.json seeds every section, the three split files are
// written eagerly during Load, the legacy file is removed, and a second
// Load from the migrated layout yields the same state.
func TestCacheLoadMigratesLegacyCacheJSON(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	legacyWrite(t, dir, cacheData{
		ProcessedEpisodes: map[string]int64{"timeline:9": time.Now().Unix()},
		LanguageProfiles:  map[string]map[string]string{"1": {"jpn": "eng"}},
		UserTokens:        map[string]string{"2": "plain-tok"},
	})

	c := newSealed()
	if err := c.Load(dir); err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if c.data.LanguageProfiles["1"]["jpn"] != "eng" || len(c.data.ProcessedEpisodes) != 1 {
		t.Errorf("migrated state incomplete: %+v", c.data)
	}
	// A legacy plaintext token opens under no key, so it is dropped and
	// fetched again from plex.tv.
	if tok, ok := c.data.UserTokens["2"]; ok {
		t.Errorf("legacy plaintext token loaded as %q, want it dropped", tok)
	}
	for _, name := range splitFiles {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("migration did not write %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, legacyCacheFile)); !os.IsNotExist(err) {
		t.Errorf("legacy cache.json still present after migration (stat err = %v)", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, tokensFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "plain-tok") {
		t.Errorf("migrated tokens.json = %s, want the plaintext token gone", raw)
	}

	// Idempotence: a second Load from the migrated layout sees the same state.
	again := newSealed()
	if err := again.Load(dir); err != nil {
		t.Fatalf("second Load() error = %v", err)
	}
	if again.data.LanguageProfiles["1"]["jpn"] != "eng" || len(again.data.UserTokens) != 0 {
		t.Errorf("post-migration reload state = %+v, want the migrated values", again.data)
	}
}

// TestCacheLoadSplitWinsOverStaleLegacy pins per-section precedence: when
// the split layout is complete, a lingering legacy cache.json (leftover
// from an interrupted migration cleanup) is ignored for every section and
// removed.
func TestCacheLoadSplitWinsOverStaleLegacy(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	split := newSealed()
	split.data.LanguageProfiles = map[string]map[string]string{"1": {"jpn": "eng"}}
	split.data.UserTokens = map[string]string{"2": "new-tok"}
	if err := split.Save(dir); err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	legacyWrite(t, dir, cacheData{
		LanguageProfiles: map[string]map[string]string{"1": {"jpn": "STALE"}},
		UserTokens:       map[string]string{"2": "STALE"},
	})

	loaded := newSealed()
	if err := loaded.Load(dir); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if loaded.data.LanguageProfiles["1"]["jpn"] != "eng" {
		t.Errorf("profiles = %q, want the split file's value to win over stale legacy",
			loaded.data.LanguageProfiles["1"]["jpn"])
	}
	if loaded.data.UserTokens["2"] != "new-tok" {
		t.Errorf("tokens = %q, want the split file's value to win over stale legacy",
			loaded.data.UserTokens["2"])
	}
	if _, err := os.Stat(filepath.Join(dir, legacyCacheFile)); !os.IsNotExist(err) {
		t.Errorf("stale legacy cache.json not removed (stat err = %v)", err)
	}
}

// TestCacheLoadLegacyFillsMissingSection pins the half-migrated recovery
// path: a section whose split file exists loads from it, while sections
// with no split file yet inherit the legacy values; Load then completes
// the migration.
func TestCacheLoadLegacyFillsMissingSection(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	legacyWrite(t, dir, cacheData{
		LanguageProfiles:  map[string]map[string]string{"1": {"jpn": "LEGACY"}},
		ProcessedEpisodes: map[string]int64{"timeline:9": time.Now().Unix()},
	})
	pd, err := json.Marshal(&profilesData{
		LanguageProfiles: map[string]map[string]string{"1": {"jpn": "SPLIT"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, profilesFile), pd, 0o600); err != nil {
		t.Fatal(err)
	}

	loaded := newSealed()
	if err := loaded.Load(dir); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if loaded.data.LanguageProfiles["1"]["jpn"] != "SPLIT" {
		t.Errorf("profiles = %q, want the existing split file to win", loaded.data.LanguageProfiles["1"]["jpn"])
	}
	if len(loaded.data.ProcessedEpisodes) != 1 {
		t.Errorf("state = %v, want the legacy value for the missing section", loaded.data.ProcessedEpisodes)
	}
	if _, err := os.Stat(filepath.Join(dir, legacyCacheFile)); !os.IsNotExist(err) {
		t.Errorf("legacy cache.json not removed after completing migration (stat err = %v)", err)
	}
}

// TestCacheLoadMigrationSaveFailureKeepsLegacy pins the migration failure
// path: when the eager migration save cannot write (read-only dir), the
// legacy file is retained as the durable source and the in-memory state is
// still fully loaded.
func TestCacheLoadMigrationSaveFailureKeepsLegacy(t *testing.T) {
	dir := t.TempDir()
	legacyWrite(t, dir, cacheData{
		LanguageProfiles: map[string]map[string]string{"1": {"jpn": "eng"}},
	})
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	// The unwritable directory IS the mechanism under test, so probe that
	// property directly rather than inferring it from the uid. Anything holding
	// CAP_DAC_OVERRIDE writes straight through a 0o500 directory, and then the
	// migration save SUCCEEDS and every assertion below inverts. os.Geteuid()==0
	// is only a proxy for that, wrong in both directions (a non-root process can
	// hold the capability; a root process on a read-only mount cannot write
	// anyway). CI runs unprivileged, so the probe passes there and the property
	// is gated; it skips in the root container this repo is developed in.
	probe := filepath.Join(dir, ".writability-probe")
	if f, err := os.OpenFile(probe, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600); err == nil {
		_ = f.Close()
		_ = os.Remove(probe)
		t.Skip("this process writes through a 0o500 directory, so the migration-save failure this pins cannot be provoked")
	}

	c := newSealed()
	out := captureSlog(t, func() {
		if err := c.Load(dir); err != nil {
			t.Fatalf("Load() error = %v", err)
		}
	})

	if c.data.LanguageProfiles["1"]["jpn"] != "eng" {
		t.Errorf("profiles = %v, want legacy value loaded despite failed migration save", c.data.LanguageProfiles)
	}
	if !strings.Contains(out, "migration save failed") {
		t.Errorf("Load logged %q, want a 'migration save failed' warning", out)
	}
	if _, err := os.Stat(filepath.Join(dir, legacyCacheFile)); err != nil {
		t.Errorf("legacy cache.json must be retained when migration cannot write: %v", err)
	}
	for _, name := range splitFiles {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("split file %s unexpectedly present in read-only dir (stat err = %v)", name, err)
		}
	}
}

// TestCacheLoadMigrationAnnouncesCompletion pins the migration's operator
// signal: the on-disk layout changes once in a deploy's life, and a successful
// change says so at INFO. Every failure on that path warns instead, so an
// operator who finds neither line knows the migration never ran at all.
func TestCacheLoadMigrationAnnouncesCompletion(t *testing.T) {
	dir := t.TempDir()
	legacyWrite(t, dir, cacheData{
		LanguageProfiles: map[string]map[string]string{"1": {"jpn": "eng"}},
	})

	c := newSealed()
	out := captureSlog(t, func() {
		if err := c.Load(dir); err != nil {
			t.Fatalf("Load() error = %v", err)
		}
	})

	if !strings.Contains(out, "cache migrated to split layout") {
		t.Errorf("Load() over a legacy cache.json logged %q, want the migration-complete notice", out)
	}
}

// TestCacheLoadMigratesLegacyIntents pins the intent section of the legacy
// read-forward contract: a union cache.json carrying an intents section seeds
// the ledger, exactly as its profiles and tokens sections do. Intents are
// irreplaceable learned state, so dropping them at the migration would
// silently un-learn every show a user has watched, with nothing in the log to
// say so.
func TestCacheLoadMigratesLegacyIntents(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	legacyWrite(t, dir, cacheData{
		Intents: map[string]map[string]streams.Intent{
			"1": {"42": *streams.NewIntent(streams.Pair{
				Audio:    &streams.Stream{LanguageCode: "jpn"},
				Subtitle: &streams.Stream{LanguageCode: "eng"},
			}, streams.Anchor{}, 1700000000)},
		},
	})

	c := newSealed()
	if err := c.Load(dir); err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	got, ok := c.IntentFor("1", "42")
	if !ok {
		t.Fatal("IntentFor(1, 42) after legacy migration = ok=false, want the legacy ledger entry")
	}
	if got.Audio.LanguageCode != "jpn" {
		t.Errorf("migrated intent audio = %q, want jpn", got.Audio.LanguageCode)
	}
	if got.Subtitle == nil || got.Subtitle.LanguageCode != "eng" {
		t.Errorf("migrated intent subtitle = %+v, want eng", got.Subtitle)
	}
}

// TestCacheLoadLeavesAuthoritativeSplitFilesUntouched pins that Load is a read
// path. When the split layout is already complete, the only thing owed is
// removing the leftover legacy file: re-encoding the three split files would
// put a write — and every failure mode of one — on a boot that had nothing to
// migrate. The files are written here in compact form, which Save never
// produces, so any rewrite is visible in the bytes.
func TestCacheLoadLeavesAuthoritativeSplitFilesUntouched(t *testing.T) {
	dir := t.TempDir()
	written := map[string][]byte{
		profilesFile: mustCompactJSON(t, &profilesData{
			LanguageProfiles: map[string]map[string]string{"1": {"jpn": "eng"}},
		}),
		tokensFile: mustCompactJSON(t, &tokensData{UserTokens: map[string]string{"2": "new-tok"}}),
		stateFile:  mustCompactJSON(t, &stateData{ProcessedEpisodes: map[string]int64{"timeline:9": 2000000000}}),
	}
	for name, raw := range written {
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatalf("setup: write %s: %v", name, err)
		}
	}
	legacyWrite(t, dir, cacheData{
		LanguageProfiles: map[string]map[string]string{"1": {"jpn": "STALE"}},
	})

	loaded := newSealed()
	out := captureSlog(t, func() {
		if err := loaded.Load(dir); err != nil {
			t.Fatalf("Load() error = %v", err)
		}
	})

	for _, name := range splitFiles {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if !bytes.Equal(raw, written[name]) {
			t.Errorf("Load() rewrote %s: on disk %q, want the untouched %q", name, raw, written[name])
		}
	}
	if _, err := os.Stat(filepath.Join(dir, legacyCacheFile)); !os.IsNotExist(err) {
		t.Errorf("stale legacy cache.json not removed (stat err = %v)", err)
	}
	if !strings.Contains(out, "split layout is authoritative") {
		t.Errorf("Load() logged %q, want the stale-leftover removal reported as such and not as a migration", out)
	}
}

// mustCompactJSON marshals v without indentation, so a file written from it
// differs byte-for-byte from anything Save (MarshalIndent) would write.
func mustCompactJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("setup: marshal %T: %v", v, err)
	}
	return raw
}

// --- PBT: JSON round-trip preserves the map lengths ---

func TestCacheDataJSONRoundTrip(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		nEntries := rapid.IntRange(0, 5).Draw(t, "n_entries")
		processed := make(map[string]int64, nEntries)
		for i := range nEntries {
			key := rapid.StringMatching(`[a-z:0-9]{1,20}`).Draw(t, fmt.Sprintf("key_%d", i))
			processed[key] = int64(rapid.IntRange(0, 2000000000).Draw(t, fmt.Sprintf("ts_%d", i)))
		}

		original := cacheData{
			ProcessedEpisodes: processed,
			LanguageProfiles:  make(map[string]map[string]string),
			UserTokens:        make(map[string]string),
		}

		data, err := json.Marshal(&original)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}

		var decoded cacheData
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}

		if len(decoded.ProcessedEpisodes) != len(original.ProcessedEpisodes) {
			t.Errorf("ProcessedEpisodes length: got %d, want %d",
				len(decoded.ProcessedEpisodes), len(original.ProcessedEpisodes))
		}
	})
}

// --- Concurrent stress: the mutex must protect every Cache surface ---

func TestCache_ConcurrentLearnAndRead(t *testing.T) {
	t.Parallel()
	c := newSealed()

	const N = 50
	var wg sync.WaitGroup
	for i := range N {
		userID := strconv.Itoa(i % 5)
		wg.Go(func() {
			c.LearnLanguageProfile(userID, streams.LanguageChoice{Audio: "jpn", Subtitle: "eng"})
		})
		wg.Go(func() {
			_, _ = c.SubtitleLangForAudio(userID, "jpn")
		})
		wg.Go(func() {
			c.MarkProcessed("play:" + userID + ":abc")
			_ = c.WasRecentlyProcessed("play:" + userID + ":abc")
		})
	}
	wg.Wait()

	for i := range 5 {
		lang, ok := c.SubtitleLangForAudio(strconv.Itoa(i), "jpn")
		if !ok || lang != "eng" {
			t.Errorf("user %d: got (%q,%v), want (eng,true)", i, lang, ok)
		}
	}
}

func TestCache_ConcurrentLearnAndSetUserTokens(t *testing.T) {
	t.Parallel()
	c := newSealed()
	c.SetUserTokens(map[string]string{
		"2": "token-2",
		"3": "token-3",
	})

	const N = 30
	var wg sync.WaitGroup
	for range N {
		wg.Go(func() {
			_ = c.UserTokens()
		})
		wg.Go(func() {
			c.LearnLanguageProfile("2", streams.LanguageChoice{Audio: "jpn", Subtitle: "eng"})
		})
	}
	wg.Wait()
}

func TestCacheContract(t *testing.T) {
	t.Parallel()
	cachecontract.Run(t, newSealed())
}

// captureSlog redirects the default slog logger to a buffer for the duration
// of fn and returns everything logged. Tests using it must NOT be parallel
// (they mutate the process-global default logger).
func captureSlog(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	capture.SwapDefault(t, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	fn()
	return buf.String()
}

// --- Save schema contract: empty UserTokens stays JSON null ---

// TestCacheSaveWithSealerAndNoTokensWritesNull pins the schema contract for
// the sealing path: with a Sealer set but no user tokens, Save must NOT
// allocate a token map, so the nil UserTokens map serializes to JSON null
// (not {}) in tokens.json. The package doc declares the persisted JSON schema
// an inviolate read-forward/write-back contract, so asserting the exact
// serialized form is legitimate here.
func TestCacheSaveWithSealerAndNoTokensWritesNull(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Zero-value Cache: every map (including UserTokens) is nil.
	var c Cache
	c.SetSealer(testSealer)

	if err := c.Save(dir); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, tokensFile))
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}

	if got := string(fields["user_tokens"]); got != "null" {
		t.Errorf("Save(sealer set, nil UserTokens): user_tokens = %s, want null "+
			"(allocating an empty map would serialize to {} and break the schema)", got)
	}
}

// TestCacheSaveWithoutKeyWritesNothing pins that a token is never written
// unsealed: with no key, Save fails with sealed.ErrNoKey before any write.
func TestCacheSaveWithoutKeyWritesNothing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := New()
	c.SetUserTokens(map[string]string{"u1": "tok"})

	if err := c.Save(dir); !errors.Is(err, sealed.ErrNoKey) {
		t.Fatalf("Save() with no key = %v, want sealed.ErrNoKey", err)
	}
	// Encoding happens for all three files before any write, so a seal
	// failure must leave NO file behind, not even the secret-free ones.
	for _, name := range splitFiles {
		if _, statErr := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(statErr) {
			t.Errorf("Save() wrote %s despite the seal failure (stat err = %v), want no file", name, statErr)
		}
	}
}

// TestCacheSavePrunesStaleProcessedEntries pins that Save -> encodeAllForSave
// prunes >24h processed-episode entries before persisting, so the on-disk map
// cannot grow unbounded across restarts.
func TestCacheSavePrunesStaleProcessedEntries(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	c := newSealed()
	c.data.ProcessedEpisodes["stale"] = time.Now().Add(-25 * time.Hour).Unix()
	c.data.ProcessedEpisodes["fresh"] = time.Now().Unix()

	if err := c.Save(dir); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	loaded := newSealed()
	if err := loaded.Load(dir); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if _, ok := loaded.data.ProcessedEpisodes["stale"]; ok {
		t.Error("Save persisted a >24h stale processed entry; encodeAllForSave must prune before writing")
	}
	if _, ok := loaded.data.ProcessedEpisodes["fresh"]; !ok {
		t.Error("Save dropped a fresh (<24h) processed entry; only stale entries should be pruned")
	}
}

// TestCacheLoadStatErrorPropagates pins that Load propagates a stat error
// that is NOT os.ErrNotExist rather than swallowing it as a missing-file
// fresh start. A regular file used as a path component makes os.Stat fail
// with ENOTDIR (not ErrNotExist) for every cache file in the dir.
func TestCacheLoadStatErrorPropagates(t *testing.T) {
	t.Parallel()
	f := filepath.Join(t.TempDir(), "afile")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}
	var c Cache
	err := c.Load(filepath.Join(f, "subdir"))
	if err == nil {
		t.Fatal("Load() with a non-ErrNotExist stat error = nil, want the error propagated")
	}
	// Load's contract is that the error JOINS every per-section failure, so
	// the message tells an operator which sections started fresh. Here all
	// four are unreadable; a message naming only some of them would report a
	// partial reset as a total one, or hide a reset section entirely.
	for _, name := range []string{legacyCacheFile, profilesFile, tokensFile, stateFile} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("Load() error = %q, want it to name the unreadable %s", err, name)
		}
	}
	if c.data.ProcessedEpisodes == nil {
		t.Error("Load() left ProcessedEpisodes nil on the stat-error return; maps must be reset first")
	}
}

// TestCacheLoadFreshDirAnnouncesFreshStart pins the first-boot diagnostic: a
// cache dir with no files at all is normal, and Load says so at INFO. It is
// the only line that distinguishes "this deploy has learned nothing yet" from
// "a section was reset", which every other path reports at WARN — an operator
// reading the log must not have to guess which happened.
func TestCacheLoadFreshDirAnnouncesFreshStart(t *testing.T) {
	dir := t.TempDir()
	var c Cache
	out := captureSlog(t, func() {
		if err := c.Load(dir); err != nil {
			t.Fatalf("Load() on a fresh dir = %v, want nil", err)
		}
	})
	if !strings.Contains(out, "cache files not found, starting fresh") {
		t.Errorf("Load() on an empty dir logged %q, want the fresh-start notice", out)
	}
}

// --- Intent ledger persistence (profiles.json) ---

// TestCacheIntentsPersistInProfilesFile pins the intent ledger's on-disk
// home: intents round-trip through Save/Load, live in profiles.json (the
// irreplaceable-state file), preserve the nil-subtitle marker, and reset
// together with profiles when that one file corrupts — without costing
// tokens or state.
func TestCacheIntentsPersistInProfilesFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	orig := newSealed()
	orig.RecordIntent("1", "42", streams.NewIntent(streams.Pair{
		Audio:    &streams.Stream{LanguageCode: "jpn", Codec: "eac3"},
		Subtitle: nil, // "no subtitles" must survive the round-trip
	}, streams.Anchor{RatingKey: "1001", Season: 1, Index: 2, AudioID: 9001}, 1700000000))
	orig.SetUserTokens(map[string]string{"2": "t2"})
	if err := orig.Save(dir); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	// The ledger lands in profiles.json, not the other files.
	raw, err := os.ReadFile(filepath.Join(dir, profilesFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"intents"`) {
		t.Error("profiles.json does not contain the intents section")
	}

	loaded := newSealed()
	if err := loaded.Load(dir); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	intent, ok := loaded.IntentFor("1", "42")
	if !ok {
		t.Fatal("IntentFor after disk round-trip = ok=false, want the recorded intent")
	}
	if intent.Audio.LanguageCode != "jpn" || intent.Audio.Codec != "eac3" {
		t.Errorf("intent audio after round-trip = %+v, want jpn/eac3", intent.Audio)
	}
	if intent.Subtitle != nil {
		t.Errorf("intent subtitle after round-trip = %+v, want nil (no-subtitles marker)", intent.Subtitle)
	}
	if want := (streams.Anchor{RatingKey: "1001", Season: 1, Index: 2, AudioID: 9001}); intent.Anchor != want {
		t.Errorf("intent anchor after round-trip = %+v, want %+v", intent.Anchor, want)
	}
	if intent.ObservedAt != 1700000000 {
		t.Errorf("ObservedAt after round-trip = %d, want 1700000000", intent.ObservedAt)
	}

	// Corrupting profiles.json resets intents (same retention class as
	// profiles) while tokens survive.
	if err := os.WriteFile(filepath.Join(dir, profilesFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	reloaded := newSealed()
	if err := reloaded.Load(dir); err == nil {
		t.Error("Load() with corrupt profiles file = nil, want error surfaced")
	}
	if _, ok := reloaded.IntentFor("1", "42"); ok {
		t.Error("intent survived a corrupt profiles.json; intents must reset with their section")
	}
	if reloaded.data.UserTokens["2"] != "t2" {
		t.Error("tokens lost to a corrupt profiles.json; sections must stay isolated")
	}
}
