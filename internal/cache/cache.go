// Package cache persists dedup keys, per-user language profiles and intents,
// and the record of what the app applied, split by retention class so an
// operator restores or deletes one file alone:
//
//	profiles.json  language_profiles, intents  irreplaceable learned state
//	state.json     processed_episodes, applied disposable operational state
//
// Field names, types and JSON tags are a contract across deploys: fields are
// additive, and renaming or retyping one is a migration. A legacy cache.json
// (the union schema, cacheData) is migrated at the start, split file before
// legacy before empty. Every cache file present at the start must load
// (Inspect), or the start stops: no save replaces bytes the app did not read.
package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"sync"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/plex-language-sync/internal/streams"
)

// maxCacheSize caps each cache file at 50 MB. Inspect refuses a larger file
// rather than cut its read short, and Save enforces the same cap on the write
// side (WithMaxBytes), so the app never persists a file its next start would
// refuse.
const maxCacheSize = 50 << 20 // 50 MB

// Split-layout file names. The names are part of the on-disk schema.
const (
	profilesFile = "profiles.json"
	stateFile    = "state.json"
	// legacyCacheFile is the pre-split union file, read only for migration.
	legacyCacheFile = "cache.json"
)

// cacheData is the in-memory state shape. It doubles as the decode target for
// the legacy pre-split cache.json union schema; a legacy key with no field
// here (last_scheduler_run) is ignored on decode.
type cacheData struct {
	// ProcessedEpisodes tracks recently processed episode keys to avoid
	// re-processing the same episode on rapid successive events.
	// Keys carry a subsystem prefix from keys.go: "timeline:{itemID}"
	// (library scans) and "scheduler:{ratingKey}" (deep-analysis runs). A
	// file from an older build also holds "streams:" keys, which nothing
	// reads and the 24h prune drops. Persisted in state.json.
	ProcessedEpisodes map[string]int64 `json:"processed_episodes"`
	// LanguageProfiles maps userID → audioLang → subtitleLang.
	// Empty subtitle string means "no subtitles" for that audio language.
	// Persisted in profiles.json.
	LanguageProfiles map[string]map[string]string `json:"language_profiles"`
	// Intents maps userID → showRatingKey → the user's last observed
	// track selection for that show (see streams.Intent). Persisted in
	// profiles.json; absent from the legacy union schema (pre-intent
	// versions), so legacy migration leaves it empty.
	Intents map[string]map[string]streams.Intent `json:"intents,omitempty"`
	// Applied maps userID → episode ratingKey → what the app last left on
	// that episode for that user. Persisted in state.json; absent from the
	// legacy union schema, so legacy migration leaves it empty.
	Applied map[string]map[string]streams.Applied `json:"applied,omitempty"`
}

// profilesData is the profiles.json schema (irreplaceable learned state).
type profilesData struct {
	LanguageProfiles map[string]map[string]string         `json:"language_profiles"`
	Intents          map[string]map[string]streams.Intent `json:"intents,omitempty"`
}

// stateData is the state.json schema (disposable operational state).
type stateData struct {
	ProcessedEpisodes map[string]int64                      `json:"processed_episodes"`
	Applied           map[string]map[string]streams.Applied `json:"applied,omitempty"`
}

// Cache is the concurrent-safe persistent cache. The zero value is usable;
// prefer New for explicit initialization of the backing maps.
type Cache struct {
	data cacheData
	mu   sync.Mutex
}

// New returns a Cache with its maps pre-initialized. The zero value also
// works (maps are lazily created by the mutation methods) — New is the
// preferred construction point for application code because it documents
// intent.
func New() *Cache {
	return &Cache{data: freshData()}
}

// freshData returns an empty cacheData with every map initialized.
func freshData() cacheData {
	return cacheData{
		ProcessedEpisodes: make(map[string]int64),
		LanguageProfiles:  make(map[string]map[string]string),
		Intents:           make(map[string]map[string]streams.Intent),
		Applied:           make(map[string]map[string]streams.Applied),
	}
}

