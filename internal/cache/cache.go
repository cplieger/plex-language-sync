// Package cache persists dedup keys, per-user language profiles and intents,
// the record of what the app applied, and shared-user tokens, split by
// retention class so an operator restores or deletes one file alone:
//
//	profiles.json  language_profiles, intents  irreplaceable learned state
//	tokens.json    user_tokens                 re-fetchable sealed secrets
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
	"log/slog"
	"os"
	"strings"
	"sync"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/sealed/v2"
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
	tokensFile   = "tokens.json"
	stateFile    = "state.json"
	// legacyCacheFile is the pre-split union file, read only for migration.
	legacyCacheFile = "cache.json"
)

// tokenPurpose binds each sealed user token, so it opens as nothing else.
// Changing it makes every stored token unopenable.
const tokenPurpose sealed.Purpose = "plex-language-sync.user-token" //nolint:gosec // a purpose label, not a credential

// oldFormatPrefix starts a token sealed by releases before sealed, under a key
// derived from PLEX_TOKEN. No key opens one, so Load drops it.
const oldFormatPrefix = "enc:"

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
	// UserTokens maps userID → accessToken for shared users. Persisted in
	// tokens.json, sealed at the disk boundary.
	UserTokens map[string]string `json:"user_tokens"`
}

// profilesData is the profiles.json schema (irreplaceable learned state).
type profilesData struct {
	LanguageProfiles map[string]map[string]string         `json:"language_profiles"`
	Intents          map[string]map[string]streams.Intent `json:"intents,omitempty"`
}

// tokensData is the tokens.json schema (re-fetchable sealed secrets).
type tokensData struct {
	UserTokens map[string]string `json:"user_tokens"`
}

// stateData is the state.json schema (disposable operational state).
type stateData struct {
	ProcessedEpisodes map[string]int64                      `json:"processed_episodes"`
	Applied           map[string]map[string]streams.Applied `json:"applied,omitempty"`
}

// Cache is the concurrent-safe persistent cache. The zero value is usable;
// prefer New for explicit initialization of the backing maps.
type Cache struct {
	data   cacheData
	sealer *sealed.Sealer // seals user tokens at rest; nil holds no key
	mu     sync.Mutex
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
		UserTokens:        make(map[string]string),
	}
}

// SetSealer sets the Sealer that seals user tokens at the disk boundary
// (Save and Load), the key file's own, so a rotated key reaches it. A Cache
// with no Sealer, or one holding no key, opens no stored token, and its Save
// fails while it holds a token, writing nothing.
func (c *Cache) SetSealer(s *sealed.Sealer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sealer = s
}

// Load applies the sections snap accepted and closes snap: a split file wins,
// a split file that is absent takes the accepted legacy cache.json's section,
// and any other section starts empty. It then writes what the start owes,
// through snap's folder: each split file that is absent beside an accepted
// legacy file, and tokens.json when a token opened under the previous key. An
// accepted file nothing owes is not rewritten, so the fields a newer release
// wrote in it stay until the next save. A failed write warns: its target was
// absent or accepted, so no byte the start did not read is lost.
func (c *Cache) Load(snap *Snapshot) {
	defer snap.Close()
	owed, migrate := c.apply(snap)
	durable := map[string]bool{}
	if len(owed) > 0 {
		var err error
		durable, err = c.saveFiles(snap.root, owed)
		switch {
		case err != nil && migrate:
			slog.Warn("cache: migration save failed; legacy cache.json retained, will retry on next save", "error", err)
		case err != nil:
			slog.Warn("cache.tokens.reseal_failed", "error", err)
		}
	}
	if snap.legacy != nil {
		retireLegacy(snap, durable, migrate)
	}
}

