// Package cache persists dedup keys, per-user language profiles and intents,
// the record of what the app applied, and shared-user tokens.
//
// State is split across three files by retention class, so one corrupt file
// never costs another class's state:
//
//	profiles.json  language_profiles, intents  irreplaceable learned state
//	tokens.json    user_tokens                 re-fetchable sealed secrets
//	state.json     processed_episodes, applied disposable operational state
//
// Field names, types and JSON tags are a contract across deploys: fields are
// additive, and renaming or retyping one is a migration. A legacy cache.json
// (the union schema, see cacheData) is migrated on first load with per-section
// precedence split-file > legacy > fresh, so a partly failed migration never
// loses a section either source still holds.
package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/sealed/v2"
	"github.com/cplieger/plex-language-sync/internal/streams"
)

// maxCacheSize caps each cache file at 50 MB. A file at this size is almost
// certainly corrupted or deliberately bloated; the loader warns and leaves
// that section in its reset state rather than truncating the read. Save
// enforces the same cap on the write side (WithMaxBytes), so the app can
// never persist a file its own next boot would refuse to load.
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

// Load reads the cache from the split-layout files in dir, migrating a
// legacy cache.json when present. Missing files are a fresh start for
// their section; a corrupt or oversized file resets ONLY its own section
// (the others load normally). The returned error joins every per-section
// failure — a non-nil return means at least one section started fresh,
// not that the whole cache did.
func (c *Cache) Load(dir string) error {
	migrate, reseal, err := c.loadLocked(dir)

	legacyPath := filepath.Join(dir, legacyCacheFile)
	switch {
	case migrate:
		// Eagerly write the split files so the migration completes in one
		// load; remove the legacy file only once all three exist on disk.
		if saveErr := c.Save(dir); saveErr != nil {
			slog.Warn("cache: migration save failed; legacy cache.json retained, will retry on next save",
				"dir", dir, "error", saveErr)
			return err
		}
		if rmErr := os.Remove(legacyPath); rmErr != nil {
			slog.Warn("cache: could not remove legacy cache.json after migration",
				"path", legacyPath, "error", rmErr)
		} else {
			slog.Info("cache migrated to split layout",
				"dir", dir, "files", []string{profilesFile, tokensFile, stateFile})
		}
	case err == nil && fileExists(legacyPath) && fileExists(filepath.Join(dir, profilesFile)) &&
		fileExists(filepath.Join(dir, tokensFile)) && fileExists(filepath.Join(dir, stateFile)):
		// Split layout is complete and authoritative; the legacy file is a
		// stale leftover (e.g. an interrupted earlier migration cleanup).
		if rmErr := os.Remove(legacyPath); rmErr != nil {
			slog.Warn("cache: could not remove stale legacy cache.json",
				"path", legacyPath, "error", rmErr)
		} else {
			slog.Info("cache: removed stale legacy cache.json (split layout is authoritative)",
				"path", legacyPath)
		}
	}
	// A migration's save above already sealed every token again.
	if reseal && !migrate {
		if saveErr := c.Save(dir); saveErr != nil {
			slog.Warn("cache.tokens.reseal_failed", "error", saveErr)
		}
	}
	return err
}

// loadLocked resets in-memory state and loads it back from disk under the
// lock: legacy baseline first (when present), then each split file
// overlaying its own section, then the tokens opened. Returns whether an
// eager migration save is owed (legacy decoded, split layout incomplete),
// whether a token sealed under the previous key must be sealed again, and
// the joined per-section error.
func (c *Cache) loadLocked(dir string) (migrate, reseal bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data = freshData()

	var errs []error

	// Legacy baseline: sections whose split file is missing inherit from it.
	legacyFound, legacyOK := false, false
	var legacy cacheData
	if found, lerr := loadJSONFile(dir, legacyCacheFile, &legacy); found {
		legacyFound = true
		if lerr != nil {
			slog.Warn("cache: legacy cache.json unreadable or corrupt; not used as migration baseline",
				"dir", dir, "error", lerr)
			errs = append(errs, lerr)
		} else {
			legacyOK = true
			c.applyLegacyLocked(&legacy)
		}
	} else if lerr != nil {
		errs = append(errs, lerr)
	}

	// Split files overlay the baseline per section.
	splitPresent := 0
	splitPresent += c.overlayProfilesLocked(dir, &errs)
	splitPresent += c.overlayTokensLocked(dir, &errs)
	splitPresent += c.overlayStateLocked(dir, &errs)
	reseal = c.openTokensLocked()

	if !legacyFound && splitPresent == 0 && len(errs) == 0 {
		slog.Info("cache files not found, starting fresh", "dir", dir)
		return false, false, nil
	}

	slog.Debug("cache loaded",
		"dir", dir,
		"processed_episodes", len(c.data.ProcessedEpisodes),
		"language_profiles", len(c.data.LanguageProfiles),
		"applied", appliedCount(c.data.Applied),
		"user_tokens", len(c.data.UserTokens))
	return legacyOK && splitPresent < 3, reseal, errors.Join(errs...)
}

