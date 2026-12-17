package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/cplieger/go/sealed/v2"
	"github.com/cplieger/plex-language-sync/internal/cache"
)

// keyFileWait bounds the wait for the key file's lease, which only another
// process on the same file holds, such as the old container during a restart.
const keyFileWait = 10 * time.Second

// openKeys opens the key file at path, creating it at a first start: when
// cacheDir holds no token sealed under a key file. A missing key file beside
// sealed tokens is an outage, not a first start, so it makes no new key. ok is
// false on every failure, which is logged unless parent is done (a shutdown,
// which the caller logs); startup then stops. A failure logs sealed's error
// whole beside the setting: it names the file it concerns and the operating
// system's reason, never the path.
func openKeys(parent context.Context, path, cacheDir string) (kf *sealed.KeyFile, ok bool) {
	ctx, cancel := context.WithTimeout(parent, keyFileWait)
	defer cancel()
	kf, err := sealed.OpenKeyFile(ctx, path)
	if err != nil {
		if parent.Err() == nil {
			slog.Error("keys.open.failed", "error", err, "setting", "KEY_PATH")
		}
		return nil, false
	}
	if kf.Sealer().KeyIDs().Current != "" {
		return kf, true
	}
	if cache.HoldsSealedTokens(cacheDir) {
		slog.Error("keys.open.missing",
			"fix", "restore the key file at KEY_PATH from the backup of the data volume, or delete tokens.json so the tokens are fetched again")
		closeKeys(kf)
		return nil, false
	}
	if err := kf.Create(ctx); err != nil {
		if parent.Err() == nil {
			slog.Error("keys.create.failed", "error", err, "setting", "KEY_PATH")
		}
		closeKeys(kf)
		return nil, false
	}
	slog.Info("keys.create.done", "backup", "back up the key file with the data volume; it opens the stored user tokens")
	return kf, true
}

// closeKeys closes kf, after everything that seals with its Sealer.
func closeKeys(kf *sealed.KeyFile) {
	if err := kf.Close(); err != nil {
		slog.Warn("keys.close.failed", "error", err, "setting", "KEY_PATH")
	}
}
