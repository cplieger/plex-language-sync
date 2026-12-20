package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/cplieger/go/sealed/v2"
	"github.com/cplieger/plex-language-sync/internal/cache"
)

// keyFileWait bounds each wait for the key file's lease, which only another
// process on the same file holds, such as the old container during a restart.
// A variable so a test can wait less.
var keyFileWait = 10 * time.Second

// openKeyFileAt is sealed.OpenKeyFile; a test swaps it to see the start wait
// for the lease.
var openKeyFileAt = sealed.OpenKeyFile

// openKeysAndCache opens the key file at path, then reads the cache in
// cacheDir. An existing key holds the key file's lease, so the read sees what
// a stopping container saved last. With no key the handle holds no lease, so
// the read runs before the key is created: sealed tokens in tokens.json then
// mean an outage, not a first start, and no new key is made. ok is false on
// every failure, which is logged unless parent is done (a shutdown, which the
// caller logs); startup then stops.
func openKeysAndCache(parent context.Context, path, cacheDir string) (kf *sealed.KeyFile, snap *cache.Snapshot, ok bool) {
	kf, err := openKeyFile(parent, path)
	if err != nil {
		if parent.Err() == nil {
			slog.Error("keys.open.failed", "error", err, "setting", "KEY_PATH")
		}
		return nil, nil, false
	}
	snap, err = cache.Inspect(parent, cacheDir)
	if err != nil {
		if parent.Err() == nil {
			logCacheRefusal(err)
		}
		closeKeys(kf)
		return nil, nil, false
	}
	if kf.Sealer().KeyIDs().Current != "" {
		return kf, snap, true
	}
	if snap.HoldsSealedTokens() {
		slog.Error("keys.open.missing",
			"fix", "restore the key file at KEY_PATH from the backup of the data volume, or delete tokens.json so the tokens are fetched again")
		snap.Close()
		closeKeys(kf)
		return nil, nil, false
	}
	if err := createKey(parent, kf); err != nil {
		if parent.Err() == nil {
			slog.Error("keys.create.failed", "error", err, "setting", "KEY_PATH")
		}
		snap.Close()
		closeKeys(kf)
		return nil, nil, false
	}
	slog.Info("keys.create.done", "backup", "back up the key file with the data volume; it opens the stored user tokens")
	return kf, snap, true
}

// openKeyFile and createKey each wait at most keyFileWait for the lease.
func openKeyFile(parent context.Context, path string) (*sealed.KeyFile, error) {
	ctx, cancel := context.WithTimeout(parent, keyFileWait)
	defer cancel()
	return openKeyFileAt(ctx, path)
}

func createKey(parent context.Context, kf *sealed.KeyFile) error {
	ctx, cancel := context.WithTimeout(parent, keyFileWait)
	defer cancel()
	return kf.Create(ctx)
}

// logCacheRefusal logs why the start refuses the cache: a cache file, named
// with its remedy, or the folder itself.
func logCacheRefusal(err error) {
	if fe, ok := errors.AsType[*cache.FileError](err); ok {
		slog.Error("cache.file.refused", "file", fe.Name, "error", fe.Err, "fix", fe.Fix())
		return
	}
	slog.Error("cache directory cannot be used", "error", err)
}

// closeKeys closes kf, after everything that seals with its Sealer.
func closeKeys(kf *sealed.KeyFile) {
	if err := kf.Close(); err != nil {
		slog.Warn("keys.close.failed", "error", err, "setting", "KEY_PATH")
	}
}
