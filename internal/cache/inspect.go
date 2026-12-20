package cache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/cplieger/go/filesafe"
)

// Snapshot is what Inspect read from the cache folder: the decoded content
// of each cache file it accepted, nil for one that is absent, and the
// identity of each file it accepted. It holds the folder open until Load
// closes it, so the start's writes land in the folder it inspected.
type Snapshot struct {
	root     *os.Root
	ids      map[string]filesafe.FileIdentity
	legacy   *cacheData
	profiles *profilesData
	tokens   *tokensData
	state    *stateData
}

// FileError is a cache file the start refuses. The start stops rather than
// load around it, because a later save would replace bytes it never read.
type FileError struct {
	Err  error
	Name string
}

func (e *FileError) Error() string { return e.Name + ": " + e.Err.Error() }

func (e *FileError) Unwrap() error { return e.Err }

// Fix is the operator's remedy for the refused file, chosen by what its
// name holds: learned state to restore, or state the app rebuilds.
func (e *FileError) Fix() string { return fixes[e.Name] }

var fixes = map[string]string{
	profilesFile:    "stop the container, then restore profiles.json from a backup as the container user, or move it out of /config to learn the languages again",
	tokensFile:      "stop the container, then delete tokens.json: the tokens are fetched again from plex.tv",
	stateFile:       "stop the container, then delete state.json: it only records which episodes were handled lately",
	legacyCacheFile: "stop the container, then move cache.json out of /config, or restore it from a backup as the container user",
}

// IsFileName reports whether name is one of the cache files Inspect reads.
func IsFileName(name string) bool {
	_, ok := fixes[name]
	return ok
}

var errNotObject = errors.New("not a JSON object")

// Inspect reads each cache file in dir once. A file that is absent is an
// empty section. Every file that exists must be a regular file of the app's
// user, reached without following a link, within maxCacheSize, and a JSON
// object holding the key its name always carries; any other file is a
// *FileError and the start stops with no cache file changed. A file others
// can reach warns once and loads.
func Inspect(ctx context.Context, dir string) (*Snapshot, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, filesafe.ReduceOSError(err)
	}
	s := &Snapshot{root: root, ids: make(map[string]filesafe.FileIdentity)}
	var legacy cacheData
	var profiles profilesData
	var tokens tokensData
	var state stateData
	for _, f := range []struct {
		into  any
		found func()
		name  string
		keys  []string
	}{
		// Every release before the split wrote these three keys.
		{&legacy, func() { s.legacy = &legacy }, legacyCacheFile, []string{"processed_episodes", "language_profiles", "user_tokens"}},
		{&profiles, func() { s.profiles = &profiles }, profilesFile, []string{"language_profiles"}},
		{&tokens, func() { s.tokens = &tokens }, tokensFile, []string{"user_tokens"}},
		{&state, func() { s.state = &state }, stateFile, []string{"processed_episodes"}},
	} {
		found, err := s.read(ctx, f.name, f.keys, f.into)
		if err != nil {
			s.Close()
			return nil, &FileError{Name: f.name, Err: err}
		}
		if found {
			f.found()
		}
	}
	return s, nil
}

// read decodes name into into and records its identity, reporting whether it
// exists. A replacement detected while it opened is a refusal, never a
// missing file.
func (s *Snapshot) read(ctx context.Context, name string, keys []string, into any) (bool, error) {
	f, info, err := openRegular(s.root, name)
	switch {
	case errors.Is(err, filesafe.ErrRaced):
		return false, err
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	}
	defer f.Close()
	reach, err := checkDataFile(f)
	if err != nil {
		return false, err
	}
	warnReach("data", name, reach)
	raw, err := readBounded(ctx, f, maxCacheSize)
	if err != nil {
		return false, filesafe.ReduceOSError(err)
	}
	if err := decodeSection(raw, keys, into); err != nil {
		return false, err
	}
	s.ids[name] = filesafe.Identify(info)
	return true, nil
}

// decodeSection decodes raw into into once raw is a JSON object holding every
// key in keys; a key whose value is null counts. Unmarshal fills a target up
// to its error, so the caller keeps into only on success.
func decodeSection(raw []byte, keys []string, into any) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return jsonFault(errNotObject, err)
	}
	if fields == nil {
		return errNotObject
	}
	for _, k := range keys {
		if _, ok := fields[k]; !ok {
			return fmt.Errorf("holds no %q", k)
		}
	}
	if err := json.Unmarshal(raw, into); err != nil {
		return jsonFault(errWrongType, err)
	}
	return nil
}

var errWrongType = errors.New("a value of the wrong type")

// decodeError is a JSON failure told by reason and byte offset alone, since
// json's own text can quote a number from the file; offset is -1 where json
// gave none. errors.Is and errors.As reach both the reason and json's error.
type decodeError struct {
	reason, cause error
	offset        int64
}

func (e *decodeError) Error() string {
	if e.offset < 0 {
		return e.reason.Error()
	}
	return fmt.Sprintf("%v at byte %d", e.reason, e.offset)
}

func (e *decodeError) Unwrap() []error { return []error{e.reason, e.cause} }

func jsonFault(reason, err error) error {
	f := &decodeError{reason: reason, cause: err, offset: -1}
	if se, ok := errors.AsType[*json.SyntaxError](err); ok {
		f.offset = se.Offset
	} else if te, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		f.offset = te.Offset
	}
	return f
}

// HoldsSealedTokens reports whether the accepted tokens.json holds a token
// sealed by this release, one not in the old format, so a missing key file is
// an outage rather than a first start. A legacy cache.json never holds one.
func (s *Snapshot) HoldsSealedTokens() bool {
	if s.tokens == nil {
		return false
	}
	for _, val := range s.tokens.UserTokens {
		if !strings.HasPrefix(val, oldFormatPrefix) {
			return true
		}
	}
	return false
}

// Close releases the folder. Load closes it, so only a start that stops
// before Load calls Close.
func (s *Snapshot) Close() {
	if s.root != nil {
		_ = s.root.Close()
		s.root = nil
	}
}

func (s *Snapshot) present(name string) bool {
	_, ok := s.ids[name]
	return ok
}
