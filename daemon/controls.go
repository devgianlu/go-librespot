package daemon

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"
	"time"

	librespot "github.com/devgianlu/go-librespot"
	"github.com/devgianlu/go-librespot/audio"
	"github.com/devgianlu/go-librespot/mpris"
	"github.com/devgianlu/go-librespot/player"
	connectpb "github.com/devgianlu/go-librespot/proto/spotify/connectstate"
	playerpb "github.com/devgianlu/go-librespot/proto/spotify/player"
	"github.com/devgianlu/go-librespot/spclient"
	"github.com/devgianlu/go-librespot/tracks"
	"google.golang.org/protobuf/proto"
)

// prefetchNext queues the stream for whatever plays next, so that the
// transition into it is seamless. Only picking the track happens here; fetching
// it runs on the loader lane, because a prefetch is a full track load — audio
// key, storage resolve, first chunk, and any narration around it.
func (p *AppPlayer) prefetchNext() {
	repeatingTrack := p.state.player.Options.RepeatingTrack

	// With repeat-track enabled the next thing to play is this same track
	// again; prefetch it like any other upcoming track so the transition
	// (including a crossfade) is seamless.
	repeatUri := p.state.player.Track.GetUri()
	repeatMetadata := maps.Clone(p.state.player.Track.GetMetadata())

	if repeatingTrack {
		p.submitPrefetch(repeatUri, repeatMetadata)
		return
	}

	if p.state.tracks == nil {
		return
	}

	var nextUri string
	var nextMetadata map[string]string
	p.listJob("peek next", classPrefetch, nil,
		func(ctx context.Context, list *tracks.List) error {
			if next := list.PeekNext(ctx); next != nil {
				nextUri, nextMetadata = next.Uri, maps.Clone(next.Metadata)
			}
			return nil
		},
		func(p *AppPlayer, _ *tracks.Snapshot, err error) {
			if err != nil || nextUri == "" {
				return
			}

			p.submitPrefetch(nextUri, nextMetadata)
		})
}

// submitPrefetch queues the stream for uri unless it is already the one waiting.
// Runs on the player loop, so it can check what is already prefetched.
func (p *AppPlayer) submitPrefetch(uri string, metadata map[string]string) {
	if uri == "" {
		// It should be implemented some day (the ContextTrack has enough
		// information to infer the track Uri) but it's hard to reproduce this
		// issue.
		p.app.log.Warn("cannot prefetch next track because the uri field is empty")
		return
	}

	nextId, err := librespot.SpotifyIdFromUri(uri)
	if err != nil {
		p.app.log.WithError(err).WithField("uri", uri).Warn("failed parsing prefetch uri")
		return
	} else if p.secondaryStream != nil && p.secondaryStream.Is(*nextId) {
		return
	}

	p.app.log.WithField("uri", nextId.Uri()).Debugf("prefetching next %s", nextId.Type())

	p.loader.submit(loaderJob{
		name:  "prefetch " + nextId.Uri(),
		class: classPrefetch,
		gen:   p.prefetchGen,
		run: func(ctx context.Context) loaderResult {
			stream, err := p.player.NewStream(ctx, p.app.client, *nextId, p.app.cfg.Bitrate, 0)
			if err != nil {
				return loaderResult{err: fmt.Errorf("failed prefetching %s stream: %w", nextId.Type(), err)}
			}

			// Narration is prefetched with the track. The player promotes this
			// source the instant the current one ends, so if it were the bare
			// track the music would be heard for however long the synthesis
			// takes before the load replaces it. Reaching a prefetched track
			// always means arriving in turn, hence the introduction rather than
			// the jump line.
			source := p.narrate(ctx, metadata, nextId.Uri(), stream.Source, narrationIntroPrefix)

			return loaderResult{
				discard: func() { closeSource(source) },
				commit: func(p *AppPlayer, err error) {
					if err == nil {
						p.commitPrefetch(stream, source)
					}
				},
			}
		},
	})
}

// closeSource releases a source the daemon built but is not going to play.
// Decoders disagree on whether Close returns an error, so both shapes are tried.
func closeSource(source librespot.AudioSource) {
	switch c := source.(type) {
	case interface{ Close() error }:
		_ = c.Close()
	case interface{ Close() }:
		c.Close()
	}
}

func (p *AppPlayer) commitPrefetch(stream *player.Stream, source librespot.AudioSource) {
	p.secondaryStream = stream
	p.secondarySource = source
	p.player.SetSecondaryStream(source)
	p.app.metaCache.putStream(stream.RequestedId.Uri(), stream.Media)
	p.emitQueue()

	p.app.log.WithField("uri", stream.RequestedId.Uri()).
		Infof("prefetched %s %s (duration: %dms)", stream.RequestedId.Type(),
			strconv.QuoteToGraphic(stream.Media.Name()), stream.Media.Duration())
}

func (p *AppPlayer) schedulePrefetchNext() {
	if p.state.player.IsPaused || p.primaryStream == nil {
		p.prefetchTimer.Stop()
		return
	}

	untilTrackEnd := time.Duration(p.primaryStream.Media.Duration()-int32(p.player.PositionMs())) * time.Millisecond
	untilTrackEnd -= 30 * time.Second
	if untilTrackEnd < 10*time.Second {
		p.prefetchTimer.Reset(0)
		p.app.log.Tracef("prefetch as soon as possible")
	} else {
		p.prefetchTimer.Reset(untilTrackEnd)
		p.app.log.Tracef("scheduling prefetch in %.0fs", untilTrackEnd.Seconds())
	}
}

func (p *AppPlayer) emitMprisUpdate(playbackStatus mpris.PlaybackStatus) {
	// p.state, p.state.player, p.state.device, p.state.player.Options are assumed to always be non-nil here

	var trackUri *string
	var media *librespot.Media
	if p.state.player.Track != nil {
		trackUri = &p.state.player.Track.Uri
	}
	if p.primaryStream != nil {
		media = p.primaryStream.Media
	}

	p.app.mpris.EmitStateUpdate(
		mpris.MediaState{
			PlaybackStatus: playbackStatus,
			LoopStatus: mpris.GetLoopStatus(
				p.state.player.Options.RepeatingContext, p.state.player.Options.RepeatingTrack),
			Shuffle:    p.state.player.Options.ShufflingContext,
			Volume:     float64(p.state.device.Volume) / float64(player.MaxStateVolume),
			PositionMs: p.state.trackPosition(),
			Uri:        trackUri,
			Media:      media,
		},
	)
}

