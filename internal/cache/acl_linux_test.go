package cache

import (
	"encoding/binary"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/cplieger/go/slogx/capture"
)

// posixACL encodes a POSIX.1e access list in the kernel's xattr form, owner,
// owning group and other granting nothing beyond rwx for the owner, plus one
// named user at perm under a mask of perm.
func posixACL(uid uint32, perm uint16) []byte {
	const undefined = 0xffffffff
	entries := []struct {
		tag, perm uint16
		id        uint32
	}{
		{0x01, 7, undefined}, // ACL_USER_OBJ
		{0x02, perm, uid},    // ACL_USER
		{0x04, 0, undefined}, // ACL_GROUP_OBJ
		{0x10, perm, undefined},
		{0x20, 0, undefined}, // ACL_OTHER
	}
	b := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range entries {
		b = binary.LittleEndian.AppendUint16(b, e.tag)
		b = binary.LittleEndian.AppendUint16(b, e.perm)
		b = binary.LittleEndian.AppendUint32(b, e.id)
	}
	return b
}

// A folder whose access list lets a named user in warns once as the folder;
// the files the app writes there keep the entry the folder passes on (an
// owner-only create would strip it), and its 0600 mask leaves that entry no
// access, so no data line follows. Not parallel: CheckDir logs through the
// process-global default logger.
func TestCheckDirAndSaveKeepWhatTheFolderPassesOn(t *testing.T) {
	dir := t.TempDir()
	other := uint32(4242)
	if uint32(os.Geteuid()) == other {
		other++
	}
	for name, perm := range map[string]uint16{"system.posix_acl_access": 5, "system.posix_acl_default": 7} {
		if err := syscall.Setxattr(dir, name, posixACL(other, perm), 0); err != nil {
			if errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) {
				t.Skipf("this filesystem keeps no POSIX access list: %v", err)
			}
			t.Fatalf("setxattr %s: %v", name, err)
		}
	}
	rec := capture.Default(t)
	if err := CheckDir(t.Context(), dir); err != nil {
		t.Fatalf("CheckDir(a folder a named user can enter) = %v, want nil", err)
	}
	if n := rec.CountLevel(slog.LevelWarn, reachWide); n != 1 {
		t.Fatalf("CheckDir logged %d WARN %s lines, want 1 (the folder): %v", n, reachWide, rec.Messages())
	}
	for key, want := range map[capture.AttrName]string{"path_kind": "folder", "id": "data_dir:folder", "grant": "acl_user"} {
		if got, _ := rec.AttrValueExact(reachWide, key); got != want {
			t.Errorf("%s %s = %q, want %q", reachWide, key, got, want)
		}
	}
	if err := newSealed().Save(dir); err != nil {
		t.Fatalf("Save() = %v", err)
	}
	for _, name := range []string{profilesFile, tokensFile, stateFile} {
		if _, err := syscall.Getxattr(filepath.Join(dir, name), "system.posix_acl_access", nil); err != nil {
			t.Errorf("%s has no access list after Save (%v), want the entry the folder passes on", name, err)
		}
	}
}
