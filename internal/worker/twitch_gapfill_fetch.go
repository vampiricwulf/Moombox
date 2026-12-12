package worker

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/vampiricwulf/Moombox/internal/engine"
)

// vodPlaylist is an archive VOD's media playlist as the fetch reads it.
type vodPlaylist struct {
	Segs    []engine.HlsSegment
	Offsets []float64 // vodSegmentOffsets
	EndList bool
}

// vodSegmentSlack is how far below a segment's start a saved position may
// sit and still mean that segment: offsets are sums of EXTINF lengths, and a
// reloaded playlist adds them up again.
const vodSegmentSlack = 0.01

// loadVodPlaylist reads the media playlist at url. An empty or unparsable one
// is an error. Both errors read as the reason a fill gives (fill returns the
// text as its reason) and name no URL.
func (f *twitchGapFiller) loadVodPlaylist(ctx context.Context, url string) (*vodPlaylist, error) {
	body, err := f.fetchRetry(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("the archive VOD's media playlist could not be read (%w)", err)
	}
	parsed := engine.ParseHls(string(body), url)
	if parsed == nil || parsed.Playlist == nil || len(parsed.Playlist.Segments) == 0 {
		return nil, errors.New("the archive VOD's media playlist is empty")
	}
	segs := parsed.Playlist.Segments
	return &vodPlaylist{Segs: segs, Offsets: vodSegmentOffsets(segs), EndList: parsed.Playlist.EndList}, nil
}

// next is the index of the segment s fetches next: the first of the span's
// segments (vodSegmentRange) that starts at or after s.NextSec. found is false
// when the playlist holds none of the span; idx is -1 when it holds no more
// of it than s has fetched.
func (pl *vodPlaylist) next(s *stagedSpan) (idx int, found bool) {
	first, last, found := vodSegmentRange(pl.Offsets, s.VodFromSec, s.VodToSec)
	if !found {
		return -1, false
	}
	idx = first
	for idx <= last && pl.Offsets[idx] < s.NextSec-vodSegmentSlack {
		idx++
	}
	if idx > last {
		return -1, true
	}
	return idx, true
}

// reaches reports that the playlist holds the end of s's range: it is final,
// or lists the VOD as far as the span goes.
func (pl *vodPlaylist) reaches(s *stagedSpan) bool {
	return pl.EndList || pl.Offsets[len(pl.Offsets)-1] >= s.VodToSec-vodSegmentSlack
}

// errSpanStopped ends an early fetch at a segment the VOD refuses. On a VOD
// still growing, or just deleted, that may mean "not yet" or "gone": the span
// stays partial and is tried again.
var errSpanStopped = errors.New("the archive VOD stopped serving the span")

// spanFetchOpts is how fetchSpan differs between its two callers.
type spanFetchOpts struct {
	// Early: a refusal ends the fetch with errSpanStopped. Otherwise refused segments are skipped, as cutSpan does.
	Early bool
	// Wait is called before each segment; false ends the fetch, with ctx's
	// error once ctx has ended, else with nil and the span left incomplete.
	// Nil never waits.
	Wait func(ctx context.Context) bool
	// Refresh gives a fresh playlist, asked for once per refused segment
	// (the URLs expire). Nil asks for none.
	Refresh func(ctx context.Context) (*vodPlaylist, error)
}