func (p *AppPlayer) handlePlayerEvent(ev *player.Event) {
	switch ev.Type {
	case player.EventTypePlay:
		p.state.player.IsPlaying = true
		p.state.setPaused(false)
		p.state.player.IsBuffering = false
		p.updateState()

		p.sess.Events().OnPlayerPlay(
			p.primaryStream,
			p.state.player.ContextUri,
			p.state.player.Options.ShufflingContext,
			p.state.player.PlayOrigin,
			p.state.player.Track,
			p.state.trackPosition(),
		)

		p.emitMprisUpdate(mpris.Playing)

		p.app.server.Emit(&ApiEvent{
			Type: ApiEventTypePlaying,
			Data: ApiEventDataPlaying{
				ContextUri: p.state.player.ContextUri,
				Uri:        p.state.player.Track.GetUri(),
				Resume:     false,
				PlayOrigin: p.state.playOrigin(),
			},
		})
	case player.EventTypeResume:
		p.state.player.IsPlaying = true
		p.state.setPaused(false)
		p.state.player.IsBuffering = false
		p.updateState()

		p.sess.Events().OnPlayerResume(p.primaryStream, p.state.trackPosition())

		p.emitMprisUpdate(mpris.Playing)

		p.app.server.Emit(&ApiEvent{
			Type: ApiEventTypePlaying,
			Data: ApiEventDataPlaying{
				ContextUri: p.state.player.ContextUri,
				Uri:        p.state.player.Track.GetUri(),
				Resume:     true,
				PlayOrigin: p.state.playOrigin(),
			},
		})
	case player.EventTypePause:
		p.state.player.IsPlaying = true
		p.state.setPaused(true)
		p.state.player.IsBuffering = false
		p.updateState()

		p.sess.Events().OnPlayerPause(
			p.primaryStream,
			p.state.player.ContextUri,
			p.state.player.Options.ShufflingContext,
			p.state.player.PlayOrigin,
			p.state.player.Track,
			p.state.trackPosition(),
		)

		p.emitMprisUpdate(mpris.Paused)

		p.app.server.Emit(&ApiEvent{
			Type: ApiEventTypePaused,
			Data: ApiEventDataPaused{
				ContextUri: p.state.player.ContextUri,
				Uri:        p.state.player.Track.GetUri(),
				PlayOrigin: p.state.playOrigin(),
			},
		})
	case player.EventTypeNotPlaying:
		p.sess.Events().OnPlayerEnd(p.primaryStream, p.state.trackPosition())

		// Played to the end: clear the resume point before advancing, so that
		// playing this episode again (repeat, or picking it from a show later)
		// starts it over instead of resuming a second before the end.
		p.reportResumeFinished(p.primaryStream)

		p.app.server.Emit(&ApiEvent{
			Type: ApiEventTypeNotPlaying,
			Data: ApiEventDataNotPlaying{
				ContextUri: p.state.player.ContextUri,
				Uri:        p.state.player.Track.GetUri(),
				PlayOrigin: p.state.playOrigin(),
			},
		})

		// A set_sleep_timer("end_of_track") is exactly this moment: the
		// current track has finished. Actually pause here instead of
		// advancing - this player has gapless/crossfade behavior, so the
		// underlying output can keep right on producing audio into whatever
		// is queued next regardless of whether the daemon "advances";
		// merely reporting paused state without calling pause() leaves the
		// speaker still playing while the app shows it as stopped. Reuses
		// the same call the duration-based timer already uses, which also
		// emits the normal EventTypePause follow-up (see above) that
		// reports paused/MPRIS state - no need to duplicate that here.
		if p.sleepAtEndOfTrack {
			p.sleepAtEndOfTrack = false
			p.state.player.SleepTimer = nil
			if err := p.pause(); err != nil {
				p.app.log.WithError(err).Warn("failed pausing playback for sleep timer")
			}
			return
		}

		p.advanceNext(false, false, 0, func(hasNextTrack bool, err error) {
			if err != nil {
				p.app.log.WithError(err).Error("failed advancing to next track")
			}

			// if no track to be played, just stop
			if !hasNextTrack {
				p.app.server.Emit(&ApiEvent{
					Type: ApiEventTypeStopped,
					Data: ApiEventDataStopped{
						PlayOrigin: p.state.playOrigin(),
					},
				})
				p.emitMprisUpdate(mpris.Stopped)
			}
		})
	case player.EventTypeStop:
		p.emitPlaybackError(playbackErrorStagePlayback, p.state.player.Track.GetUri(), ev.Err)
		p.app.server.Emit(&ApiEvent{
			Type: ApiEventTypeStopped,
			Data: ApiEventDataStopped{
				PlayOrigin: p.state.playOrigin(),
			},
		})
		p.emitMprisUpdate(mpris.Stopped)
	default:
		panic("unhandled player event")
	}
}

type skipToFunc func(*connectpb.ContextTrack) bool

// loadContext starts playing a context. The state that describes it is claimed
// here, so controllers see the new context immediately; resolving the context
// and walking it to the starting track runs on the loader lane, and the track
// it lands on is loaded once it has.
func (p *AppPlayer) loadContext(spotCtx *connectpb.Context, skipTo skipToFunc, paused, drop bool, then func(error)) {
	p.state.setPaused(paused)

	sessionId := make([]byte, 16)
	_, _ = rand.Read(sessionId)
	p.state.player.SessionId = base64.StdEncoding.EncodeToString(sessionId)

	p.state.player.ContextUri = spotCtx.Uri
	p.state.player.ContextUrl = spotCtx.Url
	p.state.player.Restrictions = spotCtx.Restrictions
	p.state.player.ContextRestrictions = spotCtx.Restrictions

	if spotCtx.Restrictions != nil {
		if len(spotCtx.Restrictions.DisallowTogglingShuffleReasons) > 0 {
			p.state.player.Options.ShufflingContext = false
		}
		if len(spotCtx.Restrictions.DisallowTogglingRepeatTrackReasons) > 0 {
			p.state.player.Options.RepeatingTrack = false
		}
		if len(spotCtx.Restrictions.DisallowTogglingRepeatContextReasons) > 0 {
			p.state.player.Options.RepeatingContext = false
		}
	}

	// The previous context's surroundings do not describe this one, and the new
	// track is not known until the context resolves. The stream that was
	// playing carries on until then and may still raise events, so nothing on
	// the loop may assume Track is set.
	p.state.clearTrack()
	p.state.player.PrevTracks = nil
	p.state.player.NextTracks = nil
	p.state.player.Index = nil
	p.state.player.ContextMetadata = contextMetadata(spotCtx.Metadata, nil)

	p.state.player.Timestamp = time.Now().UnixMilli()
	p.state.player.PositionAsOfTimestamp = 0
	p.state.player.IsPlaying = true
	p.state.player.IsBuffering = true
	p.state.player.PlaybackSpeed = 0
	p.updateState()
	p.emitQueue()

	shuffle := p.state.player.Options.ShufflingContext
	p.loadGen++

	// Starting a context leaves the queue alone, as the official clients do.
	// In a Jam it holds what the participants added, and the host starting a
	// playlist used to throw it away. A queued track that is playing has been
	// jumped away from, so it goes.
	var queued []*connectpb.ContextTrack
	if p.state.tracks != nil {
		queued = p.state.tracks.UpcomingQueue()
	}

	p.loader.submit(loaderJob{
		name:  "resolve " + spotCtx.Uri,
		class: classLoad,
		gen:   p.loadGen,
		run: func(ctx context.Context) loaderResult {
			list, snap, err := resolveContext(ctx, p.app.log, p.sess.Spclient(), spotCtx, skipTo, shuffle, queued)
			if err != nil {
				return loaderResult{
					err:    err,
					commit: func(_ *AppPlayer, err error) { then(err) },
				}
			}

			return loaderResult{
				commit: func(p *AppPlayer, err error) {
					p.state.tracks = list
					p.state.player.ContextMetadata = contextMetadata(spotCtx.Metadata, snap.Metadata)
					p.publishSnapshot(snap)
					p.scheduleContextMetaPrefetch(spotCtx.Uri)

					// skip forward if the track it landed on (or a run of them) is unplayable.
					p.loadCurrentTrackOrSkip(paused, drop, true, func(err error) {
						if err != nil {
							err = fmt.Errorf("failed loading current track (load context): %w", err)
						}
						then(err)
					})
				},
			}
		},
	})
}

