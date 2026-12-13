package cache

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

// testSealer is the one key the package's tests seal under, so a Cache that
// saves and a Cache that loads open each other's tokens.
var testSealer = sealed.NewEphemeral()

// newSealed returns a Cache that seals under testSealer.
func newSealed() *Cache {
	c := New()
	c.SetSealer(testSealer)
	return c
}

// writeTokens writes tokens.json holding tokens as they are, sealed or not.
func writeTokens(t *testing.T, dir string, tokens map[string]string) {
	t.Helper()
	raw, err := json.Marshal(&tokensData{UserTokens: tokens})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, tokensFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// readTokens returns tokens.json's values as stored.
func readTokens(t *testing.T, dir string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, tokensFile))
	if err != nil {
		t.Fatal(err)
	}
	var td tokensData
	if err := json.Unmarshal(raw, &td); err != nil {
		t.Fatal(err)
	}
	return td.UserTokens
}

// TestCacheSaveSealsTokens pins that tokens.json holds each token sealed for
// tokenPurpose, never the token itself.
func TestCacheSaveSealsTokens(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := newSealed()
	c.SetUserTokens(map[string]string{"2": "secret-token"})
	if err := c.Save(dir); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	stored := readTokens(t, dir)["2"]
	if strings.Contains(stored, "secret-token") {
		t.Fatalf("tokens.json holds the token in clear: %q", stored)
	}
	plain, current, err := testSealer.OpenAtRest(tokenPurpose, stored)
	if err != nil || !current || string(plain) != "secret-token" {
		t.Errorf("OpenAtRest(stored) = %q, %v, %v; want secret-token, true, nil", plain, current, err)
	}
	if _, _, err := testSealer.OpenAtRest("another.purpose", stored); err == nil {
		t.Error("the stored token opened for another purpose; want it bound to tokenPurpose")
	}
}

// TestCacheLoadDropsOldFormatTokens pins the upgrade from the PLEX_TOKEN-
// derived format: an "enc:" token and one no key opens are dropped, so
// plex.tv fills them again, and one Info line counts them without naming a
// user, a token or the folder.
//
// Not parallel: it swaps the process-global default logger.
func TestCacheLoadDropsOldFormatTokens(t *testing.T) {
	dir := t.TempDir()
	good, err := testSealer.SealAtRest(tokenPurpose, []byte("kept-token"))
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := sealed.NewEphemeral().SealAtRest(tokenPurpose, []byte("foreign-token"))
	if err != nil {
		t.Fatal(err)
	}
	writeTokens(t, dir, map[string]string{
		"old-a":   "enc:AAAAold-a-ciphertext",
		"old-b":   "enc:AAAAold-b-ciphertext",
		"foreign": foreign,
		"kept":    good,
	})

	rec := capture.Default(t)
	c := newSealed()
	if err := c.Load(dir); err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	if got := c.UserTokens(); len(got) != 1 || got["kept"] != "kept-token" {
		t.Errorf("UserTokens() = %v, want only kept:kept-token", got)
	}
	if n := rec.CountExact("cache.tokens.dropped"); n != 1 {
		t.Fatalf("cache.tokens.dropped logged %d times, want once: %v", n, rec.Records())
	}
	for key, want := range map[capture.AttrName]string{"old_format": "2", "unopenable": "1"} {
		if got, _ := rec.AttrValueExact("cache.tokens.dropped", key); got != want {
			t.Errorf("cache.tokens.dropped %s = %q, want %q", key, got, want)
		}
	}
	for _, r := range rec.Records() {
		if r.Message != "cache.tokens.dropped" {
			continue
		}
		line := r.Message
		r.Attrs(func(a slog.Attr) bool { line += " " + a.String(); return true })
		for _, leak := range []string{"old-a", "old-b", "foreign", "kept", "enc:", dir} {
			if strings.Contains(line, leak) {
				t.Errorf("cache.tokens.dropped line %q names %q", line, leak)
			}
		}
	}
	// A dropped token is no reason to write: the next deep-scan or shutdown save does.
	if stored := readTokens(t, dir); stored["old-a"] != "enc:AAAAold-a-ciphertext" {
		t.Errorf("Load() rewrote tokens.json: %v", stored)
	}
}

// TestCacheLoadResealsTokensUnderTheNewKey pins the rotation path: a token
// sealed under the previous key opens, and Load seals it again under the
// current key, so the previous key can be retired.
func TestCacheLoadResealsTokensUnderTheNewKey(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	kf, err := sealed.OpenKeyFile(ctx, filepath.Join(t.TempDir(), "keys", "key"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = kf.Close() })
	if err := kf.Create(ctx); err != nil {
		t.Fatal(err)
	}
	s := kf.Sealer()

	before := New()
	before.SetSealer(s)
	before.SetUserTokens(map[string]string{"2": "t2"})
	if err := before.Save(dir); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	// The hook reports nothing stale, so the rotation leaves tokens.json under
	// the previous key for Load to find.
	none := func(context.Context, sealed.ResealInput) (sealed.ResealPending, error) {
		return sealed.ResealPending{}, nil
	}
	hook := sealed.ResealHook{
		Pending: none,
		Reseal:  func(context.Context, sealed.ResealInput) (int, error) { return 0, nil },
	}
	var stdout, stderr bytes.Buffer
	in := sealed.RotateInput{KeyFile: kf, Hooks: map[string]sealed.ResealHook{"plex-language-sync.tokens": hook}}
	if code := sealed.RunRotateKey(ctx, in, nil, &stdout, &stderr); code != 0 {
		t.Fatalf("RunRotateKey() = %d, stderr %s", code, stderr.String())
	}
	if _, current, err := s.OpenAtRest(tokenPurpose, readTokens(t, dir)["2"]); err != nil || current {
		t.Fatalf("before Load, the stored token opens current=%v, err=%v; want the previous key", current, err)
	}

	after := New()
	after.SetSealer(s)
	if err := after.Load(dir); err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if got := after.UserTokens()["2"]; got != "t2" {
		t.Errorf("UserTokens()[2] = %q, want t2", got)
	}
	plain, current, err := s.OpenAtRest(tokenPurpose, readTokens(t, dir)["2"])
	if err != nil || !current || string(plain) != "t2" {
		t.Errorf("after Load, the stored token opens %q, current=%v, err=%v; want t2 under the current key", plain, current, err)
	}
}

func TestHoldsSealedTokens(t *testing.T) {
	t.Parallel()
	sealedTok, err := testSealer.SealAtRest(tokenPurpose, []byte("t"))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		tokens map[string]string
		name   string
		write  bool
		want   bool
	}{
		{name: "no tokens.json"},
		{name: "null tokens", write: true},
		{name: "old format only", write: true, tokens: map[string]string{"1": "enc:AAAA"}},
		{name: "a sealed token", write: true, tokens: map[string]string{"1": "enc:AAAA", "2": sealedTok}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if tc.write {
				writeTokens(t, dir, tc.tokens)
			}
			if got := HoldsSealedTokens(dir); got != tc.want {
				t.Errorf("HoldsSealedTokens() = %v, want %v", got, tc.want)
			}
		})
	}
}
