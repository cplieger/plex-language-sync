package tracksync

import (
	"context"

	"github.com/cplieger/plex-language-sync/internal/streams"
)

// profilePlan is userID's learned profile for ep's default audio language,
// or nil when ep has no audio or the user has no profile for its language.
// The admin read is only ep's inventory: the plan reads the user's own
// selection before it writes.
func (s *Syncer) profilePlan(ctx context.Context, userID string, ep *streams.Episode) (*plan, seedSource, error) {
	audio := streams.DefaultAudio(ep)
	if audio == nil || audio.LanguageCode == "" {
		return nil, seedSource{}, nil
	}
	subLang, ok, err := s.store.SubtitleFor(ctx, userID, audio.LanguageCode)
	if err != nil || !ok {
		return nil, seedSource{}, err
	}
	return &plan{
		pick:  pickForProfile(subLang, s.cfg.SubtitleFloor),
		basis: streams.Basis{Version: profileVersion(streams.ProfileKey(audio.LanguageCode), subLang), Source: streams.SourceProfile},
	}, seedSource{
		audio: audio.LanguageCode, subtitle: subLang, tier: streams.SourceProfile,
	}, nil
}
