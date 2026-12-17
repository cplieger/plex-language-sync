package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cplieger/go/sealed/v2"
	"github.com/cplieger/go/slogx/capture"
)

// writeTokensFile writes a tokens.json holding tokens as stored values.
func writeTokensFile(t *testing.T, dir string, tokens map[string]string) {
	t.Helper()
	raw, err := json.Marshal(map[string]map[string]string{"user_tokens": tokens})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tokens.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Not parallel: openKeys logs through the process-global default logger.
func TestOpenKeys(t *testing.T) {
	sealedTok, err := sealed.NewEphemeral().SealAtRest("plex-language-sync.user-token", []byte("t"))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		tokens     map[string]string
		name       string
		wantOK     bool
		wantCreate bool
	}{
		{name: "first start creates the key file", wantOK: true, wantCreate: true},
		{
			name:   "upgrade from the old format creates the key file",
			tokens: map[string]string{"1": "enc:AAAA"}, wantOK: true, wantCreate: true,
		},
		{
			name:   "sealed tokens with no key file is an outage",
			tokens: map[string]string{"1": sealedTok},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := capture.Default(t)
			dir := t.TempDir()
			if tc.tokens != nil {
				writeTokensFile(t, dir, tc.tokens)
			}
			path := filepath.Join(dir, "keys", "key")

			kf, ok := openKeys(t.Context(), path, dir)
			if ok {
				t.Cleanup(func() { closeKeys(kf) })
			}
			if ok != tc.wantOK {
				t.Fatalf("openKeys() ok = %v, want %v: %v", ok, tc.wantOK, rec.Records())
			}
			_, statErr := os.Stat(path)
			if created := statErr == nil; created != tc.wantCreate {
				t.Errorf("key file created = %v, want %v", created, tc.wantCreate)
			}
			if tc.wantOK && kf.Sealer().KeyIDs().Current == "" {
				t.Error("openKeys() returned a key file holding no key")
			}
			if !tc.wantOK && rec.CountExact("keys.open.missing") != 1 {
				t.Errorf("logged %v, want keys.open.missing once", rec.Messages())
			}
		})
	}
}

// Not parallel: openKeys logs through the process-global default logger.
func TestOpenKeysReopensTheSameKey(t *testing.T) {
	capture.Default(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "keys", "key")

	first, ok := openKeys(t.Context(), path, dir)
	if !ok {
		t.Fatal("first openKeys() failed")
	}
	v, err := first.Sealer().SealAtRest("p", []byte("t"))
	if err != nil {
		t.Fatal(err)
	}
	closeKeys(first)

	again, ok := openKeys(t.Context(), path, dir)
	if !ok {
		t.Fatal("second openKeys() failed")
	}
	defer closeKeys(again)
	if _, _, err := again.Sealer().OpenAtRest("p", v); err != nil {
		t.Errorf("the reopened key file does not open what the first sealed: %v", err)
	}
}

// Not parallel: openKeys logs through the process-global default logger.
func TestOpenStartupKeysShutdownLogsNoError(t *testing.T) {
	rec := capture.Default(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	drained := false

	_, code, ok := openStartupKeys(ctx, filepath.Join(t.TempDir(), "keys", "key"), func() { drained = true })
	if ok || code != 0 || !drained {
		t.Fatalf("openStartupKeys(cancelled) = code %d, ok %v, drained %v; want 0, false, true", code, ok, drained)
	}
	if n := rec.CountLevel(slog.LevelError, ""); n != 0 {
		t.Errorf("a shutdown during the open logged %d ERROR lines: %v", n, rec.Messages())
	}
}

// A key file failure logs sealed's own error, which names the file it
// concerns and the reason, beside the setting the operator fixes, and no
// rendering of the record carries the path.
// Not parallel: openKeys logs through the process-global default logger.
func TestOpenKeysLogsTheSealedErrorWithoutThePath(t *testing.T) {
	cases := []struct {
		prepare func(t *testing.T, keys string)
		name    string
		msg     capture.Message
		want    string
	}{
		{
			name: "a folder open to group and others",
			prepare: func(t *testing.T, keys string) {
				t.Helper()
				if err := os.Mkdir(keys, 0o700); err != nil {
					t.Fatal(err)
				}
				// Mkdir applies the umask, so widen the mode after it.
				if err := os.Chmod(keys, 0o755); err != nil {
					t.Fatal(err)
				}
			},
			msg:  "keys.create.failed",
			want: "sealed: key file not private",
		},
		{
			name: "a file in another format",
			prepare: func(t *testing.T, keys string) {
				t.Helper()
				if err := os.Mkdir(keys, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(keys, "filemarker"), []byte("not a key file\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			msg:  "keys.open.failed",
			want: "sealed: not a key file this release reads",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := capture.Default(t)
			dir := t.TempDir()
			keys := filepath.Join(dir, "dirmarker")
			tc.prepare(t, keys)

			kf, ok := openKeys(t.Context(), filepath.Join(keys, "filemarker"), dir)
			if ok {
				closeKeys(kf)
				t.Fatal("openKeys() succeeded, want a failure")
			}
			text, found := rec.AttrValueExact(tc.msg, "error")
			if !found {
				t.Fatalf("logged %v, want %s with an error", rec.Messages(), tc.msg)
			}
			if !strings.Contains(text, tc.want) {
				t.Errorf("%s error = %q, want it to contain %q", tc.msg, text, tc.want)
			}
			if setting, _ := rec.AttrValueExact(tc.msg, "setting"); setting != "KEY_PATH" {
				t.Errorf("%s setting = %q, want KEY_PATH", tc.msg, setting)
			}
			var page bytes.Buffer
			h := slog.NewJSONHandler(&page, nil)
			for _, r := range rec.Records() {
				if err := h.Handle(t.Context(), r); err != nil {
					t.Fatal(err)
				}
			}
			for _, part := range []string{dir, "dirmarker", "filemarker"} {
				if strings.Contains(page.String(), part) {
					t.Errorf("a logged record carries %q of the key file's path: %s", part, page.String())
				}
			}
		})
	}
}
