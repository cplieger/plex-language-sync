package main

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"syscall"
	"time"

	"github.com/cplieger/go/filesafe"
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
// which the caller logs); startup then stops.
func openKeys(parent context.Context, path, cacheDir string) (kf *sealed.KeyFile, ok bool) {
	ctx, cancel := context.WithTimeout(parent, keyFileWait)
	defer cancel()
	kf, err := sealed.OpenKeyFile(ctx, path)
	if err != nil {
		if parent.Err() == nil {
			slog.Error("keys.open.failed", "cause", keyFileCause(err))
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
			slog.Error("keys.create.failed", "cause", keyFileCause(err))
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
		slog.Warn("keys.close.failed", "cause", keyFileCause(err))
	}
}

// keyFileCause names the class of a key file failure. sealed's error text
// carries the file's path, an operator value, so it is never logged. The
// folder arms precede ErrNotDurable, which sealed also wraps around EACCES.
func keyFileCause(err error) string {
	switch {
	case errors.Is(err, sealed.ErrUnsafeKeyFile):
		return "the key file or its folder is not private to this user"
	case errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.EROFS):
		return "the key file's folder is not writable by this user"
	case errors.Is(err, filesafe.ErrModeNotStored):
		return "the key file's folder does not keep owner-only modes"
	case errors.Is(err, sealed.ErrKeyFileFormat):
		return "the file is not a key file this release reads"
	case errors.Is(err, sealed.ErrKeyFileInUse):
		return "another process holds the key file"
	case errors.Is(err, sealed.ErrKeyFileChanged):
		return "the key file changed while it was read"
	case errors.Is(err, sealed.ErrNotDurable):
		return "the key file write was not made durable"
	case errors.Is(err, context.DeadlineExceeded):
		return "the key file's lease was not free in time"
	}
	return "the key file could not be read or written"
}
