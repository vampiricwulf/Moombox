package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/vampiricwulf/Moombox/internal/twitch"
	"github.com/vampiricwulf/Moombox/internal/utils"
)

// The early half of the archive-VOD gap-fill: while a live Twitch capture
// runs, a goroutine beside it fetches each stretch the capture lacks from the
// broadcast's still-growing archive VOD into <staging>/gapfill/, as soon as
// both of the stretch's ends are known. The streamer may delete the VOD
// before the broadcast ends, and footage fetched by then is not lost with it.
// What this does not get, the fill after the stream still does.
//
// It never delays, stops or fails the capture: every failure stays here, is
// logged and tried again later, and stop() cancels whatever is in flight.

// earlyVodLengthSlack is how far a growing VOD's length may be from the time
// since the broadcast's start for it to count as this broadcast's. The VODs
// measured ran 2 to 13 s behind live.
const earlyVodLengthSlack = 60 * time.Second

// earlyVodBehindLive is how far a growing VOD's length is taken to run behind
// the time since the broadcast's start when no playlist of it was read this
// look: the VODs measured ran 2 to 13 s behind live.
const earlyVodBehindLive = 15 * time.Second

// earlyRecheck is how often a fetch waiting on the device being offline, or on
// a full staging volume, looks again.
const earlyRecheck = 30 * time.Second

// gapWantedFile in gapfill/ lists every stretch the capture lacks so far, for
// the job's progress line.
const gapWantedFile = "wanted.json"

// earlyBackoff is the wait after the n-th (1-based) look in a row that could
// not fetch: 1 minute doubling, capped at 15.
func earlyBackoff(n int) time.Duration {
	d := time.Minute
	for i := 1; i < n && d < 15*time.Minute; i++ {
		d *= 2
	}
	return min(d, 15*time.Minute)
}

// earlyVerdict is why a growing VOD is not used early, "" when it is.
type earlyVerdict string

const (
	earlyNotRecording earlyVerdict = "the archive VOD is not recording, so it is an earlier broadcast's"
	earlyLengthOff    earlyVerdict = "the archive VOD's length is not within 60 s of the time since the broadcast's start"
)

// earlyVodVerdict judges whether a VOD is this broadcast's: Twitch still
// records it, and its length is within earlyVodLengthSlack of the time since
// the broadcast's start. The timestamps cannot tell: most streams start them
// near the same value.
func earlyVodVerdict(recording bool, vodSec float64, sinceStart time.Duration) earlyVerdict {
	if !recording {
		return earlyNotRecording
	}
	if math.Abs(vodSec-sinceStart.Seconds()) > earlyVodLengthSlack.Seconds() {
		return earlyLengthOff
	}
	return ""
}

// wantedFile is gapfill/wanted.json: the stretches the capture lacks so far,
// and whether the capture records chat (download_chat at its start). A file
// written before the flag is a bare list of spans (readWanted).
type wantedFile struct {
	Spans []gapSpan `json:"spans"`
	Chat  bool      `json:"chat"`
}

// writeWantedSpans saves spans and the chat setting as gapfill/wanted.json. A
// removal cut short is finished first, as createStagedSpan does, or it would
// take the file with it.
func writeWantedSpans(stagingDir string, spans []gapSpan, chat bool) error {
	if gapFillDone(stagingDir) {
		if err := finishGapRemoval(stagingDir); err != nil {
			return err
		}
	}
	root := filepath.Join(stagingDir, gapFillDir)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(wantedFile{Spans: spans, Chat: chat})
	if err != nil {
		return err
	}
	return utils.WriteFileAtomic(filepath.Join(root, gapWantedFile), data, 0o644)
}

// readWantedSpans is gapfill/wanted.json's list, nil when it is missing,
// damaged or empty. It is the progress line's, so a doubt shows no line.
func readWantedSpans(stagingDir string) []gapSpan {
	spans, _ := readWanted(stagingDir)
	return spans
}

// readWanted is gapfill/wanted.json: its spans, and the capture's chat
// setting, nil when the file is missing, damaged or a bare list of spans
// (written before the setting was recorded, by a capture that ran across the
// upgrade).
func readWanted(stagingDir string) (spans []gapSpan, chat *bool) {
	data, err := os.ReadFile(filepath.Join(stagingDir, gapFillDir, gapWantedFile))
	if err != nil {
		return nil, nil
	}
	var w wantedFile
	if json.Unmarshal(data, &w) == nil {
		return w.Spans, &w.Chat
	}
	if json.Unmarshal(data, &spans) != nil {
		return nil, nil
	}
	return spans, nil
}