// Load applies the sections snap accepted and closes snap: a split file wins,
// a split file that is absent takes the accepted legacy cache.json's section,
// and any other section starts empty. It then writes, through snap's folder,
// each split file that is absent beside an accepted legacy file. An accepted
// file is not rewritten, so the fields a newer release wrote in it stay until
// the next save. A failed write warns: its target was absent, so no byte the
// start did not read is lost.
func (c *Cache) Load(snap *Snapshot) {
	defer snap.close()
	removeStoredTokens(snap.root)
	owed := c.apply(snap)
	durable := map[string]bool{}
	if len(owed) > 0 {
		var err error
		if durable, err = c.saveFiles(snap.root, owed); err != nil {
			slog.Warn("cache: migration save failed; legacy cache.json retained, will retry on next save", "error", err)
		}
	}
	if snap.legacy != nil {
		retireLegacy(snap, durable, len(owed) > 0)
	}
}

// removeStoredTokens deletes tokens.json, where earlier releases kept the
// shared users' Plex tokens, so no unused credential stays on disk.
func removeStoredTokens(root *os.Root) {
	if err := filesafe.RemoveFileInRoot(root, "tokens.json"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("cannot remove tokens.json, which the app no longer uses", "error", filesafe.ReduceOSError(err))
	}
}

func (c *Cache) apply(snap *Snapshot) (owed []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data = freshData()
	if l := snap.legacy; l != nil {
		c.data.ProcessedEpisodes = orEmpty(l.ProcessedEpisodes)
		c.data.LanguageProfiles = orEmpty(l.LanguageProfiles)
		c.data.Intents = orEmpty(l.Intents)
	}
	if p := snap.profiles; p != nil {
		c.data.LanguageProfiles = orEmpty(p.LanguageProfiles)
		c.data.Intents = orEmpty(p.Intents)
	}
	if s := snap.state; s != nil {
		c.data.ProcessedEpisodes = orEmpty(s.ProcessedEpisodes)
		c.data.Applied = orEmpty(s.Applied)
	}

	if snap.legacy != nil {
		for _, name := range splitNames {
			if !snap.present(name) {
				owed = append(owed, name)
			}
		}
	}
	if len(snap.ids) == 0 {
		slog.Info("cache files not found, starting fresh")
	}
	slog.Debug("cache loaded",
		"processed_episodes", len(c.data.ProcessedEpisodes),
		"language_profiles", len(c.data.LanguageProfiles),
		"applied", appliedCount(c.data.Applied))
	return owed
}

// orEmpty returns m, or an empty map where m is nil, so a section a file
// stored as null still takes writes.
func orEmpty[M ~map[K]V, K comparable, V any](m M) M {
	if m == nil {
		return make(M)
	}
	return m
}

// retireLegacy removes the legacy cache.json once the split set it fed is on
// disk for good: each split file written durably by this start, or accepted
// by the inspection, unchanged since and synced now. On any doubt the file
// stays, one WARN says why, and the next start tries again.
func retireLegacy(snap *Snapshot, durable map[string]bool, migrated bool) {
	if reason := confirmSplit(snap, durable); reason != "" {
		slog.Warn("cache.legacy.kept", "reason", reason)
		return
	}
	info, err := snap.root.Lstat(legacyCacheFile)
	if err != nil || !snap.ids[legacyCacheFile].Matches(info) {
		slog.Warn("cache.legacy.kept", "reason", "cache.json changed since the start read it")
		return
	}
	if err := filesafe.RemoveFileInRoot(snap.root, legacyCacheFile); err != nil {
		slog.Warn("cache.legacy.kept", "reason", "cannot remove cache.json", "error", filesafe.ReduceOSError(err))
		return
	}
	// A removal a crash undoes is retired again at the next start.
	synced := syncFolder(snap.root)
	if migrated {
		slog.Info("cache migrated to split layout", "files", splitNames, "removal_synced", synced)
	} else {
		slog.Info("cache: removed stale legacy cache.json (split layout is authoritative)", "removal_synced", synced)
	}
}