// applyLegacyLocked seeds in-memory state from a decoded legacy union
// file, normalizing nil maps. Caller holds c.mu.
func (c *Cache) applyLegacyLocked(legacy *cacheData) {
	if legacy.ProcessedEpisodes != nil {
		c.data.ProcessedEpisodes = legacy.ProcessedEpisodes
	}
	if legacy.LanguageProfiles != nil {
		c.data.LanguageProfiles = legacy.LanguageProfiles
	}
	if legacy.Intents != nil {
		c.data.Intents = legacy.Intents
	}
	if legacy.UserTokens != nil {
		c.data.UserTokens = legacy.UserTokens
	}
}

// overlayProfilesLocked loads profiles.json over the baseline. Returns 1
// when the file exists (regardless of decode success) so the caller can
// count split-layout presence. Caller holds c.mu.
func (c *Cache) overlayProfilesLocked(dir string, errs *[]error) int {
	var pd profilesData
	found, err := loadJSONFile(dir, profilesFile, &pd)
	if !found {
		if err != nil {
			*errs = append(*errs, err)
		}
		return 0
	}
	if err != nil {
		slog.Warn("cache: profiles file unreadable or corrupt; learned profiles reset until re-learned from playback",
			"file", profilesFile, "error", err)
		*errs = append(*errs, err)
		return 1
	}
	c.data.LanguageProfiles = pd.LanguageProfiles
	if c.data.LanguageProfiles == nil {
		c.data.LanguageProfiles = make(map[string]map[string]string)
	}
	c.data.Intents = pd.Intents
	if c.data.Intents == nil {
		c.data.Intents = make(map[string]map[string]streams.Intent)
	}
	return 1
}

// overlayTokensLocked loads tokens.json over the baseline, its values still
// sealed. Caller holds c.mu.
func (c *Cache) overlayTokensLocked(dir string, errs *[]error) int {
	var td tokensData
	found, err := loadJSONFile(dir, tokensFile, &td)
	if !found {
		if err != nil {
			*errs = append(*errs, err)
		}
		return 0
	}
	if err != nil {
		slog.Warn("cache: tokens file unreadable or corrupt; cached tokens reset until refreshed from plex.tv",
			"file", tokensFile, "error", err)
		*errs = append(*errs, err)
		return 1
	}
	c.data.UserTokens = td.UserTokens
	if c.data.UserTokens == nil {
		c.data.UserTokens = make(map[string]string)
	}
	return 1
}

// overlayStateLocked loads state.json over the baseline. Caller holds c.mu.
func (c *Cache) overlayStateLocked(dir string, errs *[]error) int {
	var sd stateData
	found, err := loadJSONFile(dir, stateFile, &sd)
	if !found {
		if err != nil {
			*errs = append(*errs, err)
		}
		return 0
	}
	if err != nil {
		slog.Warn("cache: state file unreadable or corrupt; dedup keys, applied records and scheduler marker reset",
			"file", stateFile, "error", err)
		*errs = append(*errs, err)
		return 1
	}
	c.data.ProcessedEpisodes = sd.ProcessedEpisodes
	if c.data.ProcessedEpisodes == nil {
		c.data.ProcessedEpisodes = make(map[string]int64)
	}
	c.data.Applied = sd.Applied
	if c.data.Applied == nil {
		c.data.Applied = make(map[string]map[string]streams.Applied)
	}
	return 1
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

// HoldsSealedTokens reports whether dir's tokens.json holds a token sealed by
// this release, one not in the old format, so a missing key file is an outage
// rather than a first start. A file that is missing or does not load holds
// none, since Load would start its section fresh.
func HoldsSealedTokens(dir string) bool {
	var td tokensData
	if found, err := loadJSONFile(dir, tokensFile, &td); !found || err != nil {
		return false
	}
	for _, val := range td.UserTokens {
		if !strings.HasPrefix(val, oldFormatPrefix) {
			return true
		}
	}
	return false
}

// loadJSONFile reads and unmarshals the cache file name in dir: (false, nil)
// when it or dir does not exist, (false, err) when dir cannot be opened,
// (true, err) when the file is a link, not a regular file, another user's, or
// cannot be read or decoded, and (true, nil) on success. CheckDir already
// stopped the start for a wrong file and warned of its reach; this check holds
// for a file replaced since.
// An oversize file is an error, never cut short. Unmarshal fills fields up to
// its error, so the caller commits the zero-value target only on success.
func loadJSONFile(dir, name string, into any) (found bool, err error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return false, notFoundOr(name, filesafe.ReduceOSError(err))
	}
	defer root.Close()
	f, _, err := filesafe.OpenRegularInRootNoFollow(root, name)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist), notFoundOr(name, err)
	}
	defer f.Close()
	if _, err := checkDataFile(f); err != nil {
		return true, fmt.Errorf("%s: %w", name, err)
	}
	raw, err := filesafe.ReadBoundedFile(context.Background(), f, maxCacheSize)
	if err != nil {
		return true, fmt.Errorf("%s: %w", name, err)
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return true, fmt.Errorf("%s: %w", name, err)
	}
	return true, nil
}