// earlyGapFetcher is one live capture's early fetch. Its methods are safe on
// nil, which is a capture with no early fetch.
type earlyGapFetcher struct {
	f           *twitchGapFiller
	log         logger // the job's own, so its lines are in the job log
	jobID       string
	stagingDir  string
	start       time.Time
	startText   string
	login       string
	adBreaks    bool
	qualityPref string
	maxRes      int
	prefer60    bool
	// chat: the capture records chat (download_chat at its start), so each
	// stretch's chat is fetched beside its video.
	chat bool

	// now and sleep are the clock and the waits (backoff and recheck);
	// variables for a test.
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) bool

	wake chan struct{}
	// timer arms the edge-chat wake (realTimer); a variable for a test.
	timer func(d time.Duration) (<-chan time.Time, func() bool)

	mu      sync.Mutex
	variant string // the rendition being recorded

	cancel   context.CancelFunc
	done     chan struct{}
	stopOnce sync.Once

	// The rest belongs to the goroutine.
	pts        map[ptsKey]float64               // parts' first timestamps read so far
	misaligned map[spanVodKey]bool              // spans this VOD cannot place
	told       map[string]bool                  // skip lines already logged
	announced  map[string]bool                  // span directories whose start was logged
	vods       map[string]*twitch.TwitchVodInfo // VOD metadata read so far, for the chat
	vodSec     map[string]float64               // each VOD's length as this look read it
	edgeCapped bool                             // this look capped a span's chat at the live edge
	lastFail   string                           // the failure last logged
	reason     string                           // why the span being taken is not fetched
	// left holds, for each span the current look works on, why it is not
	// fetched yet ("" once it is), for stop's line.
	left []string
}

// Reasons for stop's line about spans the capture ended before.
const (
	earlyNotReached    = "the capture ended before the early fetch reached it"
	earlyInterrupted   = "the capture ended while it was being fetched"
	earlyInternalError = "the early fetch stopped on an internal error"
)

// ptsKey names a part by index and start: a discarded short part's directory
// is reused under the same index by a part with another first timestamp.
type ptsKey struct {
	index   int
	startMs int64
}

type spanVodKey struct {
	vodID      string
	fromMs, to int64
}

// newEarlyGapFetcher is a fetcher for jobCtx's capture of the broadcast that
// began at start, not yet running (begin).
func newEarlyGapFetcher(f *twitchGapFiller, jobCtx *JobContext, v *TwitchVariantInfo, start time.Time) *earlyGapFetcher {
	lg := jobCtx.Logger
	if lg == nil {
		lg = f.logger
	}
	return &earlyGapFetcher{
		f: f, log: lg, jobID: jobCtx.Job.ID, stagingDir: jobCtx.StagingDir,
		start: start, startText: start.UTC().Format(time.RFC3339),
		login: v.ChannelLogin, adBreaks: v.GapFillAdBreaks,
		qualityPref: v.QualityPref, maxRes: v.MaxResolution, prefer60: v.Prefer60fps,
		chat:    v.DownloadChat != nil && *v.DownloadChat,
		variant: v.Name,
		now:     time.Now, sleep: gapFillPause,
		timer:      realTimer,
		wake:       make(chan struct{}, 1),
		pts:        map[ptsKey]float64{},
		misaligned: map[spanVodKey]bool{},
		told:       map[string]bool{},
		announced:  map[string]bool{},
		vods:       map[string]*twitch.TwitchVodInfo{},
	}
}

// startEarlyGapFetch starts the early fetch of a live capture on ctx, or
// returns nil when there is nothing to run it with: no filler, a seam
// missing, no channel to find the VOD by, or no broadcast start to place it.
func (o *DownloadOrchestrator) startEarlyGapFetch(ctx context.Context, jobCtx *JobContext, v *TwitchVariantInfo) *earlyGapFetcher {
	if o == nil || o.newGapFiller == nil || jobCtx == nil || jobCtx.Job == nil || v == nil || v.ChannelLogin == "" {
		return nil
	}
	start, err := time.Parse(time.RFC3339, jobCtx.Job.StreamStartTime)
	if err != nil {
		return nil
	}
	f := o.newGapFiller()
	if f == nil || f.findVod == nil || f.vodInfo == nil || f.vodVariants == nil || f.fetch == nil || f.startPTS == nil {
		return nil
	}
	e := newEarlyGapFetcher(f, jobCtx, v, start)
	e.begin(ctx)
	return e
}