// confirmSplit returns why the split set is not yet known durable, or "".
// durable holds every file the start owed: a write that failed or whose
// folder sync is unconfirmed is never confirmed by reading the old file.
func confirmSplit(snap *Snapshot, durable map[string]bool) string {
	for _, name := range splitNames {
		reason := ""
		if ok, owed := durable[name]; !owed {
			reason = confirmAccepted(snap, name)
		} else if !ok {
			reason = name + " is not known to be on disk"
		}
		if reason != "" {
			return reason
		}
	}
	if !syncFolder(snap.root) {
		return "cannot sync the cache folder"
	}
	return ""
}

// confirmAccepted returns why name, a file the start accepted and did not
// write (beside a legacy file every absent split file is owed), is not known
// to be on disk, or "": it reopens it, checks it is the file the inspection
// read and syncs it, with no re-encode.
func confirmAccepted(snap *Snapshot, name string) string {
	f, info, err := openRegular(snap.root, name)
	if err != nil {
		return "cannot reopen " + name
	}
	defer f.Close()
	if !snap.ids[name].Matches(info) {
		return name + " changed since the start read it"
	}
	if f.Sync() != nil {
		return "cannot sync " + name
	}
	return ""
}

func syncFolder(root *os.Root) bool {
	res, err := syncDirInRoot(root, ".")
	return err == nil && res.Durable
}

// splitNames are the split-layout files, most precious first: a save cut
// short favors the irreplaceable sections having landed.
var splitNames = []string{profilesFile, stateFile}

// Save replaces each of the split-layout files in dir, an existing folder,
// atomically and as cacheFileMode makes it (saveFiles).
func (c *Cache) Save(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return filesafe.ReduceOSError(err)
	}
	defer root.Close()
	_, err = c.saveFiles(root, splitNames)
	return err
}

// saveFiles encodes every section under one lock, so the files are one
// snapshot and an encode failure writes nothing, then writes names in root
// lock-free, so MarkProcessed never waits on an fsync. A write failure is per
// file and the errors are joined. Each write is capped at maxCacheSize
// (filesafe.ErrFileTooLarge). It reports, for each of names, whether the file
// was written and filesafe confirmed the folder's sync.
func (c *Cache) saveFiles(root *os.Root, names []string) (durable map[string]bool, err error) {
	durable = make(map[string]bool, len(names))
	for _, name := range names {
		durable[name] = false
	}
	profiles, state, err := c.encodeAllForSave()
	if err != nil {
		return durable, err
	}
	payload := map[string][]byte{profilesFile: profiles, stateFile: state}
	var errs []error
	for _, name := range names {
		res, werr := writeInRoot(context.Background(), root, name, payload[name],
			cacheFileMode, filesafe.WithMaxBytes(maxCacheSize))
		durable[name] = werr == nil && res.Durable
		if werr != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, werr))
			continue
		}
		if !res.Durable {
			slog.Warn("cache file written but parent-dir fsync unconfirmed; not guaranteed durable across an immediate crash",
				"file", name)
		}
	}
	if len(errs) > 0 {
		return durable, errors.Join(errs...)
	}
	slog.Debug("cache saved", "files", names,
		"profiles_bytes", len(profiles), "state_bytes", len(state))
	return durable, nil
}

// These are the seams tests stub to reach outcomes a real folder or file
// cannot be made to produce, such as another user's file, a replacement
// mid-open, a read error or an unconfirmed folder sync.
var (
	probeWritable = filesafe.ProbeWritable
	checkDataDir  = filesafe.CheckDataDir
	checkDataFile = filesafe.CheckDataFile
	openRegular   = filesafe.OpenRegularInRootNoFollow
	readBounded   = filesafe.ReadBoundedFile
	writeInRoot   = filesafe.WriteFileInRoot
	syncDirInRoot = filesafe.SyncDirInRoot
)

