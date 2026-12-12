package worker

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vampiricwulf/Moombox/internal/childproc"
	"github.com/vampiricwulf/Moombox/internal/engine"
)

// Where a lost span lies in the broadcast's archive VOD. The video's own
// timestamps are the clock to place it by: the same frame carries the same
// timestamp in the live stream and in the VOD, to within 0.01 s on every
// stream measured (2026-12-10). The wall clock is only near: the VOD starts
// 1.7 to 5.9 s after the broadcast's createdAt, and the live playlist's
// date-times were up to 1.8 s off after an ad. So the wall clock picks the VOD
// segment to look at, and the timestamps say where in the VOD a part begins.

// ptsWrap is how long a 33-bit MPEG-TS timestamp runs before it starts again
// at 0: 2^33 ticks of 90 kHz, 26.5 hours.
const ptsWrap = float64(1<<33) / 90000

// gapFillPtsTolerance is how far apart, in seconds, two VOD segments may place
// the same part before the VOD's timeline counts as slipped between them.
const gapFillPtsTolerance = 0.5

// gapFillPtsMaxShift is how far, in seconds, a part's exact offset may be from
// its wall-clock one. Timestamps start at nearly the same value on most
// streams, so beyond this they are more likely another stretch's than right.
const gapFillPtsMaxShift = 10.0

// gapFillHoleLead is how many seconds before its measured start a hole is cut:
// the length of the part before it comes from date-times, which can be off by
// nearly two seconds after an ad.
const gapFillHoleLead = 2.0

// gapFillAlignReach is how many VOD segments either side of the wanted one may
// stand in for it when Twitch refuses it.
const gapFillAlignReach = 3

// errAlignRefused says Twitch refuses every VOD segment that could place a
// part, so only the wall clock can.
var errAlignRefused = errors.New("the archive VOD refuses the segments to align with")

// errVodMisaligned is the verdict that the VOD's timestamps and the
// recording's disagree. It is final for the VOD, unlike a segment that could
// not be fetched or read.
var errVodMisaligned = errors.New("the archive VOD's timeline does not line up with the recording")

// probeStartPTS is the timestamp, in seconds, of path's first video packet, or
// of its first audio packet when it has no video (an audio-only capture). It
// reads no further than that packet, so path may still be growing.
func probeStartPTS(ctx context.Context, ffprobePath, path string) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for _, stream := range []string{"v:0", "a:0"} {
		out, err := childproc.CommandContext(ctx, ffprobePath,
			"-v", "quiet",
			"-select_streams", stream,
			"-show_entries", "packet=pts_time",
			"-read_intervals", "%+#1",
			"-of", "csv=p=0",
			engine.FFmpegPathArg(path),
		).Output()
		if err != nil {
			return 0, fmt.Errorf("ffprobe: %w", err)
		}
		first, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
		first, _, _ = strings.Cut(first, ",") // a packet with side data ends in one
		if first = strings.TrimSpace(first); first == "" {
			continue // no such stream
		}
		pts, err := strconv.ParseFloat(first, 64)
		if err != nil {
			return 0, fmt.Errorf("ffprobe: the first packet's timestamp is %q", first)
		}
		return pts, nil
	}
	return 0, errors.New("ffprobe: no video or audio packet")
}

// ptsDelta is live minus vod, folded to the nearest wrap of the MPEG-TS clock.
func ptsDelta(live, vod float64) float64 {
	return math.Remainder(live-vod, ptsWrap)
}

// vodSegmentAt is the index of the segment holding sec, the first or the last
// one for a time outside the VOD.
func vodSegmentAt(offsets []float64, sec float64) int {
	after := sort.Search(len(offsets), func(i int) bool { return offsets[i] > sec })
	return min(max(after-1, 0), len(offsets)-2)
}

// vodSegmentPTS fetches one VOD segment, behind its init segment when it has
// one, into a temp file in scratch and reads its first timestamp.
func (f *twitchGapFiller) vodSegmentPTS(ctx context.Context, seg engine.HlsSegment, scratch string) (float64, error) {
	var media []byte
	for _, u := range []string{seg.MapURI, seg.URL} {
		if u == "" {
			continue
		}
		data, err := f.fetchRetry(ctx, u)
		if err != nil {
			return 0, fmt.Errorf("a segment to align with could not be fetched: %w", err)
		}
		media = append(media, data...)
	}
	tmp, err := os.CreateTemp(scratch, "align-*.gapfill.ts")
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(media)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return 0, err
	}
	pts, err := f.startPTS(ctx, tmp.Name())
	if err != nil {
		return 0, fmt.Errorf("a segment to align with could not be read: %w", err)
	}
	return pts, nil
}