// begin runs the fetcher on a child of ctx.
func (e *earlyGapFetcher) begin(ctx context.Context) {
	ctx, e.cancel = context.WithCancel(ctx)
	e.done = make(chan struct{})
	go e.run(ctx)
}

// partStarted wakes the fetcher: a part wrote its first segment, or the
// capture (re)started. It never blocks.
func (e *earlyGapFetcher) partStarted() {
	if e == nil {
		return
	}
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// recording names the rendition the capture records now, which a new span is
// fetched in.
func (e *earlyGapFetcher) recording(variant string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.variant = variant
	e.mu.Unlock()
}

func (e *earlyGapFetcher) recorded() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.variant
}

// stop cancels the fetcher and waits for it to end. It may be called more
// than once.
func (e *earlyGapFetcher) stop() {
	if e == nil {
		return
	}
	e.stopOnce.Do(func() {
		if e.cancel != nil {
			e.cancel()
		}
	})
	if e.done != nil {
		<-e.done
	}
}

// run looks at each wake, and again on the backoff while a look could not
// fetch, until ctx ends. A wake during a backoff does not shorten it.
func (e *earlyGapFetcher) run(ctx context.Context) {
	defer close(e.done)
	defer e.logLeft()
	defer func() {
		if r := recover(); r != nil {
			for i, why := range e.left {
				if why != "" {
					e.left[i] = earlyInternalError
				}
			}
			e.log.Error("panic in the Twitch early gap-fill", "panic", fmt.Sprint(r), "jobID", e.jobID)
		}
	}()
	failures := 0
	// edge is the one wake armed after a look that capped a span's chat at
	// the live edge (lookChat), so that chat is fetched again chatEdgeMargin
	// later while live, not only at the next part; each arm replaces the last.
	var edge <-chan time.Time
	stopEdge := func() bool { return false }
	defer func() { stopEdge() }()
	for {
		select {
		case <-ctx.Done():
			return
		case <-e.wake:
		case <-edge:
			edge = nil
		}
		for {
			select { // this look covers a wake that came meanwhile
			case <-e.wake:
			default:
			}
			e.edgeCapped = false
			res := e.look(ctx)
			if ctx.Err() != nil {
				return
			}
			if e.edgeCapped {
				stopEdge()
				edge, stopEdge = e.timer(chatEdgeMargin)
			}
			if res.completed {
				failures = 0
			}
			if !res.backoff {
				break
			}
			failures++
			if !e.sleep(ctx, earlyBackoff(failures)) {
				return
			}
		}
	}
}

// logLeft says what the after-stream fill is left with, and why: each
// distinct reason of the spans it lists, oldest span's first.
func (e *earlyGapFetcher) logLeft() {
	n := 0
	var reasons []string
	for _, why := range e.left {
		if why == "" {
			continue
		}
		n++
		if !slices.Contains(reasons, why) {
			reasons = append(reasons, why)
		}
	}
	if n > 0 {
		e.log.Info("gap-fill: missed stretches are left to the fill after the stream",
			"jobID", e.jobID, "spans", n, "reason", strings.Join(reasons, "; "))
	}
}

// wait holds while the device is offline or the staging volume is at
// disk_critical, and reports false when ctx ended first.
func (e *earlyGapFetcher) wait(ctx context.Context) bool {
	for ctx.Err() == nil && (e.f.offline() || (e.f.stagingCritical != nil && e.f.stagingCritical())) {
		if !e.sleep(ctx, earlyRecheck) {
			return false
		}
	}
	return ctx.Err() == nil
}

type lookResult struct {
	completed bool // a span was completed
	backoff   bool // something is left that waits on the VOD or a failure
}

// spanOutcome is what one span came to in a look.
type spanOutcome int

const (
	spanDone    spanOutcome = iota // complete
	spanSkipped                    // left to the after-stream fill for now
	spanWaiting                    // the VOD is not ready, or a failure: back off
)