// notFoundOr is nil for a missing file and err named by the file otherwise.
func notFoundOr(name string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("%s: %w", name, err)
}

// fileExists reports whether path is a regular file, not following a link.
func fileExists(path string) bool {
	fi, err := os.Lstat(path)
	return err == nil && fi.Mode().IsRegular()
}

// Save replaces each of the three split-layout files in dir, an existing
// folder, atomically and as cacheFileMode makes it. All three are encoded
// first under one lock, so they are one snapshot and an
// encode failure (such as sealing a token with no key) writes nothing; the
// writes then run lock-free, so MarkProcessed never waits on an fsync. A
// write failure is per file and the errors are joined. Each write is capped
// at maxCacheSize (filesafe.ErrFileTooLarge), so the app never persists a
// file its next boot's bounded read would reject.
func (c *Cache) Save(dir string) error {
	profiles, tokens, state, err := c.encodeAllForSave()
	if err != nil {
		return err
	}

	files := []struct {
		name string
		data []byte
	}{
		// Most precious first: a mid-save crash favors the irreplaceable
		// sections having landed.
		{profilesFile, profiles},
		{tokensFile, tokens},
		{stateFile, state},
	}
	var errs []error
	for _, f := range files {
		path := filepath.Join(dir, f.name)
		res, werr := filesafe.WriteFile(context.Background(), path, f.data,
			cacheFileMode, filesafe.WithMaxBytes(maxCacheSize))
		if werr != nil {
			// A non-nil error is unambiguously a real failure: the data did
			// not reach its final path. Keep writing the other sections.
			errs = append(errs, fmt.Errorf("%s: %w", f.name, werr))
			continue
		}
		if !res.Durable {
			// The cache is reconstructible: a non-durable result means the
			// file reached disk but the parent-dir fsync was unconfirmed, so
			// durability across an immediate crash is not guaranteed. Warn
			// rather than fail.
			slog.Warn("cache file written but parent-dir fsync unconfirmed; not guaranteed durable across an immediate crash",
				"path", path)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	slog.Debug("cache saved", "dir", dir,
		"profiles_bytes", len(profiles), "tokens_bytes", len(tokens), "state_bytes", len(state))
	return nil
}

// probeWritable, checkDataDir and checkDataFile are the seams tests stub to
// reach outcomes a real folder or file cannot be made to produce, such as
// another user's folder or file.
var (
	probeWritable = filesafe.ProbeWritable
	checkDataDir  = filesafe.CheckDataDir
	checkDataFile = filesafe.CheckDataFile
)

// cacheFileMode asks 0600 for each cache file and keeps the access entries
// the folder passes on, since who may read the folder is the operator's call.
var cacheFileMode = filesafe.WithDataMode(0o600)

// CheckDir refuses dir unless it is a folder of the app's own user, each cache
// file in it is a regular file of that user and not a link, and a file made
// as Save makes one can be created, written and synced there. A wrong file
// stops the start rather than its section starting fresh, because the next
// save would replace data the operator may only have restored under another
// owner. A failed close or unlink of the probe file only warns, and so does
// who else can reach the folder or a file.
func CheckDir(ctx context.Context, dir string) error {
	reach, err := checkDataDir(dir)
	if err != nil {
		return err
	}
	warnReach("folder", "", reach)
	if err = checkCacheFiles(dir); err != nil {
		return err
	}
	res, err := probeWritable(ctx, dir, cacheFileMode)
	if err != nil {
		return err
	}
	if !res.Writable() {
		return res.Err
	}
	if !res.OK() {
		slog.Warn("cache: directory accepts writes but the writability probe's cleanup failed",
			"dir", res.Dir, "stage", res.Phase.String(), "leaked", res.Leaked, "error", res.Err)
	}
	warnReach("data", "", res.Reach)
	return nil
}

// checkCacheFiles refuses a cache file in dir that is a link, not a regular
// file or another user's, naming it, and warns of each one others can reach.
func checkCacheFiles(dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return filesafe.ReduceOSError(err)
	}
	defer root.Close()
	for _, name := range []string{legacyCacheFile, profilesFile, tokensFile, stateFile} {
		f, _, err := filesafe.OpenRegularInRootNoFollow(root, name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		reach, err := checkDataFile(f)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		warnReach("data", name, reach)
	}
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
