package tracksync

import (
	"context"
	"log/slog"
	"maps"
	"slices"

	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/plex-language-sync/internal/store"
	"github.com/cplieger/plex-language-sync/internal/streams"
)

// SeedEpisode puts a choice on ep, a new or updated episode as the admin
// reader returned it, for every user through that user's own client: their
// own choice that governs ep, else the newest other user's choice that governs
// ep for its owner, else their learned profile. The applier leaves alone an
// episode the user played since the app's last decision there. Callers apply
// the ignore policy first, which saves a second show-metadata read here. With
// Config.SeedNewEpisodes off it does nothing. Its error is ctx's or the store's.
func (s *Syncer) SeedEpisode(ctx context.Context, ep *streams.Episode, trigger string) error {
	if !s.cfg.SeedNewEpisodes {
		return nil
	}
	for _, u := range s.users.All() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		client := s.userClient(u.ID)
		if client == nil {
			slog.Warn("sync: no per-user client, skipping user", "user_id", textsafe.SanitizeSingleLine(u.ID))
			continue
		}
		if err := s.seedForUser(ctx, client, u.ID, ep, trigger); err != nil {
			return err
		}
	}
	return nil
}

// SeedsNewEpisodes reports whether SeedEpisode writes anything, so a caller
// can skip the reads that would only feed it. SeedEpisode enforces the switch
// itself; no caller decides a write from this.
func (s *Syncer) SeedsNewEpisodes() bool { return s.cfg.SeedNewEpisodes }

// seedForUser applies userID's seed plan to ep under the user's show lock. Its
// error is ctx's or the store's.
func (s *Syncer) seedForUser(ctx context.Context, client PlexReadWriter, userID string, ep *streams.Episode, trigger string) error {
	unlock, err := s.apply.lock(ctx, userID, ep.GrandparentRatingKey)
	if err != nil {
		return err
	}
	defer unlock()

	username := s.users.Name(userID)
	p, src, err := s.seedPlan(ctx, userID, ep)
	if err != nil {
		return err
	}
	if p == nil {
		slog.Debug("no choice to seed new episode", "episode", ep.ShortName(), "user", username)
		return nil
	}
	p.targets = []streams.Episode{*ep}
	written, err := s.apply.applyLocked(ctx, client, userID, p)
	if written > 0 {
		src.log(trigger, username, ep)
	}
	return err
}

// seedSource is the tier a seed plan came from, for its log line.
type seedSource struct {
	choice   streams.Pair
	from     string // the household tier's source user, by name
	audio    string // the profile tier's audio and subtitle language
	subtitle string
	tier     streams.Source
}

func (src *seedSource) log(trigger, username string, ep *streams.Episode) {
	if src.tier == streams.SourceProfile {
		slog.Info("language profile applied to new show",
			"trigger", trigger, "user", username, "episode", ep.ShortName(),
			"audio_lang", textsafe.SanitizeSingleLine(src.audio),
			"subtitle_lang", textsafe.SanitizeSingleLine(src.subtitle))
		return
	}
	source, logger := "intent", slog.Default()
	if src.tier == streams.SourceHousehold {
		source, logger = "household", logger.With("from", src.from)
	}
	logger.Info("new/updated episode language set",
		"trigger", trigger, "user", username, "episode", ep.ShortName(), "source", source,
		"audio", streams.Desc(src.choice.Audio), "subtitle", streams.Desc(src.choice.Subtitle))
}

// seedPlan is userID's plan for ep from the first tier that has one, or nil.
// The caller holds the user's show lock.
func (s *Syncer) seedPlan(ctx context.Context, userID string, ep *streams.Episode) (*plan, seedSource, error) {
	floor, strategy := s.cfg.SubtitleFloor, s.cfg.UpdateStrategy
	household, err := s.store.HouseholdChoices(ctx, ep.GrandparentRatingKey)
	if err != nil {
		return nil, seedSource{}, err
	}
	byUser := make(map[string][]store.Choice)
	for i := range household {
		byUser[household[i].User] = append(byUser[household[i].User], household[i])
	}
	if key, in, ok := governing(byUser[userID], ep); ok && inScope(key, strategy, in.Anchor, ep) {
		ref := in.RefStreams()
		return &plan{
			pick: pickForIntent(ref, floor), ref: ref,
			basis:      streams.Basis{Version: in.ObservedAt, Source: streams.SourceIntent},
			observedAt: in.ObservedAt,
		}, seedSource{choice: ref, tier: streams.SourceIntent}, nil
	}

	delete(byUser, userID)
	if from, in, ok := newestOther(byUser, strategy, ep); ok {
		fromName := s.users.Name(from)
		slog.Debug("seeding from another user's choice", "episode", ep.ShortName(), "from", fromName)
		ref := in.RefStreams()
		return &plan{
			pick: pickForIntent(ref, floor), ref: ref,
			basis: streams.Basis{From: from, Version: in.ObservedAt, Source: streams.SourceHousehold},
		}, seedSource{choice: ref, from: fromName, tier: streams.SourceHousehold}, nil
	}

	if s.cfg.LanguageProfiles {
		return s.profilePlan(ctx, userID, ep)
	}
	return nil, seedSource{}, nil
}

// newestOther returns the newest choice that governs ep for the person who made
// it, a tie to the smaller user id.
func newestOther(byUser map[string][]store.Choice, strategy string, ep *streams.Episode) (from string, in streams.Intent, ok bool) {
	for _, user := range slices.Sorted(maps.Keys(byUser)) {
		key, theirs, governs := governing(byUser[user], ep)
		if governs && inScope(key, strategy, theirs.Anchor, ep) && (!ok || theirs.ObservedAt > in.ObservedAt) {
			from, in, ok = user, theirs, true
		}
	}
	return from, in, ok
}