// look recomputes what the capture lacks and works through it, one span at a
// time, oldest first, and then fetches the chat that is behind its video
// (lookChat). Only the video decides the result.
func (e *earlyGapFetcher) look(ctx context.Context) lookResult {
	res := e.lookVideo(ctx)
	if e.chat && e.f.vodChat != nil && ctx.Err() == nil {
		e.lookChat(ctx)
	}
	return res
}

// lookVideo is a look's video work.
func (e *earlyGapFetcher) lookVideo(ctx context.Context) lookResult {
	e.vodSec = map[string]float64{}
	var res lookResult
	if !e.wait(ctx) {
		return res
	}
	look := e.f.forOneLook()
	parts := e.parts(ctx, look)
	spans := gapSpansFor(e.start, parts, e.adBreaks, false)
	if len(spans) == 0 {
		e.left = nil
		return res
	}
	if err := writeWantedSpans(e.stagingDir, spans, e.chat); err != nil {
		e.log.Debug("gap-fill: the list of missed stretches could not be saved", "jobID", e.jobID, "err", err)
	}
	read := readStagedSpans(e.stagingDir, e.startText)
	if read.Err != nil {
		e.failed(fmt.Errorf("the staged stretches could not be listed: %w", read.Err))
		e.left = slices.Repeat([]string{e.reason}, len(spans))
		res.backoff = true
		return res
	}
	work := remainingSpans(spans, read.Spans)
	e.left = slices.Repeat([]string{earlyNotReached}, len(work))
	// Every span is tried once per look: one that is stuck or not ready
	// arms the backoff without holding up the ones after it.
	for i, w := range work {
		e.reason = ""
		out := e.take(ctx, look, w, parts, read.Spans)
		if ctx.Err() != nil {
			e.left[i] = earlyInterrupted
			return res
		}
		switch out {
		case spanDone:
			res.completed = true
			e.left[i] = ""
		case spanWaiting:
			res.backoff = true
			e.left[i] = e.reason
		case spanSkipped:
			e.left[i] = e.reason
		}
	}
	return res
}

// parts is the capture's parts, each with its first timestamp where it has
// been read. Each part is probed once, while its file is still there; a
// failed read is tried again at the next look.
func (e *earlyGapFetcher) parts(ctx context.Context, look *twitchGapFiller) []stagedPartCoverage {
	parts := stagedPartCoverages(e.stagingDir)
	var need []stagedPartCoverage
	for i := range parts {
		k := ptsKey{parts[i].Index, parts[i].Cov.StartMs}
		if pts, ok := e.pts[k]; ok {
			parts[i].StartPTS = &pts
		} else if parts[i].HasMedia && parts[i].Cov.StartMs > 0 {
			need = append(need, parts[i])
		}
	}
	if len(need) == 0 {
		return parts
	}
	for _, p := range withStartPTS(ctx, look.startPTS, e.stagingDir, need) {
		if p.StartPTS == nil {
			continue
		}
		e.pts[ptsKey{p.Index, p.Cov.StartMs}] = *p.StartPTS
		for i := range parts {
			if parts[i].Index == p.Index {
				parts[i].StartPTS = p.StartPTS
			}
		}
	}
	return parts
}

// take works on one span: a new one is placed in the VOD and checked first,
// a resumed one continues from its own record.
func (e *earlyGapFetcher) take(ctx context.Context, look *twitchGapFiller, w spanWork, parts []stagedPartCoverage, staged []*stagedSpan) spanOutcome {
	s := w.Resume
	var url string
	var pl *vodPlaylist
	if s != nil {
		// The footage was trusted when it began: the same VOD and rendition.
		pick, out := e.rendition(ctx, look, s.VodID, s.Variant, false)
		if pick == nil {
			return out
		}
		url = pick.URL
		var err error
		if pl, err = look.loadVodPlaylist(ctx, url); err != nil {
			return e.failed(err)
		}
		e.vodSec[s.VodID] = pl.Offsets[len(pl.Offsets)-1]
		if !e.announced[s.dir] {
			e.announced[s.dir] = true
			e.log.Info("gap-fill: fetching a missed stretch from the archive VOD while the stream is live",
				"jobID", e.jobID, "kind", s.Span.Kind, "vodID", s.VodID, "seconds", math.Round(s.VodToSec-s.VodFromSec), "resumed", true)
		}
	} else {
		var out spanOutcome
		if s, url, pl, out = e.newSpan(ctx, look, w, parts, staged); s == nil {
			return out
		}
	}
	err := look.fetchSpan(ctx, s, pl, spanFetchOpts{
		Early: true,
		Wait:  e.wait,
		Refresh: func(ctx context.Context) (*vodPlaylist, error) {
			return look.loadVodPlaylist(ctx, url)
		},
	})
	switch {
	case ctx.Err() != nil:
		return spanWaiting
	case err != nil:
		return e.failed(err)
	case !s.Complete:
		return e.notYet("the archive VOD has not reached further into the stretch yet")
	}
	e.log.Info("gap-fill: a missed stretch is fetched and waits in staging for the end of the capture",
		"jobID", e.jobID, "kind", s.Span.Kind, "vodID", s.VodID, "seconds", math.Round(s.Duration), "mutedSegments", s.Muted)
	return spanDone
}

