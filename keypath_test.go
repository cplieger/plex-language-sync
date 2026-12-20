package main

import (
	"strings"
	"testing"
)

func TestTakesCacheName(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]bool{
		"/config/state.json":                   true,
		"/config/state.json/key":               true,
		"/config/profiles.json":                true,
		"/config/tokens.json/a/b":              true,
		"/config/cache.json/x":                 true,
		"/config/.plex-language-sync-last-run": true,
		"/config/keys/../state.json":           true,
		"/config/keys/key":                     false,
		"/config/keys/state.json":              false,
		"/keys/key":                            false,
		"/configx/state.json":                  false,
		"/config":                              false,
	} {
		if got := takesCacheName(path); got != want {
			t.Errorf("takesCacheName(%q) = %v, want %v", path, got, want)
		}
	}
}

// A KEY_PATH on a cache file in /config, or under one, stops the start before
// a key is opened or created: the key would replace that file, or its folder
// would take the file's name. The line names the setting and not the value.
func TestLoadConfigRefusesAKeyPathOnACacheFile(t *testing.T) {
	for _, path := range []string{"/config/state.json", "/config/state.json/key", "/config/.plex-language-sync-last-run"} {
		t.Run(path, func(t *testing.T) {
			out, stdout, err := runConfigChild(t, []string{"PLEX_URL=http://plex:32400", "PLEX_TOKEN=x", "KEY_PATH=" + path})
			if err == nil {
				t.Fatalf("loadConfig child with KEY_PATH=%s succeeded; stderr %q", path, out)
			}
			if !strings.Contains(out, `msg="invalid KEY_PATH"`) {
				t.Errorf("stderr %q, want the invalid KEY_PATH line", out)
			}
			if strings.Contains(out+stdout, path) {
				t.Errorf("output %q carries the value", out+stdout)
			}
		})
	}
}