func (c *Cache) apply(snap *Snapshot) (owed []string, migrate bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data = freshData()
	if l := snap.legacy; l != nil {
		c.data.ProcessedEpisodes = orEmpty(l.ProcessedEpisodes)
		c.data.LanguageProfiles = orEmpty(l.LanguageProfiles)
		c.data.Intents = orEmpty(l.Intents)
		c.data.UserTokens = orEmpty(l.UserTokens)
	}
	if p := snap.profiles; p != nil {
		c.data.LanguageProfiles = orEmpty(p.LanguageProfiles)
		c.data.Intents = orEmpty(p.Intents)
	}
	if t := snap.tokens; t != nil {
		c.data.UserTokens = orEmpty(t.UserTokens)
	}
	if s := snap.state; s != nil {
		c.data.ProcessedEpisodes = orEmpty(s.ProcessedEpisodes)
		c.data.Applied = orEmpty(s.Applied)
	}
	reseal := c.openTokensLocked()

	if snap.legacy != nil {
		for _, name := range splitNames {
			if !snap.present(name) {
				owed = append(owed, name)
			}
		}
	}
	migrate = len(owed) > 0
	if reseal && snap.present(tokensFile) {
		owed = append(owed, tokensFile)
	}
	if len(snap.ids) == 0 {
		slog.Info("cache files not found, starting fresh")
	}
	slog.Debug("cache loaded",
		"processed_episodes", len(c.data.ProcessedEpisodes),
		"language_profiles", len(c.data.LanguageProfiles),
		"applied", appliedCount(c.data.Applied),
		"user_tokens", len(c.data.UserTokens))
	return owed, migrate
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

// confirmAccepted returns why name, a file the start did not write, is not
// known to be the accepted file on disk, or "": it reopens it, checks it is
// the file the inspection read and syncs it, with no re-encode.
func confirmAccepted(snap *Snapshot, name string) string {
	if !snap.present(name) {
		return name + " is not on disk"
	}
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

// openTokensLocked replaces each stored token with the token it seals. It
// drops a token in the old format, and one that opens under no key the
// Sealer holds, such as legacy cache.json's plaintext, so the next plex.tv
// refresh fetches it again; one Info line counts them, and names no user,
// token or path. It reports whether a token opened under the previous key,
// which Load then seals again under the current one. Caller holds c.mu.
func (c *Cache) openTokensLocked() (reseal bool) {
	var oldFormat, unopenable int
	for uid, val := range c.data.UserTokens {
		if strings.HasPrefix(val, oldFormatPrefix) {
			oldFormat++
			delete(c.data.UserTokens, uid)
			continue
		}
		plain, current, err := c.sealer.OpenAtRest(tokenPurpose, val)
		if err != nil {
			unopenable++
			delete(c.data.UserTokens, uid)
			continue
		}
		c.data.UserTokens[uid] = string(plain)
		reseal = reseal || !current
	}
	if oldFormat+unopenable > 0 {
		slog.Info("cache.tokens.dropped", "old_format", oldFormat, "unopenable", unopenable)
	}
	return reseal
}

// splitNames are the split-layout files, most precious first: a save cut
// short favors the irreplaceable sections having landed.
var splitNames = []string{profilesFile, tokensFile, stateFile}

// Save replaces each of the three split-layout files in dir, an existing
// folder, atomically and as cacheFileMode makes it (saveFiles).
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
// snapshot and an encode failure (such as sealing a token with no key) writes
// nothing, then writes names in root lock-free, so MarkProcessed never waits
// on an fsync. A write failure is per file and the errors are joined. Each
// write is capped at maxCacheSize (filesafe.ErrFileTooLarge). It reports, for
// each of names, whether the file was written and filesafe confirmed the
// folder's sync.
func (c *Cache) saveFiles(root *os.Root, names []string) (durable map[string]bool, err error) {
	durable = make(map[string]bool, len(names))
	for _, name := range names {
		durable[name] = false
	}
	profiles, tokens, state, err := c.encodeAllForSave()
	if err != nil {
		return durable, err
	}
	payload := map[string][]byte{profilesFile: profiles, tokensFile: tokens, stateFile: state}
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
		"profiles_bytes", len(profiles), "tokens_bytes", len(tokens), "state_bytes", len(state))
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

// encodeAllForSave prunes stale entries, seals user tokens for the
// on-disk copy (without mutating in-memory state), and marshals the three
// split-layout payloads under a single lock acquisition so they form one
// consistent snapshot. Any encode error aborts the whole save — no file
// is written from a partially encoded snapshot.
func (c *Cache) encodeAllForSave() (profiles, tokens, state []byte, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneOldEntriesLocked()
	evictOldestApplied(c.data.Applied, maxAppliedEntries)

	// Seal user tokens for the on-disk copy without mutating in-memory
	// state. A nil map stays nil so tokens.json keeps the frozen
	// "user_tokens": null form (schema contract).
	tokensOut := c.data.UserTokens
	if len(c.data.UserTokens) > 0 {
		out := make(map[string]string, len(c.data.UserTokens))
		for uid, plain := range c.data.UserTokens {
			v, sealErr := c.sealer.SealAtRest(tokenPurpose, []byte(plain))
			if sealErr != nil {
				return nil, nil, nil, fmt.Errorf("seal user token: %w", sealErr)
			}
			out[uid] = v
		}
		tokensOut = out
	}

	if profiles, err = json.MarshalIndent(&profilesData{
		LanguageProfiles: c.data.LanguageProfiles,
		Intents:          c.data.Intents,
	}, "", "  "); err != nil {
		return nil, nil, nil, fmt.Errorf("marshal %s: %w", profilesFile, err)
	}
	if tokens, err = json.MarshalIndent(&tokensData{UserTokens: tokensOut}, "", "  "); err != nil {
		return nil, nil, nil, fmt.Errorf("marshal %s: %w", tokensFile, err)
	}
	if state, err = json.MarshalIndent(&stateData{
		ProcessedEpisodes: c.data.ProcessedEpisodes,
		Applied:           c.data.Applied,
	}, "", "  "); err != nil {
		return nil, nil, nil, fmt.Errorf("marshal %s: %w", stateFile, err)
	}
	return profiles, tokens, state, nil
}