// newSpan finds the VOD for a new span, checks it, places the span and makes
// its staging directory. s is nil when it did not get that far, and out says
// why.
func (e *earlyGapFetcher) newSpan(ctx context.Context, look *twitchGapFiller, w spanWork, parts []stagedPartCoverage, staged []*stagedSpan) (s *stagedSpan, url string, pl *vodPlaylist, out spanOutcome) {
	sp := w.Span
	id, err := look.findVod(ctx, e.login, e.start, e.now())
	if err != nil {
		return nil, "", nil, e.failed(fmt.Errorf("the archive VOD lookup failed: %w", withoutURLs(err)))
	}
	if id == "" {
		return nil, "", nil, e.notYet("no archive VOD of this broadcast is listed yet")
	}
	info, err := look.vodInfo(ctx, id)
	if err != nil {
		if errors.Is(err, twitch.ErrSubscriberOnlyNotEntitled) {
			return nil, "", nil, e.notYet("the archive VOD is subscriber-only and this login has no access")
		}
		return nil, "", nil, e.failed(fmt.Errorf("the archive VOD could not be read: %w", withoutURLs(err)))
	}
	e.vods[id] = info
	pick, o := e.rendition(ctx, look, id, e.recorded(), true)
	if pick == nil {
		return nil, "", nil, o
	}
	if pl, err = look.loadVodPlaylist(ctx, pick.URL); err != nil {
		return nil, "", nil, e.failed(err)
	}
	vodEnd := pl.Offsets[len(pl.Offsets)-1]
	e.vodSec[id] = vodEnd
	since := e.now().Sub(e.start)
	// The span's end must be in the VOD, a segment to spare, before the part
	// after it can be placed: the wall clock overstates the offset, since the
	// VOD starts a few seconds after the broadcast.
	approxTo := float64(sp.ToMs-e.start.UnixMilli()) / 1000
	longest := 0.0
	for _, seg := range pl.Segs {
		longest = max(longest, seg.Duration)
	}
	if vodEnd < approxTo+longest {
		return nil, "", nil, e.notYet("the archive VOD has not reached the end of the stretch yet")
	}
	if v := earlyVodVerdict(info.IsRecording, vodEnd, since); v != "" {
		return nil, "", nil, e.notYet(string(v))
	}
	key := spanVodKey{id, sp.FromMs, sp.ToMs}
	if e.misaligned[key] {
		return nil, "", nil, e.skip(sp, errVodMisaligned.Error())
	}
	scratch := filepath.Join(e.stagingDir, gapFillDir)
	if err := os.MkdirAll(scratch, 0o755); err != nil {
		return nil, "", nil, e.failed(err)
	}
	r, exact, err := look.spanRange(ctx, sp, parts, e.start, pl.Segs, pl.Offsets, scratch)
	switch {
	case errors.Is(err, errVodMisaligned):
		e.misaligned[key] = true
		return nil, "", nil, e.skip(sp, errVodMisaligned.Error())
	case err != nil:
		return nil, "", nil, e.failed(err)
	case !exact && placementCanPass(sp, parts):
		// A first timestamp not read yet, or the segments to align with
		// refused: at the head of a growing VOD that may mean "not yet".
		return nil, "", nil, e.notYet("a part beside it could not be placed by its timestamps yet")
	case !exact:
		return nil, "", nil, e.skip(sp, "the parts beside it cannot place it by their timestamps")
	}
	shift := r.To - approxTo
	// The piece a hole grew by begins where the staged piece before it ends:
	// spanRange places the whole hole. (A piece that ends at a staged one has
	// no part at its end, so spanRange never places it exactly.)
	for _, st := range staged {
		if st.Span.endMs() == sp.FromMs {
			r.From = max(r.From, st.VodToSec)
		}
	}
	if r.To <= r.From {
		return nil, "", nil, e.skip(sp, "the staged stretches beside it already hold it")
	}
	s, err = createStagedSpan(e.stagingDir, stagedSpan{
		Span: sp, StreamStart: e.startText, VodID: id, Variant: pick.Name,
		Width: pick.Width, Height: pick.Height, FPS: pick.FPS,
		VodFromSec: r.From, VodToSec: r.To,
		Checked: fmt.Sprintf("recording; vodSec %.1f, %.1f s since the start; next part %+.1f s from the wall clock", vodEnd, since.Seconds(), shift),
	})
	if err != nil {
		return nil, "", nil, e.failed(fmt.Errorf("the stretch's staging could not be made: %w", err))
	}
	e.announced[s.dir] = true
	e.log.Info("gap-fill: fetching a missed stretch from the archive VOD while the stream is live",
		"jobID", e.jobID, "kind", sp.Kind, "vodID", id, "seconds", math.Round(r.To-r.From))
	return s, pick.URL, pl, spanDone
}

