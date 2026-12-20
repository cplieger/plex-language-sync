package cache

import (
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/cplieger/go/filesafe"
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
// process-global default logger, and the probe seam is swapped.
func TestCheckDirAndSaveKeepWhatTheFolderPassesOn(t *testing.T) {
	dir := t.TempDir()
	other := uint32(4242)
	if uint32(os.Geteuid()) == other {
		other++
	}
	for name, perm := range map[string]uint16{"system.posix_acl_access": 5, "system.posix_acl_default": 7} {
		if err := syscall.Setxattr(dir, name, posixACL(other, perm), 0); err != nil {
			if (errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP)) && os.Getenv("CI") == "" {
				t.Skipf("this filesystem keeps no POSIX access list: %v", err)
			}
			t.Fatalf("setxattr %s: %v", name, err)
		}
	}
	// The probe's own options also make a witness file, which the probe's
	// unlink would otherwise leave nothing of to read.
	prev := probeWritable
	probeWritable = func(ctx context.Context, d string, opts ...filesafe.WriteOption) (filesafe.ProbeResult, error) {
		if _, err := filesafe.WriteFile(ctx, filepath.Join(d, "probe-witness"), []byte("x"), opts...); err != nil {
			t.Errorf("a write with the probe's options failed: %v", err)
		}
		return prev(ctx, d, opts...)
	}
	t.Cleanup(func() { probeWritable = prev })
	rec := capture.Default(t)
	if err := CheckDir(t.Context(), dir); err != nil {
		t.Fatalf("CheckDir(a folder a named user can enter) = %v, want nil", err)
	}
	if n := rec.CountLevel(slog.LevelWarn, reachWide); n != 1 {
		t.Fatalf("CheckDir logged %d WARN %s lines, want 1 (the folder): %v", n, reachWide, rec.Messages())
	}
	if got, want := func() string { v, _ := rec.AttrValueExact(reachWide, "reach"); return v }(),
		(filesafe.Reach{Kind: filesafe.ReachDir, Principals: filesafe.PrincipalNamedUser}).String(); got != want {
		t.Errorf("%s reach = %q, want %q", reachWide, got, want)
	}
	for key, want := range map[capture.AttrName]string{"code": "data_reach_wide", "path_kind": "folder", "id": "data_dir:folder", "grant": "acl_user"} {
		if got, _ := rec.AttrValueExact(reachWide, key); got != want {
			t.Errorf("%s %s = %q, want %q", reachWide, key, got, want)
		}
	}
	if err := newSealed().Save(dir); err != nil {
		t.Fatalf("Save() = %v", err)
	}
	for _, name := range []string{"probe-witness", profilesFile, tokensFile, stateFile} {
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s mode = %v, want 0600", name, perm)
		}
		buf := make([]byte, 256)
		n, err := syscall.Getxattr(path, "system.posix_acl_access", buf)
		if err != nil {
			t.Errorf("%s has no access list after Save (%v), want the entry the folder passes on", name, err)
			continue
		}
		user, mask := aclEntries(t, buf[:n], other)
		if user != 7 || mask != 0 {
			t.Errorf("%s keeps the named user at %o under mask %o, want 7 under 0 (the 0600 mode)", name, user, mask)
		}
	}
}

// aclEntries returns the named user uid's permissions and the mask in a
// POSIX.1e access list in the kernel's xattr form.
func aclEntries(t *testing.T, b []byte, uid uint32) (user, mask uint16) {
	t.Helper()
	if len(b) < 4 || (len(b)-4)%8 != 0 || binary.LittleEndian.Uint32(b) != 2 {
		t.Fatalf("not a version 2 POSIX access list: % x", b)
	}
	user, mask = 0xffff, 0xffff
	for e := b[4:]; len(e) > 0; e = e[8:] {
		tag, perm, id := binary.LittleEndian.Uint16(e), binary.LittleEndian.Uint16(e[2:]), binary.LittleEndian.Uint32(e[4:])
		switch {
		case tag == 0x02 && id == uid:
			user = perm
		case tag == 0x10:
			mask = perm
		}
	}
	return user, mask
}

// A private folder on Linux, where filesafe reads the access list, shows the
// owner alone: no reach line. Not parallel, as above.
func TestCheckDir_quietOnAPrivateFolder(t *testing.T) {
	rec := capture.Default(t)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := CheckDir(t.Context(), dir); err != nil {
		t.Fatalf("CheckDir(a private folder) = %v, want nil", err)
	}
	if n := rec.CountExact(reachWide); n != 0 {
		t.Errorf("CheckDir(a private folder) logged %d %s lines, want none: %v", n, reachWide, rec.Messages())
	}
}