// transferContext takes over playback from another device. The transfer itself
// is claimed by the caller before this is reached; resolving the context and
// finding the track being handed over runs on the loader lane.
//
// A continuation is a transfer of the track already playing (see
// transferContinues). It is not claimed up front: the session and the tracks
// around the stream are replaced once the context has resolved, and the stream
// itself is left alone.
func (p *AppPlayer) transferContext(transferState *connectpb.TransferState, sentBy string, paused, continuation bool) {
	spotCtx := transferState.CurrentSession.Context
	shuffle := transferState.Options.GetShufflingContext()
	current := transferState.Playback.CurrentTrack
	queue := transferState.Queue
	stream := p.primaryStream

	p.loadGen++

	// Whatever stops the transfer short also undoes its claim, or the device
	// goes on advertising a context it is not going to play. A continuation
	// claimed nothing, and what it failed to update is still playing.
	failed := func(err error) loaderResult {
		if continuation {
			return loaderResult{err: err}
		}
		return loaderResult{
			err:    err,
			commit: func(p *AppPlayer, _ error) { p.abandonTransfer() },
		}
	}

	p.loader.submit(loaderJob{
		name:  "transfer " + spotCtx.Uri,
		class: classLoad,
		gen:   p.loadGen,
		run: func(ctx context.Context) loaderResult {
			played := spotCtx
			var refusal error
			list, err := p.trackListFromContext(ctx, spotCtx)
			if err != nil {
				// A context the backend refuses still came with the track that
				// was playing in it, so that much can be played. A Jam's list is
				// the case seen in the field: it answers 403 to an account that
				// is not in that Jam, which includes every account once the Jam
				// has ended.
				var resolveErr *spclient.ContextResolveError
				if !errors.As(err, &resolveErr) || !resolveErr.IsAccessDenied() {
					return failed(fmt.Errorf("failed creating track list: %w", err))
				}

				refusal = err
				if played = trackOnlyContext(current); played == nil {
					return failed(fmt.Errorf("failed creating track list, and no track to fall back on: %w", err))
				}

				if list, err = p.trackListFromContext(ctx, played); err != nil {
					return failed(fmt.Errorf("failed creating track list for the transferred track: %w", err))
				}
			}

			// Seek to the transferred track, playing it ahead of the context if
			// it cannot be located. Without one to name, the context plays from
			// the top.
			//
			// A queued track is not in the context at all, and seeking to it
			// used to send the context back to its top once the queue was done,
			// replaying what had been played before it. While the queue plays,
			// the session's current uid names the context track that comes after
			// it, so the list is left on the one before that, and the queue added
			// below carries the track. With nothing before it, the queued track
			// is played ahead of the context, which comes to the same thing.
			if uid := transferState.CurrentSession.GetCurrentUid(); refusal == nil && uid != "" && playingQueuedTrack(queue, current) &&
				list.Seek(ctx, tracks.ContextTrackComparator(librespot.SpotifyIdTypeTrack, &connectpb.ContextTrack{Uid: uid})) == nil &&
				list.GoPrev() {
				p.app.log.Debugf("transfer plays a queued track, context resumes at %s", uid)
			} else if singleTrackContext(current) != nil {
				if err := list.TrySeekTo(ctx, current); err != nil {
					return failed(fmt.Errorf("failed seeking to track: %w", err))
				}
			} else if !list.GoStart(ctx) {
				// Left unpositioned, the list panics as soon as it is read. A
				// Jam's end sends exactly this: its list, and no track.
				return failed(fmt.Errorf("transferred context %s has no track to start from", spotCtx.Uri))
			}

			if err := list.ToggleShuffle(ctx, shuffle); err != nil {
				return failed(fmt.Errorf("failed shuffling context: %w", err))
			}

			for _, track := range queue.GetTracks() {
				list.AddToQueue(track)
			}
			list.SetPlayingQueue(queue.GetIsPlayingQueue())

			snap := list.Snapshot(ctx, nil)

			return loaderResult{
				commit: func(p *AppPlayer, err error) {
					if err != nil {
						return
					}

					// The stream can only have been replaced by a load, which would
					// have superseded this result, but check rather than keep
					// something that is no longer the transferred track.
					keep := continuation && p.primaryStream != nil && p.primaryStream == stream
					if continuation && !keep {
						// Loaded like any other transfer, so from where it says.
						p.app.log.Debugf("stream changed while resolving the transfer, loading it instead")
						p.state.player.Timestamp = transferState.Playback.GetTimestamp()
						p.state.player.PositionAsOfTimestamp = int64(transferState.Playback.GetPositionAsOfTimestamp())
						p.state.setPaused(paused)
					}
					if continuation {
						p.applyTransferSession(transferState, sentBy)
					}

					// The claim announced the context that was transferred. What
					// plays is the track alone, and that is what is reported,
					// the same as for a transfer that carried no context at all.
					if played != spotCtx {
						p.app.log.WithError(refusal).Warnf("context %s cannot be resolved, playing the transferred track only", spotCtx.Uri)

						p.state.player.ContextUri = played.Uri
						p.state.player.ContextUrl = ""
						p.state.player.ContextRestrictions = nil
					}

					p.state.queueID = highestQueueID(queue.GetTracks())
					p.state.tracks = list
					p.state.player.ContextMetadata = contextMetadata(played.Metadata, snap.Metadata)
					p.publishSnapshot(snap)
					p.scheduleContextMetaPrefetch(played.Uri)

					if keep {
						p.continuePlayback(transferState.Playback, paused)
						return
					}

					// skip forward if the transferred track is unplayable, so a
					// cast onto a refused track does not freeze the player.
					p.loadCurrentTrackOrSkip(paused, true, false, func(err error) {
						if err != nil {
							p.app.log.WithError(err).Warn("failed loading current track (transfer)")
						}
					})
				},
			}
		},
	})
}

// transferSeekTolerance is how far a continuation's position may be from the
// one this device reports before it is taken as a seek. Positions are
// extrapolated from the sending side's clock, so they are never exact.
const transferSeekTolerance = 3 * time.Second

// continuePlayback applies the playback of a transfer that carries on the
// playing track, to the stream already playing it. The tracks around it have
// just been replaced, so whatever was prefetched as the next one may not be any
// more. Only a real move is seeked to, and only a change of pause state is
// applied: either would otherwise interrupt the stream.
func (p *AppPlayer) continuePlayback(playback *connectpb.Playback, paused bool) {
	// publishSnapshot put a fresh track from the list in place of the playing
	// one, without what the media adds to it.
	enrichTrackMetadata(p.state.player.Track, p.primaryStream.Media)

	p.invalidateUpcoming()

	want := int64(playback.GetPositionAsOfTimestamp())
	if !playback.GetIsPaused() {
		if elapsed := time.Now().UnixMilli() - playback.GetTimestamp(); elapsed > 0 && elapsed < int64(10*time.Minute/time.Millisecond) {
			want += elapsed
		}
	}

	// Compared with the position this device last reported, extrapolated,
	// which is what the sender extrapolated from too. The decoder runs ahead of
	// what has been heard by however much the output buffers, so comparing with
	// it would take that lead for a seek.
	if abs(want-p.state.trackPosition()) > transferSeekTolerance.Milliseconds() {
		if err := p.seek(want); err != nil {
			p.app.log.WithError(err).Warn("failed seeking to the transferred position")
		}
	}

	p.state.player.IsPlaying = true
	p.state.player.IsBuffering = false

	var err error
	switch {
	case paused && !p.state.player.IsPaused:
		err = p.pause()
	case !paused && p.state.player.IsPaused:
		err = p.play()
	default:
		p.state.setPaused(paused)
		p.updateState()
		p.schedulePrefetchNext()
	}
	if err != nil {
		p.app.log.WithError(err).Warn("failed applying the transferred pause state")
	}
}

