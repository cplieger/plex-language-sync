package streams

import (
	"fmt"
	"slices"
	"strings"

	"github.com/cplieger/go/core/textsafe"
)

// none is the sentinel Desc returns for a nil stream pointer. It lands
// in log attributes like `"audio"="none"` so downstream queries can
// distinguish "no selection" from an absent field.
const none = "none"

// TitleForMatch returns the most-specific non-empty title field on the
// stream, preferring ExtendedDisplayTitle > DisplayTitle > Title. Used
// both for scoring (same title wins) and human-readable descriptions.
func (s *Stream) TitleForMatch() string {
	if s.ExtendedDisplayTitle != "" {
		return s.ExtendedDisplayTitle
	}
	if s.DisplayTitle != "" {
		return s.DisplayTitle
	}
	return s.Title
}

// Desc returns a human-readable description of the stream for log
// output: the best title if any (sanitized to one line, since titles come
// from media-file tags), otherwise "stream-<id>", otherwise none for a nil
// stream.
func Desc(s *Stream) string {
	if s == nil {
		return none
	}
	if t := s.TitleForMatch(); t != "" {
		return textsafe.SanitizeSingleLine(t)
	}
	return fmt.Sprintf("stream-%d", s.ID)
}

// DescOf is Desc of the stream with id among list, none for id 0.
func DescOf(list []*Stream, id int) string {
	for _, s := range list {
		if ID(s) == id {
			return Desc(s)
		}
	}
	if id == 0 {
		return none
	}
	return fmt.Sprintf("stream-%d", id)
}

// ID returns s.ID, or 0 when s is nil: the id an Applied record stores for
// an absent selection.
func ID(s *Stream) int {
	if s == nil {
		return 0
	}
	return int(s.ID)
}

// descriptiveTerms is the set of keywords that mark an audio track as
// commentary/descriptive. Hoisted to package level for clarity and reuse.
var descriptiveTerms = []string{
	"commentary", "description", "descriptive",
	"narration", "narrative", "described",
}

// ContainsDescriptive reports whether the lowercased title string
// mentions any "commentary" / "descriptive" keyword. Used to filter
// atypical audio tracks out of the default matching path.
func ContainsDescriptive(title string) bool {
	return slices.ContainsFunc(descriptiveTerms, func(term string) bool {
		return strings.Contains(title, term)
	})
}