// servedSegmentPTS reads the first timestamp of segment want, or, where Twitch
// refuses that one for good, of the nearest one it serves, up to
// gapFillAlignReach away: a timestamp less its segment's offset is the same
// all along the VOD, so a neighbour answers as well. at is the segment read.
// skip is never read (-1 for none). errAlignRefused when all were refused.
func (f *twitchGapFiller) servedSegmentPTS(ctx context.Context, segs []engine.HlsSegment, want, skip int, scratch string) (at int, pts float64, err error) {
	order := []int{want}
	for d := 1; d <= gapFillAlignReach; d++ {
		order = append(order, want-d, want+d)
	}
	for _, i := range order {
		if i < 0 || i >= len(segs) || i == skip {
			continue
		}
		pts, err := f.vodSegmentPTS(ctx, segs[i], scratch)
		if !refusedVodSegment(err) {
			return i, pts, err
		}
	}
	return 0, 0, errAlignRefused
}

// partOffset is the exact VOD offset, in seconds, of a part's first frame,
// whose timestamp is partPTS. approxSec is its wall-clock offset, which picks
// the VOD segment to compare with. The answer is then confirmed against the
// segment it lands in, unless that is the same one; a neighbour stands in for
// either when Twitch refuses it (servedSegmentPTS). errVodMisaligned says both
// were read and disagree, errAlignRefused that there was nothing to read; any
// other error is a failure in passing. scratch is the directory for a temp
// segment, removed before the return.
func (f *twitchGapFiller) partOffset(ctx context.Context, segs []engine.HlsSegment, offsets []float64, approxSec, partPTS float64, scratch string) (float64, error) {
	if len(segs) == 0 {
		return 0, errors.New("the archive VOD lists no segments")
	}
	read, pts, err := f.servedSegmentPTS(ctx, segs, vodSegmentAt(offsets, approxSec), -1, scratch)
	if err != nil {
		return 0, err
	}
	exact := offsets[read] + ptsDelta(partPTS, pts)
	if math.Abs(exact-approxSec) > gapFillPtsMaxShift {
		return 0, errVodMisaligned
	}
	if landing := vodSegmentAt(offsets, exact); landing != read {
		at, pts, err := f.servedSegmentPTS(ctx, segs, landing, read, scratch)
		if err != nil {
			return 0, err
		}
		if math.Abs(offsets[at]+ptsDelta(partPTS, pts)-exact) > gapFillPtsTolerance {
			return 0, errVodMisaligned
		}
	}
	return exact, nil
}

// alignedPart is what aligning one part came to: its exact offset, or refused
// (errAlignRefused).
type alignedPart struct {
	offset  float64
	refused bool
}

// forOneLook is f with a cache of its own for the parts' offsets, so each part
// is aligned once however many spans it bounds. The cache is for one VOD and
// one set of parts, and remembers a refusal, so a caller takes a new one for
// each look and uses it from one goroutine.
func (f *twitchGapFiller) forOneLook() *twitchGapFiller {
	look := *f
	look.aligned = map[int]alignedPart{}
	return &look
}

// stagedPartOffset is partOffset for p, which must have a StartPTS, answered
// from the look's cache when it has one (forOneLook).
func (f *twitchGapFiller) stagedPartOffset(ctx context.Context, p *stagedPartCoverage, start time.Time, segs []engine.HlsSegment, offsets []float64, scratch string) (float64, error) {
	if a, ok := f.aligned[p.Index]; ok {
		if a.refused {
			return 0, errAlignRefused
		}
		return a.offset, nil
	}
	approx := float64(p.Cov.StartMs-start.UnixMilli()) / 1000
	at, err := f.partOffset(ctx, segs, offsets, approx, *p.StartPTS, scratch)
	refused := errors.Is(err, errAlignRefused)
	if f.aligned != nil && (err == nil || refused) {
		f.aligned[p.Index] = alignedPart{offset: at, refused: refused}
	}
	return at, err
}

