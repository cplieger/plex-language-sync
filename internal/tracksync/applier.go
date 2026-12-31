package tracksync

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/cplieger/go/core/keylock"
	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/plex-language-sync/internal/obs"
	"github.com/cplieger/plex-language-sync/internal/plex"
	"github.com/cplieger/plex-language-sync/internal/progress"
	"github.com/cplieger/plex-language-sync/internal/store"
	"github.com/cplieger/plex-language-sync/internal/streams"
	"github.com/cplieger/plexapi/v4"
)

// userShow is one user's show. Plex keeps a selection per (user, part), so one
// user's show lock covers every record and selection a decision on that show
// reads or writes.
type userShow struct{ UserID, Show string }

func newShowLocks() *keylock.Set[userShow] {
	return keylock.New(func(a, b userShow) int {
		return cmp.Or(strings.Compare(a.UserID, b.UserID), strings.Compare(a.Show, b.Show))
	})
}

// plan is one decision to put on a set of episodes for one user.
type plan struct {
	pick       func(*streams.Episode) selection
	ref        streams.Pair // the choice's own streams for the substitution log; zero for a profile seed
	targets    []streams.Episode
	basis      streams.Basis
	observedAt int64 // the intent's ObservedAt; 0 for a household or profile seed
	userList   bool  // targets came from the user's own list, so their LastViewedAt is the user's
}

// appliedOnce reports a current record of this plan's decision: what the part
// holds now is that or the user's own later change, neither the app's to
// overwrite.
func (p *plan) appliedOnce(rec streams.Applied, hasRec bool, part int) bool {
	return hasRec && rec.PartID == part && rec.Basis == p.basis
}

// playedSince reports a view after the last decision the app knows about on
// the part, which the app did not see. A stale record never holds a write
// back, since a view of the previous file says nothing about the current
// one; nor does a record whose subtitle is unknown, since that gap is in the
// app's own record, not a choice of the user's, and only a write closes it.
func (p *plan) playedSince(rec streams.Applied, hasRec bool, part int, viewed int64) bool {
	if hasRec && (rec.PartID != part || rec.SubtitleUnknown) {
		return false
	}
	return viewed > max(rec.At, p.observedAt)
}

// applier is the only code that writes stream selections, so it counts every
// write; each applyLocked call writes one plan for one user.
type applier struct {
	store   memory
	users   userLookup
	locks   *keylock.Set[userShow]
	now     func() time.Time
	metrics *obs.Metrics
}

func newApplier(st memory, u userLookup, m *obs.Metrics) *applier {
	return &applier{store: st, users: u, locks: newShowLocks(), now: time.Now, metrics: m}
}

// lock takes the user's show until unlock is called, or returns ctx.Err()
// holding nothing. keylock is not reentrant, so a caller takes it once, then
// reads the records it decides from and calls applyLocked. The wait beats the
// loop ctx carries (progress.During): the holder is another loop, whose own
// lease reads it wedged.
func (a *applier) lock(ctx context.Context, userID, show string) (unlock func(), err error) {
	stop := progress.During(ctx)
	defer stop()
	return a.locks.Lock(ctx, userShow{UserID: userID, Show: show})
}