// cacheFileMode asks 0600 for each cache file and keeps the access entries
// the folder passes on, since who may read the folder is the operator's call.
var cacheFileMode = filesafe.WithDataMode(0o600)

// CheckDir refuses dir unless it is a folder of the app's own user in which a
// file made as Save makes one can be created, written and synced. A failed
// close or unlink of the probe file only warns, and so does who else can reach
// the folder or the probe file. Inspect checks the cache files.
func CheckDir(ctx context.Context, dir string) error {
	reach, err := checkDataDir(dir)
	if err != nil {
		return err
	}
	warnReach("folder", "", reach)
	res, err := probeWritable(ctx, dir, cacheFileMode)
	if err != nil {
		return err
	}
	if !res.Writable() {
		return res.Err
	}
	if !res.OK() {
		slog.Warn("cache: directory accepts writes but the writability probe's cleanup failed",
			"stage", res.Phase.String(), "leaked", res.Leaked, "error", filesafe.ReduceOSError(res.Err))
	}
	warnReach("data", "", res.Reach)
	return nil
}

// warnReach logs reach, filesafe's answer for the cache folder or a file in
// it (pathKind), with the facts of health's data_reach_wide condition, since
// the app has no condition surface; nil means only the owner can reach it.
// file names a cache file the app read, and is empty for the folder and the
// start's probe file.
func warnReach(pathKind, file string, reach *filesafe.Reach) {
	if reach == nil {
		return
	}
	attrs := []any{
		"code", "data_reach_wide", "id", "data_dir:" + pathKind,
		"path_kind", pathKind, "grant", grantOf(*reach), "reach", reach.String(),
	}
	if file != "" {
		attrs = append(attrs, "file", file)
	}
	slog.Warn("cache.path.reach_wide", attrs...)
}

// grantOf is data_reach_wide's grant for r: unproven, or the widest class r
// names. Mode-bit classes appear only where no access list was decoded, so
// the two families never mix.
func grantOf(r filesafe.Reach) string {
	p := r.Principals
	switch {
	case r.Kind == filesafe.ReachUnproven:
		return "unproven"
	case p&filesafe.PrincipalEveryone != 0:
		return "acl_everyone"
	case p&(filesafe.PrincipalNamedGroup|filesafe.PrincipalOwningGroup) != 0:
		return "acl_group"
	case p&filesafe.PrincipalNamedUser != 0:
		return "acl_user"
	case p&filesafe.PrincipalOtherBits != 0:
		return "other"
	case p&filesafe.PrincipalGroupBits != 0:
		return "group"
	default:
		return "unproven"
	}
}

// encodeAllForSave prunes stale entries and marshals the split-layout
// payloads under a single lock acquisition so they form one consistent
// snapshot. Any encode error aborts the whole save — no file is written
// from a partially encoded snapshot.
func (c *Cache) encodeAllForSave() (profiles, state []byte, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneOldEntriesLocked()
	evictOldestApplied(c.data.Applied, maxAppliedEntries)

	if profiles, err = json.MarshalIndent(&profilesData{
		LanguageProfiles: c.data.LanguageProfiles,
		Intents:          c.data.Intents,
	}, "", "  "); err != nil {
		return nil, nil, fmt.Errorf("marshal %s: %w", profilesFile, err)
	}
	if state, err = json.MarshalIndent(&stateData{
		ProcessedEpisodes: c.data.ProcessedEpisodes,
		Applied:           c.data.Applied,
	}, "", "  "); err != nil {
		return nil, nil, fmt.Errorf("marshal %s: %w", stateFile, err)
	}
	return profiles, state, nil
}