// recordedSeconds is how long p recorded, by its date-times.
func (p *stagedPartCoverage) recordedSeconds() float64 {
	return float64(p.Cov.EndMs-p.Cov.StartMs) / 1000
}

// vodRange is a stretch of the VOD, in seconds from its beginning.
type vodRange struct{ From, To float64 }

// spanRange places one span in the VOD. A span ends where the part after it
// begins (a tail, at the VOD's end) and begins where the part before it ends,
// gapFillHoleLead early; the opening begins with the VOD. exact is false when
// a part it needs has no StartPTS (a plan from an older build, staging already
// gone; nothing is fetched then) or Twitch refuses every segment that could
// place it: the span is then mapped from the wall clock with gapFillPad on
// each side, as every span was before.
func (f *twitchGapFiller) spanRange(ctx context.Context, sp gapSpan, parts []stagedPartCoverage, start time.Time, segs []engine.HlsSegment, offsets []float64, scratch string) (r vodRange, exact bool, err error) {
	vodEnd := offsets[len(offsets)-1]
	var prev, next *stagedPartCoverage
	for i := range parts {
		p := &parts[i]
		if p.StartPTS == nil || p.Cov.StartMs == 0 {
			continue
		}
		if sp.AfterPart >= 0 && p.Index == sp.AfterPart {
			prev = p
		}
		if sp.ToMs > 0 && p.Cov.StartMs == sp.ToMs {
			next = p
		}
	}
	byWallClock := func() (vodRange, bool, error) {
		r := vodRange{From: float64(sp.FromMs-start.UnixMilli())/1000 - gapFillPad.Seconds(), To: vodEnd}
		if sp.ToMs > 0 {
			r.To = float64(sp.ToMs-start.UnixMilli())/1000 + gapFillPad.Seconds()
		}
		return r, false, nil
	}
	if (sp.AfterPart >= 0 && prev == nil) || (sp.ToMs > 0 && next == nil) {
		return byWallClock()
	}
	// Both parts are tried even when the first is refused: the other may show
	// the VOD misaligned, and then the wall clock cannot place the span either.
	r.To = vodEnd
	refused := false
	if prev != nil {
		at, err := f.stagedPartOffset(ctx, prev, start, segs, offsets, scratch)
		switch {
		case errors.Is(err, errAlignRefused):
			refused = true
		case err != nil:
			return vodRange{}, false, err
		}
		r.From = max(at+prev.recordedSeconds()-gapFillHoleLead, 0)
	}
	if next != nil {
		at, err := f.stagedPartOffset(ctx, next, start, segs, offsets, scratch)
		switch {
		case errors.Is(err, errAlignRefused):
			refused = true
		case err != nil:
			return vodRange{}, false, err
		}
		r.To = at
	}
	if refused {
		return byWallClock()
	}
	return r, true, nil
}

// withStartPTS returns parts with the first timestamp of each one's staged
// file filled in. A part holding no media, or whose file probe cannot read, is
// left without one.
func withStartPTS(ctx context.Context, probe func(context.Context, string) (float64, error), stagingDir string, parts []stagedPartCoverage) []stagedPartCoverage {
	out := append([]stagedPartCoverage(nil), parts...)
	for i := range out {
		if !out[i].HasMedia {
			continue
		}
		media := discoverStagingMedia(partStagingDir(stagingDir, out[i].Index))
		if media == nil || media.VideoPath == "" {
			continue
		}
		if pts, err := probe(ctx, media.VideoPath); err == nil {
			out[i].StartPTS = &pts
		}
	}
	return out
}

// probeStagedStartPTS is withStartPTS's probe in production: probeStartPTS
// with the muxer's ffprobe, a failure logged at Debug.
func (o *DownloadOrchestrator) probeStagedStartPTS(ctx context.Context, path string) (float64, error) {
	pts, err := probeStartPTS(ctx, o.mux().FFprobePath(), path)
	if err != nil {
		o.logger.Debug("gap-fill: a recorded part's first timestamp could not be read; it will be placed by the wall clock",
			"file", filepath.Base(path), "dir", filepath.Dir(path), "err", err)
	}
	return pts, err
}