// applyLocked puts p on each target through the user's client, recording
// what it left on each part, and returns how many episodes it changed. The
// caller holds the user's show lock. A failed read or write is logged and
// leaves no record of the plan, so a later pass retries it. An error is ctx's,
// returned between targets or for a request the context ended, or the store's
// for a failed read: without its records no episode is safe to write.
func (a *applier) applyLocked(ctx context.Context, client PlexReadWriter, userID string, p *plan) (written int, err error) {
	run := applyRun{applier: a, client: client, p: p, userID: userID, username: a.users.Name(userID)}
	for i := range p.targets {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		changed, err := run.target(ctx, &p.targets[i])
		if changed {
			written++
		}
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

// applyRun is one applyLocked call's fixed arguments.
type applyRun struct {
	*applier
	client   PlexReadWriter
	p        *plan
	userID   string
	username string
}

func (r *applyRun) target(ctx context.Context, listed *streams.Episode) (bool, error) {
	rec, hasRec, err := r.store.Applied(ctx, r.userID, listed.RatingKey)
	if err != nil {
		return false, err
	}
	if part := streams.FirstPartID(listed); part != 0 {
		if r.p.appliedOnce(rec, hasRec, part) ||
			r.p.userList && r.p.playedSince(rec, hasRec, part, int64(listed.LastViewedAt)) {
			return false, nil
		}
	}
	ep, err := r.client.Episode(ctx, plex.RatingKey(listed.RatingKey))
	if err != nil {
		return false, r.failed(ctx, "failed to reload episode", listed, err)
	}
	// The read is the user's own, so its part and view decide when the list
	// could not.
	part := streams.FirstPartID(ep)
	if part == 0 || r.p.appliedOnce(rec, hasRec, part) || r.p.playedSince(rec, hasRec, part, int64(ep.LastViewedAt)) {
		return false, nil
	}
	return r.write(ctx, ep, part)
}

// write PUTs each kind whose wanted stream differs from what the part holds
// for the user, then records the ids the part holds after. When the part
// could not be read back after its audio write, it records the written audio
// and an unknown subtitle.
func (r *applyRun) write(ctx context.Context, ep *streams.Episode, part int) (bool, error) {
	want := r.p.pick(ep)
	cur := streams.Selected(ep)
	got := streams.Applied{Basis: r.p.basis, PartID: part, AudioID: streams.ID(cur.Audio), SubtitleID: streams.ID(cur.Subtitle)}
	changed, msg, err := r.put(ctx, ep, &want, &got)
	if err != nil {
		if !changed {
			return false, r.failed(ctx, msg, ep, err)
		}
		// A part an earlier PUT changed is recorded with what it is known
		// to hold and no basis: classify reads the app's write as an echo
		// rather than the user's pick, and no plan's basis is zero, so the
		// next pass retries.
		got.Basis = streams.Basis{}
	}
	got.At = r.now().Unix()
	// Also when the app stops: without this record the next play reads the app's
	// own write as the user's pick. What cannot be saved the store keeps in
	// memory and tells, so the rest of the show goes on.
	_ = r.store.SaveApplied(context.WithoutCancel(ctx), r.userID, ep.RatingKey, &got, r.change(ep, cur, &got, changed))
	if err != nil {
		return true, r.failed(ctx, msg, ep, err)
	}
	return changed, nil
}

// change is what a person can look up later, nil when nothing was set.
func (r *applyRun) change(ep *streams.Episode, before streams.Pair, got *streams.Applied, changed bool) *store.Change {
	if !changed {
		return nil
	}
	c := &store.Change{
		At: time.Unix(got.At, 0), User: r.userID, Name: r.username,
		Show: ep.GrandparentTitle.SingleLine(), Season: ep.SeasonNum(), Episode: ep.Num(),
		AudioFrom: streams.Desc(before.Audio), AudioTo: streams.DescOf(streams.Audio(ep), got.AudioID),
		SubtitleFrom: streams.Desc(before.Subtitle), SubtitleTo: streams.DescOf(streams.Subtitle(ep), got.SubtitleID),
		// Not got's: a write that stopped halfway has no basis.
		Source: r.p.basis.Source,
	}
	apart(&c.AudioFrom, &c.AudioTo, streams.ID(before.Audio), got.AudioID)
	if got.SubtitleUnknown {
		c.SubtitleTo = "unknown"
	} else {
		apart(&c.SubtitleFrom, &c.SubtitleTo, streams.ID(before.Subtitle), got.SubtitleID)
	}
	if r.p.basis.Source == streams.SourceHousehold {
		c.FromName = r.users.Name(r.p.basis.From)
	}
	return c
}

// apart adds the number a stream has in Plex to the names of two that are called the
// same, such as a film's sound and its commentary.
func apart(from, to *string, fromID, toID int) {
	if *from == *to && fromID != toID {
		*from = fmt.Sprintf("%s (stream %d)", *from, fromID)
		*to = fmt.Sprintf("%s (stream %d)", *to, toID)
	}
}

// put sends want's PUTs on got.PartID, updating got's ids as each is
// accepted. On a failed request it returns the log message for it, with
// changed telling whether an earlier PUT was accepted. A 404 on a part
// write is the library's unknown answer: the write did not land, which is
// no evidence the part or the episode is gone, so it is reported against
// the episode and nothing re-sends it within the pass.
func (r *applyRun) put(ctx context.Context, ep *streams.Episode, want *selection, got *streams.Applied) (changed bool, msg string, err error) {
	if changed, msg, err = r.putAudio(ctx, ep, want, got); err != nil {
		return changed, msg, err
	}
	subChanged, msg, err := r.putSubtitle(ctx, ep, want, got)
	return changed || subChanged, msg, err
}

// putAudio writes want's audio when it differs, then reads the part's
// subtitle back into got, or marks it unknown when that read fails.
func (r *applyRun) putAudio(ctx context.Context, ep *streams.Episode, want *selection, got *streams.Applied) (changed bool, msg string, err error) {
	id := streams.ID(want.Audio)
	if want.Audio == nil || id == got.AudioID {
		return false, "", nil
	}
	err = r.client.SetAudioStream(ctx, plexapi.StreamSelection{PartID: got.PartID, StreamID: id})
	r.counted(ctx, obs.TrackAudio, err)
	if err != nil {
		return false, "failed to set audio stream", err
	}
	got.AudioID = id
	if r.p.ref.Audio != nil {
		logSubstitution(ep, r.username, kindAudio, r.p.ref.Audio, want.Audio)
	}
	// On a part where the user never set a subtitle, Plex picks a new one
	// for the new audio, so the subtitle is compared with a fresh read.
	after, err := r.client.Episode(ctx, plex.RatingKey(ep.RatingKey))
	if err != nil {
		got.SubtitleID, got.SubtitleUnknown = 0, true
		return true, "failed to reload episode", err
	}
	got.SubtitleID = streams.ID(streams.Selected(after).Subtitle)
	return true, "", nil
}

// putSubtitle writes want's subtitle, or turns subtitles off, when it
// differs from got's.
func (r *applyRun) putSubtitle(ctx context.Context, ep *streams.Episode, want *selection, got *streams.Applied) (changed bool, msg string, err error) {
	switch id := streams.ID(want.Subtitle); {
	case want.SubtitleOff && got.SubtitleID != 0:
		err = r.client.DisableSubtitles(ctx, got.PartID)
		r.counted(ctx, obs.TrackSubtitle, err)
		if err != nil {
			return false, "failed to disable subtitles", err
		}
		got.SubtitleID = 0
	case want.Subtitle != nil && id != got.SubtitleID:
		err = r.client.SetSubtitleStream(ctx, plexapi.StreamSelection{PartID: got.PartID, StreamID: id})
		r.counted(ctx, obs.TrackSubtitle, err)
		if err != nil {
			return false, "failed to set subtitle stream", err
		}
		got.SubtitleID = id
		if r.p.ref.Subtitle != nil {
			logSubstitution(ep, r.username, kindSubtitle, r.p.ref.Subtitle, want.Subtitle)
		}
	default:
		return false, "", nil
	}
	return true, "", nil
}

// counted counts one PUT by its outcome. A request the context ended is not
// a failed write: the pass stopped, and a later one retries it.
func (r *applyRun) counted(ctx context.Context, kind obs.TrackKind, err error) {
	if err != nil && ctx.Err() != nil {
		return
	}
	r.metrics.TrackUpdate(kind, err == nil)
}

// failed returns ctx.Err() for a request the context ended, which the caller
// reports without a warning; any other failure is logged and skips the target.
func (r *applyRun) failed(ctx context.Context, msg string, ep *streams.Episode, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	slog.Warn(msg, "episode", ep.ShortName(), "key", textsafe.SanitizeSingleLine(ep.RatingKey),
		"user", r.username, "error", err)
	return nil
}