// placementCanPass reports whether a span spanRange could not place exactly
// may be placed later: each end it has is bounded by a part (the part it
// follows, the part starting where it ends) that has a first timestamp or the
// media to read one from. Then the cause was a probe or an alignment segment
// that failed, and either may succeed at the next look. A span with an end no
// part bounds (the piece before a staged span, a part since gone) can never be
// placed exactly.
func placementCanPass(sp gapSpan, parts []stagedPartCoverage) bool {
	readable := func(match func(p stagedPartCoverage) bool) bool {
		for _, p := range parts {
			if match(p) && (p.StartPTS != nil || p.HasMedia) {
				return true
			}
		}
		return false
	}
	if sp.AfterPart >= 0 && !readable(func(p stagedPartCoverage) bool { return p.Index == sp.AfterPart && p.Cov.StartMs != 0 }) {
		return false
	}
	return sp.ToMs == 0 || readable(func(p stagedPartCoverage) bool { return p.Cov.StartMs == sp.ToMs })
}

// rendition is vodID's rendition named name, or, with fallback (a new span)
// when that is not offered, the one the job's preference selects; nil with
// the outcome when there is none.
func (e *earlyGapFetcher) rendition(ctx context.Context, look *twitchGapFiller, vodID, name string, fallback bool) (*twitch.TwitchHLSVariant, spanOutcome) {
	variants, err := look.vodVariants(ctx, vodID)
	if err != nil {
		if errors.Is(err, twitch.ErrSubscriberOnlyNotEntitled) {
			return nil, e.notYet("the archive VOD is subscriber-only and this login has no access")
		}
		return nil, e.failed(fmt.Errorf("the archive VOD's playlist could not be read: %w", withoutURLs(err)))
	}
	for i := range variants {
		if variants[i].Name == name {
			return &variants[i], spanDone
		}
	}
	if fallback {
		if pick := twitch.SelectBestVariant(variants, e.qualityPref, e.maxRes, e.prefer60); pick != nil {
			return pick, spanDone
		}
	}
	return nil, e.failed(fmt.Errorf("the archive VOD does not offer the %q rendition", name))
}

// notYet is a wait for the VOD, logged at Debug: it is no failure.
func (e *earlyGapFetcher) notYet(reason string) spanOutcome {
	e.reason = reason
	e.log.Debug("gap-fill: the early fetch waits for the archive VOD", "jobID", e.jobID, "reason", reason)
	return spanWaiting
}

// failed logs a failure, once while it repeats, and backs off. err names no
// URL.
func (e *earlyGapFetcher) failed(err error) spanOutcome {
	if errors.Is(err, context.Canceled) { // stop(), not a failure
		e.reason = earlyInterrupted
		return spanWaiting
	}
	msg := withoutURLs(err).Error()
	e.reason = msg
	if msg != e.lastFail {
		e.lastFail = msg
		e.log.Info("gap-fill: the early fetch failed; it tries again later", "jobID", e.jobID, "err", msg)
	}
	return spanWaiting
}

