package tracksync

import (
	"strconv"

	"github.com/cplieger/plex-language-sync/internal/store"
	"github.com/cplieger/plex-language-sync/internal/streams"
)

// scopeKey names the episodes one recorded choice covers: a whole show, or
// one season of it.
type scopeKey struct {
	Show   string
	Season int // showSeason for a whole-show key
}

const showSeason = store.WholeShow

// String is the key as a log line shows it.
func (k scopeKey) String() string {
	if k.Season == showSeason {
		return k.Show
	}
	return k.Show + "/s" + strconv.Itoa(k.Season)
}

// covers reports whether a record stored under k may govern ep. Coverage
// comes from the key alone, so changing UPDATE_LEVEL never changes what an
// existing record covers.
func (k scopeKey) covers(ep *streams.Episode) bool {
	show, season := coveringKeys(ep)
	return k == show || k == season
}

// scopeKeyFor is the key a new choice played on ep is recorded under, and
// the only reader of UPDATE_LEVEL.
func scopeKeyFor(level string, ep *streams.Episode) scopeKey {
	show, season := coveringKeys(ep)
	if level == LevelSeason {
		return season
	}
	return show
}

// coveringKeys are the only two keys whose records can govern ep.
func coveringKeys(ep *streams.Episode) (show, season scopeKey) {
	return scopeKey{Show: ep.GrandparentRatingKey, Season: showSeason},
		scopeKey{Show: ep.GrandparentRatingKey, Season: ep.SeasonNum()}
}

// governing returns the choice among one person's that governs ep, and its key:
// the newer of ep's show and season choices, a tie to the show's. What a choice
// covers comes from its key, never from UPDATE_LEVEL.
func governing(choices []store.Choice, ep *streams.Episode) (key scopeKey, in streams.Intent, ok bool) {
	show, season := coveringKeys(ep)
	for i := range choices {
		k := keyOf(&choices[i])
		if k != show && k != season {
			continue
		}
		at := choices[i].Intent.ObservedAt
		if !ok || at > in.ObservedAt || at == in.ObservedAt && k == show {
			key, in, ok = k, choices[i].Intent, true
		}
	}
	return key, in, ok
}

func keyOf(c *store.Choice) scopeKey { return scopeKey{Show: c.Show, Season: c.Season} }

// newestPick is the time of the newest of choices, 0 for none.
func newestPick(choices []store.Choice) (at int64) {
	for i := range choices {
		at = max(at, choices[i].Intent.ObservedAt)
	}
	return at
}

// inScope reports whether a choice recorded under key with anchor governs
// ep: key covers ep and, under StrategyNext, ep comes strictly after the
// anchor's (season, index).
func inScope(key scopeKey, strategy string, anchor streams.Anchor, ep *streams.Episode) bool {
	if !key.covers(ep) {
		return false
	}
	if strategy != StrategyNext {
		return true
	}
	season := ep.SeasonNum()
	return season > anchor.Season || (season == anchor.Season && ep.Num() > anchor.Index)
}

// scopeOf returns the episodes inScope keeps, in list order.
func scopeOf(key scopeKey, strategy string, anchor streams.Anchor, episodes []streams.Episode) []streams.Episode {
	var out []streams.Episode
	for i := range episodes {
		if inScope(key, strategy, anchor, &episodes[i]) {
			out = append(out, episodes[i])
		}
	}
	return out
}
