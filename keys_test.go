package main

import (
	"encoding/json"
	"os"
	"path/filepath"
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