// skip leaves one span to the after-stream fill, logged once per reason.
func (e *earlyGapFetcher) skip(sp gapSpan, reason string) spanOutcome {
	e.reason = reason
	if k := fmt.Sprint(sp.FromMs, sp.ToMs, reason); !e.told[k] {
		e.told[k] = true
		e.log.Info("gap-fill: a missed stretch is left to the fill after the stream",
			"jobID", e.jobID, "kind", sp.Kind, "reason", reason)
	}
	return spanSkipped
}

// lookChat fetches the chat of every staged stretch whose chat is behind its
// video, oldest first, complete ones included, under the look's context. A
// span with a chat file whose fetch could not advance its record (the edge
// cap has not moved past ChatToSec) is not fetched; the edge wake is armed for it. A span's
// failure is logged (once per span while this fetcher runs) and the walk goes
// on; an answer for the whole VOD (vodChatGone) ends it. The next look
// starts again from the oldest. It touches nothing of the video's (its
// outcomes, its failure line, the backoff).
func (e *earlyGapFetcher) lookChat(ctx context.Context) {
	read := readStagedSpans(e.stagingDir, e.startText)
	if read.Err != nil {
		return
	}
	vods := map[string]chatVod{} // this look's, one per VOD
	for _, s := range read.Spans {
		if ctx.Err() != nil {
			return
		}
		if !s.chatBehind() {
			continue
		}
		vod, ok := vods[s.VodID]
		if !ok {
			vod = e.chatVod(ctx, s.VodID)
			vods[s.VodID] = vod
		}
		if min(s.NextSec, vod.VodSec-chatEdgeMargin.Seconds()) <= s.ChatToSec && hasStagedChat(s) {
			// The fetch could record no more than it has: the VOD has not
			// grown past the cap since. A long opening is a thousand pages.
			// A span with no chat file yet is still fetched once, so what
			// Twitch serves is kept should the VOD go.
			e.edgeCapped = true
			continue
		}
		err := e.f.fetchSpanChat(ctx, s, vod)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if k := "chat:" + s.dir; !e.told[k] {
				e.told[k] = true
				e.log.Warn("[TwitchGapFill] stretch chat failed; retried on the next look", "jobID", e.jobID,
					"vodFromSec", roundTenth(s.mediaBase()), "vodToSec", roundTenth(s.NextSec), "err", withoutURLs(err).Error())
			} else {
				e.log.Debug("[TwitchGapFill] stretch chat failed again", "jobID", e.jobID,
					"vodFromSec", roundTenth(s.mediaBase()), "err", withoutURLs(err).Error())
			}
			if vodChatGone(err) {
				return // every later span would get the same answer
			}
			continue
		}
		if s.chatBehind() {
			// Capped short of the growing VOD's edge (chatEdgeMargin): run
			// arms one wake to fetch it again.
			e.edgeCapped = true
		}
	}
}

// chatVod is what a stretch of vodID fetches its chat with: the VOD's
// metadata where this fetcher has read it (createdAt as the VOD's start);
// for a VOD it has not (a span resumed after a capture restart), one read of
// it now, so the channel id (third-party emotes), names and start are the
// VOD's own; failing that, the channel's login and the broadcast's start,
// which the VOD's offset 0 is. VodSec is the VOD's length as this look read
// its playlist, else estimated from the wall clock (earlyVodBehindLive). The
// VOD is still recording: not final.
func (e *earlyGapFetcher) chatVod(ctx context.Context, vodID string) chatVod {
	vodSec, read := e.vodSec[vodID]
	if !read {
		vodSec = (e.now().Sub(e.start) - earlyVodBehindLive).Seconds()
	}
	info := e.vods[vodID]
	if info == nil && vodID != "" && e.f.vodInfo != nil {
		if got, err := e.f.vodInfo(ctx, vodID); err == nil && got != nil {
			info = got
			e.vods[vodID] = got
		}
	}
	v := newChatVod(vodID, e.login, e.start, info)
	v.VodSec = vodSec
	return v
}

// realTimer is a time.Timer's channel and Stop: the fetcher's edge-chat wake.
func realTimer(d time.Duration) (<-chan time.Time, func() bool) {
	t := time.NewTimer(d)
	return t.C, t.Stop
}
