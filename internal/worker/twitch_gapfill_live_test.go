package worker

import (
	"context"
	"math"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/engine"
	"github.com/vampiricwulf/Moombox/internal/twitch"
)

// TestLiveTwitchVodAlignsWithLive is the gap-fill's live gate for placing a
// stretch by the video's own timestamps.
//
// WHY A LIVE GATE. The placement rests on one measured fact (2026-12-10): the
// same frame has the same timestamp in a live segment and in the growing
// archive VOD, whatever ads came before. A fixture cannot see that fact change;
// the early fetch would then place every stretch wrongly, or refuse every VOD
// as misaligned, and nothing else would notice.
//
// WHAT IT DOES. Takes the newest non-ad segment of a channel's live window as
// if it were the start of a recorded part, finds the broadcast's growing VOD,
// waits for the VOD to cover that moment, then asks partOffset (the code the
// fetcher uses) where the part lies in the VOD. It asserts that placement
// succeeds, lies within gapFillPtsMaxShift of the wall clock's guess, and that
// two earlier VOD segments, which partOffset did not read, place it the same, to within
// gapFillPtsTolerance. It also asserts the VOD passes the early fetch's
// trust check (earlyVodVerdict).
//
// It skips, with the reason, when the channel has no VOD this anonymous
// session can read, or no live segment that is not an ad.
//
// WHAT IT NEVER PRINTS. A playlist or segment URL, a token. Numbers only; an
// error is logged with its URLs cut out (withoutURLs).
//
// Enable with:
//
//	MOOMBOX_LIVE_TWITCH_TEST=1
//	MOOMBOX_LIVE_TWITCH_CHANNEL=<login of a channel that is LIVE right now>
//
// ffprobe must be on PATH. Always run with -count=1.
func TestLiveTwitchVodAlignsWithLive(t *testing.T) {
	if testing.Short() {
		t.Skip("a live test")
	}
	if os.Getenv("MOOMBOX_LIVE_TWITCH_TEST") != "1" {
		t.Skip("set MOOMBOX_LIVE_TWITCH_TEST=1 to run the live Twitch VOD alignment gate")
	}
	channel := os.Getenv("MOOMBOX_LIVE_TWITCH_CHANNEL")
	if channel == "" {
		t.Skip("set MOOMBOX_LIVE_TWITCH_CHANNEL=<login of a channel that is live right now> to run the live Twitch VOD alignment gate")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe is not on PATH")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	api := twitch.NewAPI(discardLogger{})
	f := &twitchGapFiller{
		fetch:    gapFillFetch,
		startPTS: func(ctx context.Context, path string) (float64, error) { return probeStartPTS(ctx, ffprobe, path) },
	}
	scratch := t.TempDir()

	// The live window's newest segment that is not an ad.
	info, err := api.GetStreamInfo(ctx, channel, "")
	if err != nil {
		t.Fatalf("GetStreamInfo failed: %v", withoutURLs(err))
	}
	if info == nil || !info.IsLive {
		t.Skipf("%s is not live right now; nothing to measure", channel)
	}
	createdAt, err := time.Parse(time.RFC3339, info.StartedAt)
	if err != nil {
		t.Skipf("the stream has no usable start time (%q)", info.StartedAt)
	}
	token, err := api.GetStreamAccessToken(ctx, channel, "")
	if err != nil {
		t.Fatalf("GetStreamAccessToken failed: %v", withoutURLs(err))
	}
	liveVariants, err := twitch.FetchHLSMasterPlaylist(ctx, twitch.BuildUsherLiveURL(channel, token))
	if err != nil {
		t.Fatalf("the live master playlist could not be fetched: %v", withoutURLs(err))
	}
	// The smallest picture: only the timestamps matter, and less is fetched.
	var live *twitch.TwitchHLSVariant
	for i := range liveVariants {
		v := &liveVariants[i]
		if v.Height > 0 && (live == nil || v.Height < live.Height) {
			live = v
		}
	}
	if live == nil {
		t.Skip("the live master playlist lists no video rendition")
	}
	// An anonymous session is served stitched ads, so wait out a break: the
	// capture skips those segments too.
	var seg *engine.HlsSegment
	adsSeen, adWait := 0, time.Now().Add(3*time.Minute)
	for seg == nil {
		body, err := f.fetchRetry(ctx, live.URL)
		if err != nil {
			t.Fatalf("the live media playlist could not be fetched: %v", err)
		}
		parsed := engine.ParseHls(string(body), live.URL)
		if parsed == nil || parsed.Playlist == nil {
			t.Fatal("the live media playlist did not parse")
		}
		for i := len(parsed.Playlist.Segments) - 1; i >= 0; i-- {
			s := &parsed.Playlist.Segments[i]
			if s.IsAd {
				adsSeen++
			} else if !s.ProgramDateTime.IsZero() {
				seg = s
				break
			}
		}
		if seg != nil {
			break
		}
		if time.Now().After(adWait) {
			t.Skipf("the live window held only ads or undated segments for 3 minutes (%d ad segments seen)", adsSeen)
		}
		time.Sleep(4 * time.Second)
	}
	livePTS, err := f.vodSegmentPTS(ctx, *seg, scratch)
	if err != nil {
		t.Fatalf("the live segment's first timestamp could not be read: %v", err)
	}
	approx := seg.ProgramDateTime.Sub(createdAt).Seconds()
	t.Logf("live segment: %.1f s into the broadcast by the wall clock, first timestamp %.3f s, %.1f s long",
		approx, livePTS, seg.Duration)

	// The broadcast's growing VOD.
	vodID, err := api.ArchiveVodBetween(ctx, channel, createdAt, time.Now(), "")
	if err != nil {
		t.Fatalf("the archive VOD lookup failed: %v", withoutURLs(err))
	}
	if vodID == "" {
		t.Skip("no archive VOD of this broadcast is listed")
	}
	vodInfo, err := api.GetVodInfo(ctx, vodID, "")
	if err != nil {
		t.Skipf("the archive VOD could not be read anonymously: %v", withoutURLs(err))
	}
	vodToken, err := api.GetVodAccessToken(ctx, vodID, "")
	if err != nil {
		t.Skipf("the archive VOD's access token was refused anonymously: %v", withoutURLs(err))
	}
	vodVariants, err := twitch.FetchHLSMasterPlaylist(ctx, twitch.BuildUsherVodURL(vodID, vodToken))
	if err != nil {
		t.Skipf("the archive VOD's playlist was refused anonymously: %v", withoutURLs(err))
	}
	var vod *twitch.TwitchHLSVariant
	for i := range vodVariants {
		if vodVariants[i].Name == live.Name {
			vod = &vodVariants[i]
			break
		}
	}
	if vod == nil {
		vod = twitch.SelectBestVariant(vodVariants, "", 0, false)
	}
	if vod == nil {
		t.Skip("the archive VOD offers no rendition")
	}

	// The VOD trails live by seconds: wait for it to reach the segment, a
	// segment to spare, as the fetcher does.
	var pl *vodPlaylist
	for {
		if pl, err = f.loadVodPlaylist(ctx, vod.URL); err != nil {
			t.Fatalf("the archive VOD's media playlist could not be read: %v", err)
		}
		if pl.Offsets[len(pl.Offsets)-1] >= approx+2*seg.Duration {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the archive VOD never reached %.1f s (it stood at %.1f s)", approx, pl.Offsets[len(pl.Offsets)-1])
		case <-time.After(5 * time.Second):
		}
	}
	vodEnd := pl.Offsets[len(pl.Offsets)-1]
	since := time.Since(createdAt)
	t.Logf("archive VOD: recording=%v, %.1f s long, %d segments; %.1f s since the broadcast's start",
		vodInfo.IsRecording, vodEnd, len(pl.Segs), since.Seconds())
	if v := earlyVodVerdict(vodInfo.IsRecording, vodEnd, since); v != "" {
		t.Errorf("the growing VOD fails the early fetch's trust check: %s", v)
	}

	exact, err := f.partOffset(ctx, pl.Segs, pl.Offsets, approx, livePTS, scratch)
	if err != nil {
		t.Fatalf("partOffset could not place the live segment in its own VOD: %v", withoutURLs(err))
	}
	shift := exact - approx
	t.Logf("placed at %.3f s in the VOD, %+.3f s from the wall clock's guess", exact, shift)
	if math.Abs(shift) > gapFillPtsMaxShift {
		t.Errorf("the exact offset is %.1f s from the wall clock's, past the %.0f s limit", shift, gapFillPtsMaxShift)
	}

	// Confirm with segments partOffset did not read: a timestamp less its
	// segment's offset is the same all along the VOD, so earlier segments must
	// give the same placement. Reading the segment it landed in would only
	// repeat partOffset's own answer.
	at := vodSegmentAt(pl.Offsets, exact)
	checked := 0
	for _, n := range []int{at - 1, at - 3} {
		if n < 0 {
			continue
		}
		vodPTS, err := f.vodSegmentPTS(ctx, pl.Segs[n], scratch)
		if err != nil {
			t.Logf("VOD segment %d could not be read to confirm the placement: %v", n, withoutURLs(err))
			continue
		}
		checked++
		diff := pl.Offsets[n] + ptsDelta(livePTS, vodPTS) - exact
		t.Logf("VOD segment %d of %d: timestamp %.3f s, places the part %+.3f s from the answer", n, len(pl.Segs), vodPTS, diff)
		if math.Abs(diff) > gapFillPtsTolerance {
			t.Errorf("VOD segment %d places the part %.3f s from the answer, past the %.1f s tolerance", n, diff, gapFillPtsTolerance)
		}
	}
	if checked == 0 {
		t.Skip("no other VOD segment could be read to confirm the placement")
	}
}