func abs(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

// abandonTransfer takes back the claim a transfer made, once it turns out there
// is nothing in it that can be played. The device is left idle but active, and
// keeps its session: it was handed to this account a moment ago, and whoever
// cast onto it can start something else straight away. That is why this is not
// stopPlayback, which hands a zeroconf session back.
func (p *AppPlayer) abandonTransfer() {
	// Anything still playing belongs to whatever came before the transfer, and
	// is not what the state is about to describe. Stopping it announces itself
	// through the player's stop event.
	if p.primaryStream != nil {
		p.prefetchGen++
		p.prefetchTimer.Stop()

		p.player.Stop()
		p.primaryStream = nil
		p.secondaryStream = nil
	} else {
		p.app.server.Emit(&ApiEvent{
			Type: ApiEventTypeStopped,
			Data: ApiEventDataStopped{
				PlayOrigin: p.state.playOrigin(),
			},
		})
		p.emitMprisUpdate(mpris.Stopped)
	}

	p.state.tracks = nil
	p.state.queueID = 0

	p.state.player.ContextUri = ""
	p.state.player.ContextUrl = ""
	p.state.player.ContextMetadata = nil
	p.state.player.ContextRestrictions = nil
	p.state.clearTrack()
	p.state.player.PrevTracks = nil
	p.state.player.NextTracks = nil
	p.state.player.Index = nil

	p.state.player.IsPlaying = false
	p.state.player.IsBuffering = false
	p.state.setPaused(false)
	p.state.player.Timestamp = time.Now().UnixMilli()
	p.state.player.PositionAsOfTimestamp = 0

	p.flushState()
	p.emitQueue()
}

// playingQueuedTrack reports whether a transfer hands over a queued track as
// the one playing: the queue says it is playing, and its head is that track.
func playingQueuedTrack(queue *connectpb.Queue, current *connectpb.ContextTrack) bool {
	if !queue.GetIsPlayingQueue() || len(queue.GetTracks()) == 0 || current == nil {
		return false
	}

	head := queue.GetTracks()[0]
	if head.GetUid() != "" && current.GetUid() != "" {
		return head.GetUid() == current.GetUid()
	}
	return tracks.ContextTrackComparator(librespot.SpotifyIdTypeTrack, current)(head)
}

// highestQueueID reports the largest "q<number>" uid in a transferred queue, so
// that ids handed out afterwards carry on from it rather than repeating. The
// official clients start again at 0, which duplicates ids across a transfer and
// makes reordering behave strangely.
func highestQueueID(queued []*connectpb.ContextTrack) uint64 {
	var highest uint64
	for _, track := range queued {
		if track.Uid == "" || track.Uid[0] != 'q' {
			continue
		}

		n, err := strconv.ParseUint(track.Uid[1:], 10, 64)
		if err != nil {
			continue
		}

		highest = max(highest, n)
	}
	return highest
}

// resolveContext resolves a context and walks it to the track playback should
// start from. Runs on the loader lane: the list it builds is not the daemon's
// until the result is applied.
func resolveContext(ctx context.Context, log librespot.Logger, sp *spclient.Spclient, spotCtx *connectpb.Context, skipTo skipToFunc, shuffle bool, queued []*connectpb.ContextTrack) (*tracks.List, *tracks.Snapshot, error) {
	list, err := tracks.NewTrackListFromContext(ctx, log, sp, spotCtx)
	if err != nil {
		return nil, nil, fmt.Errorf("failed creating track list: %w", err)
	}

	// Shuffling picks where to start, so with no track asked for it comes
	// first; with one, it is applied around the track that was asked for.
	if skipTo == nil {
		if err := list.ToggleShuffle(ctx, shuffle); err != nil {
			return nil, nil, fmt.Errorf("failed shuffling context: %w", err)
		}
		skipTo = func(*connectpb.ContextTrack) bool { return true }
	}

	if err := list.TrySeek(ctx, skipTo); err != nil {
		return nil, nil, fmt.Errorf("failed seeking to track: %w", err)
	}

	if err := list.ToggleShuffle(ctx, shuffle); err != nil {
		return nil, nil, fmt.Errorf("failed shuffling context: %w", err)
	}

	for _, track := range queued {
		list.AddToQueue(track)
	}

	return list, list.Snapshot(ctx, nil), nil
}

// isUnplayableMedia reports whether a load failed for a reason that skipping
// forward can get past: media the account may not play, media in no format the
// daemon supports, or a track whose audio key Spotify refused.
func isUnplayableMedia(err error) bool {
	var keyErr *audio.KeyProviderError
	return errors.Is(err, librespot.ErrMediaRestricted) ||
		errors.Is(err, librespot.ErrNoSupportedFormats) ||
		errors.As(err, &keyErr)
}

// loadCurrentTrackOrSkip loads the current track; if it is unplayable it
// advances forward to the first playable one instead of failing — so a
// transfer, cast or context load that lands on a refused track does not freeze
// the player. advanceNext walks a run of unplayable tracks, bounded.
func (p *AppPlayer) loadCurrentTrackOrSkip(paused, drop, resume bool, then func(error)) {
	uri := p.state.player.Track.GetUri()

	p.loadCurrentTrack(paused, drop, resume, 0, func(err error) {
		if err == nil || !isUnplayableMedia(err) {
			then(err)
			return
		}

		p.app.log.WithError(err).Warnf("current track unplayable, skipping forward: %s", uri)
		p.advanceNext(true, drop, 0, func(_ bool, err error) {
			if err != nil {
				then(fmt.Errorf("failed advancing past unplayable track: %w", err))
				return
			}
			then(nil)
		})
	})
}

// loadCurrentTrack starts playing whatever the state points at. Only the
// bookkeeping happens here: fetching the media runs on the loader lane, and then
// is called back on the player loop once it has, with whatever went wrong.
//
// The fetch is held back by delay, during which a newer load drops it unstarted.
// Once started it cannot be recalled: the audio key request goes out before the
// fetch can be cancelled, and a burst of those is what gets the daemon rate
// limited.
func (p *AppPlayer) loadCurrentTrack(paused, drop, resume bool, delay time.Duration, then func(error)) {
	if p.primaryStream != nil {
		unloadPosition := p.player.PositionMs()
		p.sess.Events().OnPrimaryStreamUnload(p.primaryStream, unloadPosition)

		// Whatever replaces this stream, the listener stopped here: remember
		// the spot before losing track of the outgoing episode.
		p.reportResumePosition(p.primaryStream, unloadPosition)

		p.primaryStream = nil
	}

	spotId, err := librespot.SpotifyIdFromUri(p.state.player.Track.GetUri())
	if err != nil {
		then(fmt.Errorf("failed parsing uri: %w", err))
		return
	} else if spotId.Type() != librespot.SpotifyIdTypeTrack && spotId.Type() != librespot.SpotifyIdTypeEpisode {
		then(fmt.Errorf("unsupported spotify type: %s", spotId.Type()))
		return
	}

	trackPosition := p.state.trackPosition()
	p.app.log.WithField("uri", spotId.Uri()).
		Debugf("loading %s (paused: %t, position: %dms)", spotId.Type(), paused, trackPosition)

	// Whether the track starts at its very beginning. Sampled before updateTimestamp,
	// which folds the time elapsed since the last update back into the declared position.
	fromStart := p.state.player.PositionAsOfTimestamp == 0

	p.state.updateTimestamp()
	p.state.player.IsPlaying = true
	p.state.player.IsBuffering = true
	p.state.player.IsPaused = paused
	p.state.player.PlaybackSpeed = 0 // not progressing while buffering
	p.updateState()

	// Announced per load rather than per fetch: a burst of skips moves the
	// pointer on every press, and every stop it settles on is reported even
	// though only the last one is fetched.
	p.app.server.Emit(&ApiEvent{
		Type: ApiEventTypeWillPlay,
		Data: ApiEventDataWillPlay{
			ContextUri: p.state.player.ContextUri,
			Uri:        spotId.Uri(),
			PlayOrigin: p.state.playOrigin(),
		},
	})

	// This load supersedes any older one, and anything prefetched for it.
	p.loadGen++
	p.prefetchGen++

	var prefetchedStream *player.Stream
	var prefetchedSource librespot.AudioSource
	if p.secondaryStream != nil && p.secondaryStream.Is(*spotId) {
		prefetchedStream = p.secondaryStream
		// Whatever the player was handed as the secondary, including any
		// narration already wrapped around it. Re-wrapping would build a second
		// source for the same track, and the player would treat it as a new one
		// and restart the transition.
		prefetchedSource = p.secondarySource
		p.secondaryStream = nil
		p.secondarySource = nil
	} else {
		// The prefetched stream (if any) is not the track being loaded: clear
		// it from the player too, so an upcoming track change cannot switch
		// or fade into a stale stream.
		p.clearUpcoming()
	}

	// Reaching a track by jumping straight to it gets the jump line, which is
	// worded for having moved deliberately rather than arrived in turn.
	introPrefix := narrationIntroPrefix
	if p.narrationJumped {
		introPrefix = narrationJumpPrefix
	}
	p.narrationJumped = false

	metadata := maps.Clone(p.state.player.Track.GetMetadata())
	p.loadInFlight = true

	var notBefore time.Time
	if delay > 0 {
		notBefore = time.Now().Add(delay)
		p.app.log.WithField("uri", spotId.Uri()).Debugf("holding load for %s", delay)
	}

	p.loader.submit(loaderJob{
		name:      "load " + spotId.Uri(),
		class:     classLoad,
		gen:       p.loadGen,
		notBefore: notBefore,
		run: func(ctx context.Context) loaderResult {
			position, startsAtZero := trackPosition, fromStart
			if resume {
				if resumed, ok := p.lookupResumePosition(ctx, *spotId); ok {
					position, startsAtZero = resumed, false
				}
			}

			stream, streamGen, err := p.fetchTrack(ctx, *spotId, fetchTrackOpts{
				position:         position,
				fromStart:        startsAtZero,
				paused:           paused,
				drop:             drop,
				introPrefix:      introPrefix,
				metadata:         metadata,
				prefetchedStream: prefetchedStream,
				prefetchedSource: prefetchedSource,
			})
			if err != nil {
				return loaderResult{
					err: err,
					commit: func(p *AppPlayer, err error) {
						p.emitPlaybackError(playbackErrorStageLoad, spotId.Uri(), err)
						then(err)
					},
				}
			}

			// Report where the stream actually starts, which is not what was
			// asked for when that was past the end of the track.
			position = player.StartPosition(position, int64(stream.Media.Duration()))

			// fetchTrack has already handed the source to the player, so there
			// is nothing here to close: the next load replaces it, and closing
			// it now could close a stream still being read. If this result is
			// thrown away because playback was stopped, though, no next load is
			// coming, and the player has to be told again. discard runs on the
			// player loop, so it can see whether that is the case.
			return loaderResult{
				discard: func() {
					if !p.loadInFlight && p.primaryStream == nil {
						p.player.Stop()
					}
				},
				commit: func(p *AppPlayer, err error) {
					p.forgetReplacedStreamEvents(streamGen)
					p.commitLoad(stream, spotId.Uri(), paused, position, prefetchedStream != nil)
					then(err)
				},
			}
		},
	})
}

type fetchTrackOpts struct {
	position         int64
	fromStart        bool
	paused           bool
	drop             bool
	introPrefix      string
	metadata         map[string]string
	prefetchedStream *player.Stream
	prefetchedSource librespot.AudioSource
}

// fetchTrack builds the stream for a track and hands it to the player. Runs on
// the loader lane, so it touches nothing the player loop owns.
// The stream generation it returns identifies the events the player will raise
// for what it handed over, so that the ones held for the outgoing stream can be
// told apart from them.
func (p *AppPlayer) fetchTrack(ctx context.Context, spotId librespot.SpotifyId, opts fetchTrackOpts) (*player.Stream, uint64, error) {
	log := p.app.log.WithField("uri", spotId.Uri())

	stream := opts.prefetchedStream
	if stream == nil {
		var err error
		if stream, err = p.player.NewStream(ctx, p.app.client, spotId, p.app.cfg.Bitrate, opts.position); err != nil {
			return nil, 0, fmt.Errorf("failed creating stream for %s: %w", spotId, err)
		}
	} else if !opts.fromStart {
		// A prefetched stream was created at position zero, so a non-zero start
		// position (an episode's resume point, or a transfer) has to be applied
		// here unless the stream is declared to start from zero: seeking a few
		// milliseconds in rewinds a stream the output is already playing.
		seekTo := player.StartPosition(opts.position, int64(stream.Media.Duration()))
		if err := stream.Source.SetPositionMs(seekTo); err != nil {
			return nil, 0, fmt.Errorf("failed seeking prefetched stream for %s: %w", spotId, err)
		}
	}

	// A DJ context asks for the DJ to talk around some of its tracks. Only from
	// the start: resuming mid-track, or seeking, should not replay the lead-in.
	var skipped string
	if !opts.fromStart {
		skipped = ", skipped: starting mid-track"
	}

	if available := narrationKinds(opts.metadata); len(available) == 0 {
		log.Debugf("track has no narration")
	} else {
		log.Debugf("track has narration: %s (playing %s%s)", strings.Join(available, ", "),
			narrationPlan(opts.metadata, opts.introPrefix), skipped)
	}

	source := stream.Source
	switch {
	case !opts.fromStart:
		// Mid-track: the bare stream, even if a narrated one was prefetched.
	case opts.prefetchedSource != nil:
		// Already narrated while prefetching, and already playing: keep the very
		// same source so the player sees this load as acknowledging the
		// transition it has made rather than as a new track.
		source = opts.prefetchedSource
	default:
		source = p.narrate(ctx, opts.metadata, spotId.Uri(), source, opts.introPrefix)
	}

	if err := p.player.SetPrimaryStream(source, opts.paused, opts.drop); err != nil {
		return nil, 0, fmt.Errorf("failed setting stream for %s: %w", spotId, err)
	}
	streamGen := p.player.StreamGen()

	p.sess.Events().PostPrimaryStreamLoad(stream, opts.paused)

	return stream, streamGen, nil
}

// commitLoad reports the track the player is now on. Runs on the player loop.
func (p *AppPlayer) commitLoad(stream *player.Stream, uri string, paused bool, trackPosition int64, prefetched bool) {
	p.primaryStream = stream

	// A play or pause that arrived while this was loading asked for a state the
	// stream was not loaded in, so apply it now.
	if p.state.player.IsPaused != paused {
		paused = p.state.player.IsPaused

		var err error
		if paused {
			err = p.player.Pause()
		} else {
			err = p.player.Play()
		}
		if err != nil {
			p.app.log.WithError(err).Warn("failed applying playback state requested during the load")
		}
	}

	p.app.log.WithField("uri", uri).
		Infof("loaded %s %s (paused: %t, position: %dms, duration: %dms, prefetched: %t)",
			stream.RequestedId.Type(), strconv.QuoteToGraphic(stream.Media.Name()), paused,
			trackPosition, stream.Media.Duration(), prefetched)

	// Now that the media is known, publish what controllers need to draw the
	// track. This has to happen after the assignments above, which replace
	// Track wholesale with a fresh ProvidedTrack from the track list.
	enrichTrackMetadata(p.state.player.Track, stream.Media)
	p.app.metaCache.putStream(uri, stream.Media)
	p.emitQueue()

	p.state.player.Timestamp = time.Now().UnixMilli()
	p.state.player.PositionAsOfTimestamp = trackPosition
	p.state.player.PlaybackId = hex.EncodeToString(stream.PlaybackId)
	p.state.player.Duration = int64(stream.Media.Duration())
	p.state.player.IsPlaying = true
	p.state.player.IsBuffering = false
	p.state.setPaused(paused) // update IsPaused and PlaybackSpeed
	p.updateState()
	p.schedulePrefetchNext()

	p.app.server.Emit(&ApiEvent{
		Type: ApiEventTypeMetadata,
		Data: ApiEventDataMetadata(*p.newApiResponseStatusTrack(stream, trackPosition)),
	})
}

// setModes merges modes into the player options. A Jam is switched on and off
// this way: social-connect sends set_options carrying nothing but
// {"modes":{"jam":"on"}} when one starts on this device, and "off" when it
// ends. Without this the options kept whatever the last transfer said, and the
// device went on reporting the Jam after it had ended.
func (p *AppPlayer) setModes(modes map[string]string) {
	if len(modes) == 0 {
		return
	}

	if p.state.player.Options == nil {
		p.state.player.Options = &connectpb.ContextPlayerOptions{}
	}
	if p.state.player.Options.Modes == nil {
		p.state.player.Options.Modes = make(map[string]string, len(modes))
	}

	var changed bool
	for mode, value := range modes {
		if p.state.player.Options.Modes[mode] != value {
			p.state.player.Options.Modes[mode] = value
			changed = true
		}
	}

	if changed {
		p.updateState()
	}
}

func (p *AppPlayer) setOptions(repeatingContext *bool, repeatingTrack *bool, shufflingContext *bool) {
	var requiresUpdate bool
	if repeatingContext != nil && *repeatingContext != p.state.player.Options.RepeatingContext {
		p.state.player.Options.RepeatingContext = *repeatingContext

		p.app.server.Emit(&ApiEvent{
			Type: ApiEventTypeRepeatContext,
			Data: ApiEventDataRepeatContext{
				Value: *repeatingContext,
			},
		})

		requiresUpdate = true
	}

	if repeatingTrack != nil && *repeatingTrack != p.state.player.Options.RepeatingTrack {
		p.state.player.Options.RepeatingTrack = *repeatingTrack

		p.app.server.Emit(&ApiEvent{
			Type: ApiEventTypeRepeatTrack,
			Data: ApiEventDataRepeatTrack{
				Value: *repeatingTrack,
			},
		})

		requiresUpdate = true
	}

	if p.state.tracks != nil && shufflingContext != nil && *shufflingContext != p.state.player.Options.ShufflingContext {
		shuffle := *shufflingContext

		// Reported straight away: this is what the shuffle button binds to, and
		// reordering the context can take a walk of every page. Reverted below
		// if that walk fails.
		p.state.player.Options.ShufflingContext = shuffle
		p.app.server.Emit(&ApiEvent{
			Type: ApiEventTypeShuffleContext,
			Data: ApiEventDataShuffleContext{
				Value: shuffle,
			},
		})

		p.listJob("shuffle context", classMutate, nil,
			func(ctx context.Context, list *tracks.List) error {
				return list.ToggleShuffle(ctx, shuffle)
			},
			func(p *AppPlayer, snap *tracks.Snapshot, err error) {
				if err != nil {
					p.app.log.WithError(err).Errorf("failed toggling shuffle context (value: %t)", shuffle)
					p.state.player.Options.ShufflingContext = !shuffle
					p.updateState()
					return
				}

				p.publishSnapshot(snap)
				p.invalidateUpcoming()
				p.schedulePrefetchNext()
				p.updateState()
			})

		requiresUpdate = true
	}

	if requiresUpdate {
		// Repeat/shuffle changes alter which track comes next; a stream
		// prefetched under the old plan must not be switched or faded into.
		p.invalidateUpcoming()
		p.schedulePrefetchNext()

		p.updateState()
	}
}

func (p *AppPlayer) addToQueue(track *connectpb.ContextTrack) {
	if p.state.tracks == nil {
		p.app.log.Warnf("cannot add to queue without a context")
		return
	}

	if track.Uid == "" {
		// The uid always seems unset, so we have to set one manually.
		p.state.queueID++
		track.Uid = fmt.Sprintf("q%d", p.state.queueID)
	}

	p.listJob("add to queue", classMutate, nil,
		func(_ context.Context, list *tracks.List) error {
			list.AddToQueue(track)
			return nil
		},
		func(p *AppPlayer, snap *tracks.Snapshot, err error) {
			if err != nil {
				p.app.log.WithError(err).Warn("failed adding to queue")
				return
			}

			p.publishUpcoming(snap)

			// The queued track plays next: a stream prefetched under the old
			// plan must not be switched or faded into.
			p.invalidateUpcoming()
			p.schedulePrefetchNext()
			p.updateState()
		})
}

func (p *AppPlayer) setQueue(prev []*connectpb.ContextTrack, next []*connectpb.ContextTrack) {
	if p.state.tracks == nil {
		p.app.log.Warnf("cannot set queue without a context")
		return
	}

	p.listJob("set queue", classMutate, next,
		func(_ context.Context, list *tracks.List) error {
			list.SetQueue(prev, next)
			return nil
		},
		func(p *AppPlayer, snap *tracks.Snapshot, err error) {
			if err != nil {
				p.app.log.WithError(err).Warn("failed setting queue")
				return
			}

			p.publishUpcoming(snap)

			// The upcoming track may have changed: a stream prefetched under
			// the old plan must not be switched or faded into.
			p.invalidateUpcoming()
			p.schedulePrefetchNext()
			p.updateState()
		})
}

func (p *AppPlayer) play() error {
	if p.primaryStream == nil {
		// Asked for during a load: record it so the track starts playing when
		// it lands, rather than losing the command.
		if p.loadInFlight {
			p.state.setPaused(false)
			p.updateState()
			return nil
		}

		return fmt.Errorf("no primary stream")
	}

	// seek before play to ensure we are at the correct stream position
	seekPos := p.state.trackPosition()
	seekPos = max(0, min(seekPos, int64(p.primaryStream.Media.Duration())))
	if err := p.player.SeekMs(seekPos); err != nil {
		err = fmt.Errorf("failed seeking before play: %w", err)
		p.emitPlaybackError(playbackErrorStageResume, p.state.player.Track.GetUri(), err)
		return err
	}

	// Resuming opens the output again, which fails when another program holds
	// the device. Nothing else tells API clients that the resume didn't happen.
	if err := p.player.Play(); err != nil {
		err = fmt.Errorf("failed starting playback: %w", err)
		p.emitPlaybackError(playbackErrorStageResume, p.state.player.Track.GetUri(), err)
		return err
	}

	streamPos := p.player.PositionMs()
	p.app.log.Debugf("resume track at %dms", streamPos)

	p.state.player.Timestamp = time.Now().UnixMilli()
	p.state.player.PositionAsOfTimestamp = streamPos
	p.state.setPaused(false)
	p.updateState()
	p.schedulePrefetchNext()

	return nil
}

func (p *AppPlayer) pause() error {
	if p.primaryStream == nil {
		// See play: a pause during a load is applied when the load lands.
		if p.loadInFlight {
			p.state.setPaused(true)
			p.updateState()
			return nil
		}

		return fmt.Errorf("no primary stream")
	}

	streamPos := p.player.PositionMs()
	p.app.log.Debugf("pause track at %dms", streamPos)

	if err := p.player.Pause(); err != nil {
		return fmt.Errorf("failed pausing playback: %w", err)
	}

	// Pausing is the usual way of stopping mid-episode, so this is the report
	// that matters most for picking the episode back up elsewhere.
	p.reportResumePosition(p.primaryStream, streamPos)

	p.state.player.Timestamp = time.Now().UnixMilli()
	p.state.player.PositionAsOfTimestamp = streamPos
	p.state.setPaused(true)
	p.updateState()
	p.schedulePrefetchNext()

	return nil
}

func (p *AppPlayer) seek(position int64) error {
	if p.primaryStream == nil {
		return fmt.Errorf("no primary stream")
	}

	oldPosition := p.player.PositionMs()
	position = max(0, min(position, int64(p.primaryStream.Media.Duration())))

	p.app.log.Debugf("seek track to %dms", position)
	if err := p.player.SeekMs(position); err != nil {
		return err
	}

	p.state.player.Timestamp = time.Now().UnixMilli()
	p.state.player.PositionAsOfTimestamp = position
	p.updateState()
	p.schedulePrefetchNext()

	p.sess.Events().OnPlayerSeek(p.primaryStream, oldPosition, position)

	p.app.mpris.EmitSeekUpdate(
		mpris.SeekState{
			PositionMs: position,
		},
	)

	p.app.server.Emit(&ApiEvent{
		Type: ApiEventTypeSeek,
		Data: ApiEventDataSeek{
			ContextUri: p.state.player.ContextUri,
			Uri:        p.state.player.Track.GetUri(),
			Position:   int(position),
			Duration:   int(p.primaryStream.Media.Duration()),
			PlayOrigin: p.state.playOrigin(),
		},
	})

	return nil
}

// skipDelay decides how long the load a skip ends in may wait: nothing for a
// press on its own, the debounce window for one that follows another within
// it. The first press of a burst loads at once, so a lone skip behaves as it
// always has; each later one is held back long enough for the next press to
// drop it.
func skipDelay(debounce time.Duration, now, lastSkip time.Time) time.Duration {
	if debounce > 0 && now.Sub(lastSkip) < debounce {
		return debounce
	}
	return 0
}

// noteSkip records a next or prev press and reports how long the load it ends
// in may wait.
func (p *AppPlayer) noteSkip() time.Duration {
	now := time.Now()
	delay := skipDelay(p.app.cfg.SkipDebounce, now, p.lastSkipAt)
	p.lastSkipAt = now
	return delay
}

func (p *AppPlayer) skipPrev(allowSeeking bool) error {
	// The position read here belongs to the stream on its way out while a load
	// is outstanding: a second press means the track before it, not a restart.
	if allowSeeking && !p.loadInFlight && p.player.PositionMs() > 3000 {
		return p.seek(0)
	}

	p.sess.Events().OnPlayerSkipBackward(p.primaryStream, p.player.PositionMs())

	if p.state.tracks == nil {
		return nil
	}

	p.app.log.Debug("skip previous track")
	delay := p.noteSkip()
	p.loadGen++

	p.listJob("skip previous", classNav, nil,
		func(_ context.Context, list *tracks.List) error {
			list.GoPrev()
			return nil
		},
		func(p *AppPlayer, snap *tracks.Snapshot, err error) {
			if err != nil {
				p.app.log.WithError(err).Warn("failed skipping to previous track")
				return
			}

			p.publishSnapshot(snap)
			p.state.player.Timestamp = time.Now().UnixMilli()
			p.state.player.PositionAsOfTimestamp = 0

			p.loadCurrentTrack(p.state.player.IsPaused, true, true, delay, func(err error) {
				if err != nil {
					p.app.log.WithError(err).Warn("failed loading current track (skip prev)")
				}
			})
		})

	return nil
}

func (p *AppPlayer) skipNext(track *connectpb.ContextTrack) error {
	p.sess.Events().OnPlayerSkipForward(p.primaryStream, p.player.PositionMs(), track != nil)

	delay := p.noteSkip()

	if track == nil {
		p.advanceNext(true, true, delay, func(hasNextTrack bool, err error) {
			if err != nil {
				p.app.log.WithError(err).Warn("failed skipping to next track")
			}

			// if no track to be played, just stop
			if !hasNextTrack {
				p.app.server.Emit(&ApiEvent{
					Type: ApiEventTypeStopped,
					Data: ApiEventDataStopped{
						PlayOrigin: p.state.playOrigin(),
					},
				})
			}
		})

		return nil
	}

	// Checked before the counter moves: with no list to seek in there is no
	// load to replace whatever is in flight, so superseding it would leave the
	// player waiting on a landing that never comes.
	if p.state.tracks == nil {
		return fmt.Errorf("cannot skip to %s: %w", track.GetUri(), ErrNoContext)
	}

	// Skipping straight to a chosen track is a jump, so the DJ introduces it
	// with its jump line rather than the one for arriving in sequence.
	p.narrationJumped = true
	p.loadGen++

	p.listJob("skip to "+track.GetUri(), classLoad, nil,
		func(ctx context.Context, list *tracks.List) error {
			return list.TrySeekTo(ctx, track)
		},
		func(p *AppPlayer, snap *tracks.Snapshot, err error) {
			if err != nil {
				p.narrationJumped = false
				p.app.log.WithError(err).Warn("failed skipping to track")
				return
			}

			p.publishSnapshot(snap)
			p.state.player.Timestamp = time.Now().UnixMilli()
			p.state.player.PositionAsOfTimestamp = 0

			p.loadCurrentTrack(p.state.player.IsPaused, true, true, delay, func(err error) {
				if err != nil {
					p.app.log.WithError(err).Warn("failed loading current track (skip next)")
				}
			})
		})

	return nil
}

// maxConsecutiveUnplayableSkips caps how many refused/restricted tracks advanceNext will skip
// past in a row before stopping, so a fully-gated context can't loop forever.
const maxConsecutiveUnplayableSkips = 50

// advanceNext moves to the next track and starts it, reporting through then
// whether there was one. A run of unplayable tracks is walked forward, bounded
// by maxConsecutiveUnplayableSkips so a fully gated context cannot loop forever.
// delay holds back the load it ends in, see loadCurrentTrack.
func (p *AppPlayer) advanceNext(forceNext, drop bool, delay time.Duration, then func(hasNextTrack bool, err error)) {
	if p.state.tracks == nil {
		p.advanceTo(false, nil, drop, delay, then)
		return
	}

	// Repeat-track means the next thing to play is this same track: nothing to
	// navigate, and so no walk of the context either.
	if !forceNext && p.state.player.Options.RepeatingTrack {
		p.state.player.IsPaused = false
		p.advanceTo(true, nil, drop, delay, then)
		return
	}

	repeatingContext := p.state.player.Options.RepeatingContext
	p.loadGen++

	var hasNextTrack bool
	var seed []string
	p.listJob("advance", classNav, nil,
		func(ctx context.Context, list *tracks.List) error {
			hasNextTrack = list.GoNext(ctx)

			// if we could not get the next track we probably ended the context
			if !hasNextTrack {
				// if repeating is disabled move to the first track, but do not start it
				hasNextTrack = list.GoStart(ctx) && repeatingContext
			}

			// Running out of context means autoplay is next, and it is seeded
			// with what was recently played. Gathered here because the list is
			// only reachable from this side.
			if !hasNextTrack {
				for _, track := range list.AllTracks(maxAutoplaySeedTracks) {
					seed = append(seed, track.Uri)
				}
			}

			return nil
		},
		func(p *AppPlayer, snap *tracks.Snapshot, err error) {
			if err != nil {
				then(false, err)
				return
			}

			p.state.player.IsPaused = !hasNextTrack
			p.publishSnapshot(snap)
			p.advanceTo(hasNextTrack, seed, drop, delay, then)
		})
}

// advanceTo starts whatever advanceNext settled on, or hands over to autoplay
// when the context has run out.
func (p *AppPlayer) advanceTo(hasNextTrack bool, seed []string, drop bool, delay time.Duration, then func(hasNextTrack bool, err error)) {
	uri := p.state.player.Track.GetUri()

	p.state.player.Timestamp = time.Now().UnixMilli()
	p.state.player.PositionAsOfTimestamp = 0

	if !hasNextTrack && !p.app.cfg.DisableAutoplay {
		if autoplayUri, ok := autoplayContextUri(p.state.player.ContextUri, seed); ok {
			if autoplayUri != p.state.player.ContextUri {
				p.app.log.Infof("station %s ran out, carrying on from %s", p.state.player.ContextUri, autoplayUri)
			}
			p.startAutoplay(autoplayUri, seed, drop, then)
			return
		}
	}

	if !hasNextTrack {
		p.state.player.IsPlaying = false
		p.state.player.IsPaused = false
		p.state.player.IsBuffering = false
	}

	// BAND-AID: Spotify makes a per-track, context-dependent decision on granting the legacy
	// AES audio key. License-gated tracks are refused (AesKeyError, e.g. code 1) in ordinary
	// playlist playback — even though they play on official clients, which establish a licensed
	// context. We cannot decrypt a refused track, so skip it instead of freezing the player.
	// Remove once proper key licensing (PlayPlay) is implemented — tracked separately.
	p.loadCurrentTrack(!hasNextTrack, drop, true, delay, func(err error) {
		if err == nil {
			p.consecutiveUnplayableSkips = 0
			p.consecutiveKeyRefusals = 0
			then(hasNextTrack, nil)
			return
		}

		if !isUnplayableMedia(err) {
			p.consecutiveUnplayableSkips = 0
			p.consecutiveKeyRefusals = 0
			then(false, fmt.Errorf("failed loading current track (advance to %s): %w", uri, err))
			return
		}

		var backoff time.Duration
		var keyErr *audio.KeyProviderError
		if errors.As(err, &keyErr) {
			p.consecutiveKeyRefusals++
			backoff = keyRefusalBackoff(p.consecutiveKeyRefusals)
			p.app.log.WithError(err).Warnf("skipping track: Spotify refused the audio key (code %d) for this playback context: %s", keyErr.Code, uri)
			if backoff > 0 {
				p.app.log.Infof("%d audio keys refused in a row, waiting %s before the next track", p.consecutiveKeyRefusals, backoff)
			}
		} else {
			p.consecutiveKeyRefusals = 0
			p.app.log.WithError(err).Infof("skipping unplayable media: %s", uri)
		}

		// Walk forward through a run of unplayable tracks (a context whose first — or several —
		// tracks are refused), bounded so a fully gated or RepeatingContext context advances to
		// the first playable track instead of freezing, and can never recurse forever.
		p.consecutiveUnplayableSkips++
		if p.consecutiveUnplayableSkips > maxConsecutiveUnplayableSkips {
			p.app.log.WithError(err).Warnf("stopping after %d consecutive unplayable tracks", p.consecutiveUnplayableSkips)
			p.consecutiveUnplayableSkips = 0
			then(false, err)
			return
		}

		p.advanceNext(true, drop, backoff, then)
	})
}

// A track or two whose key is refused is ordinary: Spotify gates some tracks
// per context. A long run of refusals is Spotify throttling the account, and
// asking for the next key at once only keeps it throttled. So past
// keyRefusalsBeforeBackoff refusals in a row, the next load waits, starting at
// keyRefusalBackoffBase and doubling up to keyRefusalBackoffMax. A skip made
// meanwhile still replaces the waiting load at once.
const (
	keyRefusalsBeforeBackoff = 2
	keyRefusalBackoffBase    = time.Second
	keyRefusalBackoffMax     = 16 * time.Second
)

// keyRefusalBackoff reports how long to wait before loading the next track
// after refused audio keys in a row.
func keyRefusalBackoff(refusals int) time.Duration {
	n := refusals - keyRefusalsBeforeBackoff
	if n <= 0 {
		return 0
	}
	if n > 5 {
		return keyRefusalBackoffMax
	}
	return min(keyRefusalBackoffBase<<(n-1), keyRefusalBackoffMax)
}

// autoplayContextUri names the context autoplay is asked to carry on from once
// contextUri has run out, given the recently played tracks (oldest first), and
// says false when nothing should follow.
//
// A context carries on from itself. A station cannot: Spotify answers 204 to
// autoplay for a station, and it never serves a station past its second page
// (the third page's url points at radio-router, which answers 404), so every
// station ends after 100 tracks. It carries on from its last played track
// instead, which Spotify answers with a new station of mostly unheard tracks,
// the recent ones being left out.
func autoplayContextUri(contextUri string, recent []string) (string, bool) {
	if !strings.HasPrefix(contextUri, "spotify:station:") {
		return contextUri, true
	}

	if len(recent) == 0 {
		return "", false
	}

	last := recent[len(recent)-1]
	if !strings.HasPrefix(last, "spotify:track:") {
		return "", false
	}

	return last, true
}

// startAutoplay resolves a station to carry on from contextUri with once the
// context has run out, and starts playing it.
func (p *AppPlayer) startAutoplay(contextUri string, prevTrackUris []string, drop bool, then func(bool, error)) {
	p.state.player.Suppressions = &connectpb.Suppressions{}

	if len(prevTrackUris) == 0 {
		p.app.log.Warnf("cannot resolve autoplay station because there are no previous tracks in context %s", p.state.player.ContextUri)
		then(false, nil)
		return
	}

	p.app.log.Debugf("resolving autoplay station from %s for %d tracks", contextUri, len(prevTrackUris))

	p.loadGen++
	p.loader.submit(loaderJob{
		name:  "resolve station for " + contextUri,
		class: classLoad,
		gen:   p.loadGen,
		run: func(ctx context.Context) loaderResult {
			spotCtx, err := p.sess.Spclient().ContextResolveAutoplay(ctx, &playerpb.AutoplayContextRequest{
				ContextUri:     proto.String(contextUri),
				RecentTrackUri: prevTrackUris,
			})
			if err != nil {
				return loaderResult{
					err: fmt.Errorf("failed resolving station for %s: %w", contextUri, err),
					// Running out of context is not a failure to report upwards:
					// there is simply nothing more to play.
					commit: func(_ *AppPlayer, _ error) { then(false, nil) },
				}
			}

			return loaderResult{commit: func(p *AppPlayer, err error) {
				if err != nil {
					then(false, nil)
					return
				}

				p.app.log.Debugf("resolved autoplay station: %s", spotCtx.Uri)
				p.loadContext(spotCtx, func(_ *connectpb.ContextTrack) bool { return true }, false, drop, func(err error) {
					if err != nil {
						p.app.log.WithError(err).Warnf("failed loading station for %s", contextUri)
						then(false, nil)
						return
					}
					then(true, nil)
				})
			}}
		},
	})
}

// apiVolume is the session's volume in the API's range, 0..volume_steps.
func (p *AppPlayer) apiVolume() uint32 {
	return p.app.volumeSteps(p.state.device.Volume)
}

// volumeSteps converts a volume in the range 0..player.MaxStateVolume to the
// API's range, 0..volume_steps.
func (app *App) volumeSteps(volume uint32) uint32 {
	return uint32(math.Round(float64(volume*app.cfg.VolumeSteps) / player.MaxStateVolume))
}

// Set the player volume to the new volume, also notifies about the change.
func (p *AppPlayer) updateVolume(newVal uint32) {
	if newVal > player.MaxStateVolume {
		newVal = player.MaxStateVolume
	} else if newVal < 0 {
		newVal = 0
	}

	p.app.log.Debugf("update volume requested to %d/%d", newVal, player.MaxStateVolume)
	p.player.SetVolume(newVal)
	p.app.setVolume(newVal)

	// Replace whatever is already queued. The mixer writes to this channel too,
	// so the send has to tolerate losing the race for the freed slot: this
	// player loop is the only reader, and blocking here would deadlock it.
	select {
	case <-p.volumeUpdate:
	default:
	}

	select {
	case p.volumeUpdate <- float32(newVal) / player.MaxStateVolume:
	default:
	}
}

// setVolume records newVal, in the range 0..player.MaxStateVolume, as the
// volume that outlives sessions, and saves it.
func (app *App) setVolume(newVal uint32) {
	app.stateMu.Lock()
	app.volume = &newVal
	app.state.LastVolume = &newVal
	app.stateMu.Unlock()
	app.requestPersist()
}

// setVolumeWithoutSession takes a volume set through the API while there is no
// session, so that the next one starts from it.
func (app *App) setVolumeWithoutSession(data ApiSetVolume) {
	newVal := app.volumeFromApi(data, app.sessionVolume())
	app.log.Debugf("volume set to %d/%d without a session", newVal, player.MaxStateVolume)
	app.setVolume(newVal)
}

// volumeWithoutSession answers a volume request while there is no session with
// the volume the next one starts from.
func (app *App) volumeWithoutSession() *ApiVolume {
	return &ApiVolume{Max: app.cfg.VolumeSteps, Value: app.volumeSteps(app.sessionVolume())}
}

// sessionVolume is the volume a session starts at when the volume is external:
// the last one set while this process runs, else the one saved by an earlier
// run unless ignore_last_volume is set, else initial_volume.
func (app *App) sessionVolume() uint32 {
	app.stateMu.Lock()
	defer app.stateMu.Unlock()

	switch {
	case app.volume != nil:
		return *app.volume
	case !app.cfg.IgnoreLastVolume && app.state.LastVolume != nil:
		return *app.state.LastVolume
	default:
		return min(app.cfg.InitialVolume, app.cfg.VolumeSteps) * player.MaxStateVolume / app.cfg.VolumeSteps
	}
}

// volumeFromApi resolves a set_volume request, given in steps, against current,
// and returns the result in the range 0..player.MaxStateVolume.
func (app *App) volumeFromApi(data ApiSetVolume, current uint32) uint32 {
	steps := int32(app.cfg.VolumeSteps)
	target := data.Volume
	if data.Relative {
		target += int32(app.volumeSteps(current))
	}
	target = max(min(target, steps), 0)
	return uint32(target) * player.MaxStateVolume / uint32(steps)
}

// Send notification that the volume changed.
// The original change can come from anywhere: from Spotify Connect, from the
// REST API, or from a volume mixer.
func (p *AppPlayer) volumeUpdated() {
	p.pushState(connectpb.PutStateReason_VOLUME_CHANGED)

	p.app.server.Emit(&ApiEvent{
		Type: ApiEventTypeVolume,
		Data: ApiEventDataVolume{
			Value: p.apiVolume(),
			Max:   p.app.cfg.VolumeSteps,
		},
	})
}

func (p *AppPlayer) stopPlayback() {
	// Whatever is being loaded is not wanted any more. Cancel it, and make
	// sure a result that lands anyway is thrown away rather than published
	// over the inactive state below; the events the player raised for it go
	// with it. Before loads left the loop none could be outstanding here.
	p.loadGen++
	p.prefetchGen++
	p.loader.dropLoads()
	p.loadInFlight = false
	p.pendingPlayerEvents = nil

	p.player.Stop()
	p.primaryStream = nil
	p.secondaryStream = nil

	p.state.reset()
	p.pushState(connectpb.PutStateReason_BECAME_INACTIVE)
	p.emitQueue()

	p.schedulePrefetchNext()

	// Going inactive hands the session back only where another user can take
	// it over. Without zeroconf the logout would stop the daemon instead.
	if p.app.cfg.ZeroconfEnabled {
		p.requestLogout()
	}

	p.app.server.Emit(&ApiEvent{
		Type: ApiEventTypeInactive,
	})
}