// fetchSpan downloads s's segments from pl into its staging directory, one at
// a time from where the record says it stopped. Each segment's media and the
// record's NextSec, Duration, Muted, MapURI, MediaFromSec, RefusedSec and
// Refused are written together (media first, then the record), so a stop or
// crash at any point leaves a record that agrees with its media.
//
// A playlist that does not reach the span's end yet (no ENDLIST) is taken as
// far as it goes and the span is left incomplete; so is a fetch that stopped.
// Transport errors and 5xx come back as errors in both modes, the span keeping
// what it has. Errors name no URL.
func (f *twitchGapFiller) fetchSpan(ctx context.Context, s *stagedSpan, pl *vodPlaylist, opts spanFetchOpts) error {
	if s.Complete {
		return nil
	}
	for {
		idx, found := pl.next(s)
		if idx < 0 {
			switch {
			case !found && !pl.EndList:
				return nil // the VOD has not got that far
			case !found:
				return errors.New("the archive VOD holds none of the span")
			case !pl.reaches(s):
				return nil
			case s.Bytes == 0 && s.RefusedSec > 0:
				return errSpanRefused
			}
			return s.update(func() { s.Complete = true })
		}
		if opts.Wait != nil && !opts.Wait(ctx) {
			if err := ctx.Err(); err != nil {
				return err
			}
			return nil
		}
		seg := pl.Segs[idx]
		data, err := f.fetchSegment(ctx, s, seg)
		if err != nil && ctx.Err() == nil && refusedVodSegment(err) && opts.Refresh != nil {
			// The URLs expire: one fresh playlist before the refusal counts.
			fresh, rerr := opts.Refresh(ctx)
			if rerr != nil {
				return withoutURLs(rerr)
			}
			if fresh != nil {
				if i, _ := fresh.next(s); i >= 0 {
					pl, idx, seg = fresh, i, fresh.Segs[i]
					data, err = f.fetchSegment(ctx, s, seg)
				}
			}
		}
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			if !refusedVodSegment(err) {
				return err
			}
			if opts.Early {
				return errSpanStopped
			}
			f.logger.Warn("gap-fill: the archive VOD refuses a segment; it is left out", "vodID", s.VodID, "atSec", roundTenth(pl.Offsets[idx]))
			if err := s.update(func() {
				s.NextSec = pl.Offsets[idx+1]
				s.RefusedSec += seg.Duration
				s.Refused = addRefusedRange(s.Refused, pl.Offsets[idx], pl.Offsets[idx+1])
			}); err != nil {
				return err
			}
			continue
		}
		first := s.Bytes == 0
		if err := s.appendMedia(data); err != nil {
			return err
		}
		if err := s.update(func() {
			s.NextSec = pl.Offsets[idx+1]
			s.Duration += seg.Duration
			if first {
				s.MediaFromSec = pl.Offsets[idx]
			}
			if isMutedVodSegment(seg.URL) {
				s.Muted++
			}
			if seg.MapURI != "" {
				s.MapURI = seg.MapURI
			}
		}); err != nil {
			s.Bytes -= int64(len(data))
			return err
		}
	}
}

// fetchSegment is seg's bytes, led by its init segment when that is not the
// one the span has already written.
func (f *twitchGapFiller) fetchSegment(ctx context.Context, s *stagedSpan, seg engine.HlsSegment) ([]byte, error) {
	var out []byte
	if seg.MapURI != "" && seg.MapURI != s.MapURI {
		init, err := f.fetchRetry(ctx, seg.MapURI)
		if err != nil {
			return nil, err
		}
		out = init
	}
	data, err := f.fetchRetry(ctx, seg.URL)
	if err != nil {
		return nil, err
	}
	return append(out, data...), nil
}

// update applies change to the record and saves it; when the save fails the
// record is as it was, so memory never runs ahead of the disk.
func (s *stagedSpan) update(change func()) error {
	before := *s
	change()
	if err := s.save(); err != nil {
		*s = before
		return err
	}
	return nil
}

// addRefusedRange is ranges with [from, to) added, merged into the last range
// when it ends where this one starts: refused segments are met in order.
func addRefusedRange(ranges [][2]float64, from, to float64) [][2]float64 {
	if n := len(ranges); n > 0 && from-ranges[n-1][1] <= vodSegmentSlack {
		out := slices.Clone(ranges)
		out[n-1][1] = to
		return out
	}
	return append(slices.Clone(ranges), [2]float64{from, to})
}
