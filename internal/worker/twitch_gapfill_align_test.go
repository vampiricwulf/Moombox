package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/config"
	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/engine"
	"github.com/vampiricwulf/Moombox/internal/twitch"
)

// alignBase is the timestamp of the test VOD's first frame: the streams
// measured start at 62 to 66 s, never at 0.
const alignBase = 62.03

// alignVod is a VOD of n 10 s segments whose bytes name their own offset, and
// a filler whose startPTS seam reads it back: alignBase plus the offset, plus
// slip(segment index) when a test gives one.
func alignVod(n int, slip func(i int) float64) (f *twitchGapFiller, segs []engine.HlsSegment, offsets []float64) {
	segs = make([]engine.HlsSegment, n)
	for i := range segs {
		segs[i] = engine.HlsSegment{Duration: 10, URL: fmt.Sprintf("https://vod.example/%d.ts", i)}
	}
	f = &twitchGapFiller{
		logger: &captureLogger{},
		pause:  func(context.Context, time.Duration) bool { return true },
		fetch: func(_ context.Context, url string) ([]byte, error) {
			return []byte(strings.TrimSuffix(filepath.Base(url), ".ts")), nil
		},
		startPTS: func(_ context.Context, path string) (float64, error) {
			data, err := os.ReadFile(path)
			if err != nil {
				return 0, err
			}
			i, err := strconv.Atoi(string(data))
			if err != nil {
				return 0, err
			}
			pts := alignBase + float64(i)*10
			if slip != nil {
				pts += slip(i)
			}
			return pts, nil
		},
	}
	return f, segs, vodSegmentOffsets(segs)
}

func near(got, want, tol float64) bool { return math.Abs(got-want) <= tol }

// assertEmptyDir fails when the alignment left a temp segment behind.
func assertEmptyDir(t *testing.T, dir string) {
	t.Helper()
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Errorf("scratch holds %v (err %v), want nothing left", left, err)
	}
}

// TestPartOffsetIsExactWhereWallClockIsNot: a part is placed by its first
// timestamp, whatever the wall clock says: the VOD began 5.9 s after the
// broadcast's createdAt, the date-times are 1.8 s off after an ad, or the
// MPEG-TS clock wrapped (26.5 h) between the VOD's segment and the part.
//
// Mutants: the approximate offset returned (the first two rows); ptsDelta
// without its fold (the wrapped row is 95443 s out); the temp segment left in
// scratch.
func TestPartOffsetIsExactWhereWallClockIsNot(t *testing.T) {
	f, segs, offsets := alignVod(10010, nil)
	end := offsets[len(offsets)-1]
	for _, c := range []struct {
		name                  string
		approx, partPTS, want float64
	}{
		{"the VOD starts 5.9 s after createdAt", 305.9, alignBase + 300, 300},
		{"date-times 1.8 s off after an ad", 298.2, alignBase + 300, 300},
		{"the MPEG-TS clock wrapped", 100004, alignBase + 100000 - 95443.717689, 100000},
		{"a part that begins before the VOD does", 1, alignBase - 2, -2},
		{"a part that begins past the VOD's end", end + 4, alignBase + end + 2, end + 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			scratch := t.TempDir()
			got, err := f.partOffset(context.Background(), segs, offsets, c.approx, c.partPTS, scratch)
			if err != nil || !near(got, c.want, 0.01) {
				t.Errorf("partOffset = %v, %v; want %v", got, err, c.want)
			}
			assertEmptyDir(t, scratch)
		})
	}
}

// TestPartOffsetRefusesASlippedTimeline: a VOD whose timestamps disagree with
// the recording is misaligned; one whose segment could not be fetched or read
// is not, and is looked at again.
//
// Mutants: the 10 s limit dropped or widened; the landing segment not checked;
// its tolerance widened to 0.6 s or narrowed below 0.4 s; a fetch or probe
// failure answered with errVodMisaligned (the fill would settle for good on a
// network blip); the temp segment left behind when its probe fails.
func TestPartOffsetRefusesASlippedTimeline(t *testing.T) {
	ctx := context.Background()

	f, segs, offsets := alignVod(60, nil)
	if _, err := f.partOffset(ctx, segs, offsets, 289.9, alignBase+300, t.TempDir()); !errors.Is(err, errVodMisaligned) {
		t.Errorf("10.1 s from the approximate offset: err %v, want errVodMisaligned", err)
	}
	if got, err := f.partOffset(ctx, segs, offsets, 290.1, alignBase+300, t.TempDir()); err != nil || !near(got, 300, 0.01) {
		t.Errorf("9.9 s from the approximate offset: %v, %v; want 300", got, err)
	}

	// The approximate offset is in segment 29 and the exact one in 30, which
	// alone is slipped.
	slipAt30 := func(by float64) func(int) float64 {
		return func(i int) float64 {
			if i == 30 {
				return by
			}
			return 0
		}
	}
	f, segs, offsets = alignVod(60, slipAt30(0.6))
	if _, err := f.partOffset(ctx, segs, offsets, 298, alignBase+302, t.TempDir()); !errors.Is(err, errVodMisaligned) {
		t.Errorf("the landing segment 0.6 s out: err %v, want errVodMisaligned", err)
	}
	f, segs, offsets = alignVod(60, slipAt30(0.4))
	if _, err := f.partOffset(ctx, segs, offsets, 298, alignBase+302, t.TempDir()); err != nil {
		t.Errorf("the landing segment 0.4 s out: err %v, want it accepted", err)
	}

	f, segs, offsets = alignVod(60, nil)
	f.fetch = func(context.Context, string) ([]byte, error) {
		return nil, &httpError{StatusCode: http.StatusInternalServerError}
	}
	if _, err := f.partOffset(ctx, segs, offsets, 300, alignBase+300, t.TempDir()); err == nil || errors.Is(err, errVodMisaligned) {
		t.Errorf("a 500 for the segment: err %v, want one that is not errVodMisaligned", err)
	}

	f, segs, offsets = alignVod(60, nil)
	f.startPTS = func(context.Context, string) (float64, error) { return 0, errors.New("no packet") }
	scratch := t.TempDir()
	if _, err := f.partOffset(ctx, segs, offsets, 300, alignBase+300, scratch); err == nil || errors.Is(err, errVodMisaligned) {
		t.Errorf("an unreadable segment: err %v, want one that is not errVodMisaligned", err)
	}
	assertEmptyDir(t, scratch)
}

// TestPartOffsetProbesInitAndSegment: an fMP4 rendition's segment has no
// meaning without its init segment, so the file probed holds both, init first.
//
// Mutant: the MapURI not fetched (ffprobe reads nothing from a bare fragment).
func TestPartOffsetProbesInitAndSegment(t *testing.T) {
	f, segs, offsets := alignVod(3, nil)
	for i := range segs {
		segs[i].MapURI = "https://vod.example/init.mp4"
	}
	var probed string
	f.startPTS = func(_ context.Context, path string) (float64, error) {
		data, err := os.ReadFile(path)
		probed = string(data)
		return alignBase + 10, err
	}
	if got, err := f.partOffset(context.Background(), segs, offsets, 12, alignBase+11, t.TempDir()); err != nil || !near(got, 11, 0.01) {
		t.Fatalf("partOffset = %v, %v; want 11", got, err)
	}
	if probed != "init.mp41" {
		t.Errorf("the probe read %q, want the init segment and then segment 1", probed)
	}
}

// TestSpanRange: where a span lies in the VOD. The VOD starts 5.9 s after
// createdAt throughout, so a part's wall-clock offset is 5.9 s past its exact
// one.
//
// Mutants: the opening begun at the wall-clock offset or with the pad; the
// hole begun without its 2 s, or at the previous part's start; the next part
// looked up by index order instead of by the span's end; the tail given an
// end short of the VOD's; a part without StartPTS placed by a zero timestamp;
// the fallback without gapFillPad.
func TestSpanRange(t *testing.T) {
	const late = 5900 * time.Millisecond
	part := func(idx int, from, to time.Duration) stagedPartCoverage {
		p := covPart(idx, from+late, to+late, false)
		pts := alignBase + from.Seconds()
		p.StartPTS = &pts
		return p
	}
	parts := []stagedPartCoverage{
		part(1, 400*time.Second, 500*time.Second), // any order
		part(0, 123*time.Second, 300*time.Second),
	}
	opening := gapSpan{FromMs: ms(0), ToMs: ms(123*time.Second + late), Kind: gapKindLateStart, AfterPart: -1}
	hole := gapSpan{FromMs: ms(300*time.Second + late), ToMs: ms(400*time.Second + late), Kind: gapKindLost, AfterPart: 0}
	tail := gapSpan{FromMs: ms(500*time.Second + late), Kind: gapKindTail, AfterPart: 1}

	f, segs, offsets := alignVod(60, nil)
	for _, c := range []struct {
		name     string
		sp       gapSpan
		from, to float64
	}{
		{"late start", opening, 0, 123},
		{"hole", hole, 298, 400},
		{"tail", tail, 498, 600},
	} {
		r, exact, err := f.spanRange(context.Background(), c.sp, parts, gapStart, segs, offsets, t.TempDir())
		if err != nil || !exact || !near(r.From, c.from, 0.01) || !near(r.To, c.to, 0.01) {
			t.Errorf("%s: %+v, exact %v, err %v; want %v to %v, exact", c.name, r, exact, err, c.from, c.to)
		}
	}

	// Part 1 cannot say when it starts: the hole and the tail it bounds are
	// placed as they were before, from createdAt with the pad, and nothing
	// is fetched for them; the opening does not need it.
	parts[0].StartPTS = nil
	for _, c := range []struct {
		name     string
		sp       gapSpan
		from, to float64
	}{
		{"hole", hole, 304.9, 406.9},
		{"tail", tail, 504.9, 600},
	} {
		blind := *f
		blind.fetch = func(context.Context, string) ([]byte, error) {
			t.Errorf("%s: a segment was fetched for a span that cannot be exact", c.name)
			return nil, errors.New("unexpected")
		}
		r, exact, err := blind.spanRange(context.Background(), c.sp, parts, gapStart, segs, offsets, t.TempDir())
		if err != nil || exact || !near(r.From, c.from, 0.001) || !near(r.To, c.to, 0.001) {
			t.Errorf("%s without StartPTS: %+v, exact %v, err %v; want %v to %v, not exact", c.name, r, exact, err, c.from, c.to)
		}
	}
	if r, exact, err := f.spanRange(context.Background(), opening, parts, gapStart, segs, offsets, t.TempDir()); err != nil || !exact || r.From != 0 {
		t.Errorf("the opening: %+v, exact %v, err %v; want it exact from its own part", r, exact, err)
	}

	// A part that does not align refuses the span.
	slipped, segs, offsets := alignVod(60, func(int) float64 { return 20 })
	if _, _, err := slipped.spanRange(context.Background(), opening, parts, gapStart, segs, offsets, t.TempDir()); !errors.Is(err, errVodMisaligned) {
		t.Errorf("a slipped VOD: err %v, want errVodMisaligned", err)
	}
}

// writeAlignTS renders seconds of MPEG-TS whose first packet is at exactly
// startSec: no mux delay, which FFmpeg otherwise adds (1.4 s). Audio starts
// half a second before the video, so the two are told apart.
func writeAlignTS(t *testing.T, ffmpegPath, path string, seconds, startSec int, video bool) {
	t.Helper()
	args := []string{"-nostdin", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:duration=%d", seconds)}
	if video {
		args = append(args, "-itsoffset", "0.5",
			"-f", "lavfi", "-i", fmt.Sprintf("testsrc=size=128x72:rate=10:duration=%d", seconds),
			"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p")
	}
	offset := float64(startSec)
	if video {
		offset -= 0.5
	}
	args = append(args, "-c:a", "aac", "-output_ts_offset", fmt.Sprint(offset),
		"-muxdelay", "0", "-muxpreload", "0", "-f", "mpegts", path)
	if out, err := exec.Command(ffmpegPath, args...).CombinedOutput(); err != nil {
		t.Fatalf("generate %s: %v\n%s", path, err, out)
	}
}

// TestProbeStartPTS reads a staged file's first timestamp with the real
// ffprobe: the video's, else the audio's, and from a part still being written.
//
// Mutants: the video probe dropped (the first file answers its audio's 99.5);
// the audio probe dropped (an audio-only capture has none); an unreadable file
// answered with 0.
func TestProbeStartPTS(t *testing.T) {
	ffmpegPath, ffprobePath := requireFFmpegTools(t)
	dir := t.TempDir()
	ctx := context.Background()

	av := filepath.Join(dir, "video.ts")
	writeAlignTS(t, ffmpegPath, av, 10, 100, true)
	if got, err := probeStartPTS(ctx, ffprobePath, av); err != nil || !near(got, 100, 0.1) {
		t.Errorf("video from 100 s: %v, %v", got, err)
	}

	audio := filepath.Join(dir, "audio.ts")
	writeAlignTS(t, ffmpegPath, audio, 5, 40, false)
	if got, err := probeStartPTS(ctx, ffprobePath, audio); err != nil || !near(got, 40, 0.1) {
		t.Errorf("audio from 40 s: %v, %v", got, err)
	}

	text := filepath.Join(dir, "notes.ts")
	if err := os.WriteFile(text, []byte("not a recording"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := probeStartPTS(ctx, ffprobePath, text); err == nil {
		t.Errorf("a text file answered %v, want an error", got)
	}

	data, err := os.ReadFile(av)
	if err != nil {
		t.Fatal(err)
	}
	growing, err := os.Create(filepath.Join(dir, "growing.ts"))
	if err != nil {
		t.Fatal(err)
	}
	defer growing.Close()
	if _, err := growing.Write(data[:len(data)/2]); err != nil {
		t.Fatal(err)
	}
	if got, err := probeStartPTS(ctx, ffprobePath, growing.Name()); err != nil || !near(got, 100, 0.1) {
		t.Errorf("a part still being written: %v, %v; want 100", got, err)
	}
}

// TestWithStartPTS: each part holding media is probed at its own staged file
// (the root for part 0, seg_N for the rest); a failed probe leaves that part
// without a timestamp and the others with theirs.
//
// Mutants: every part probed at the root; an empty part probed; a failure
// stored as 0, or ending the loop; the caller's slice written to.
func TestWithStartPTS(t *testing.T) {
	staging := t.TempDir()
	for _, p := range []string{"video.ts", "seg_1/video.ts", "seg_3/video.ts"} {
		path := filepath.Join(staging, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("footage"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Part 2 has a file and nothing in it yet.
	if err := os.MkdirAll(filepath.Join(staging, "seg_2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staging, "seg_2", "video.ts"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	answers := map[string]float64{
		filepath.Join(staging, "video.ts"):          62,
		filepath.Join(staging, "seg_3", "video.ts"): 900,
	}
	in := []stagedPartCoverage{
		{Index: 0, HasMedia: true}, {Index: 1, HasMedia: true}, {Index: 2}, {Index: 3, HasMedia: true},
	}
	var asked []string
	out := withStartPTS(context.Background(), func(_ context.Context, path string) (float64, error) {
		asked = append(asked, path)
		if v, ok := answers[path]; ok {
			return v, nil
		}
		return 0, errors.New("unreadable")
	}, staging, in)

	if len(asked) != 3 {
		t.Errorf("probed %v, want the three parts that hold media", asked)
	}
	if out[0].StartPTS == nil || *out[0].StartPTS != 62 || out[1].StartPTS != nil || out[2].StartPTS != nil ||
		out[3].StartPTS == nil || *out[3].StartPTS != 900 {
		t.Errorf("parts %+v, want 62 on part 0, 900 on part 3 and none on 1 and 2", out)
	}
	if in[0].StartPTS != nil {
		t.Error("the caller's parts were written to")
	}
}

// alignSeam gives the gap-fill fixture its startPTS seam: the fixture's
// segment i ("[vi]") begins at alignBase + 10i + slip.
func (f *gapFillFixture) alignSeam(slip float64) {
	f.filler.startPTS = func(_ context.Context, path string) (float64, error) {
		data, err := os.ReadFile(path)
		if err != nil {
			return 0, err
		}
		var i int
		if _, err := fmt.Sscanf(string(data), "[v%d]", &i); err != nil {
			return 0, err
		}
		return alignBase + float64(i)*10 + slip, nil
	}
}

// lateVodPlan is a capture that joined 25 s into a VOD which itself starts
// 5.9 s after createdAt, and recorded to the broadcast's end: the 60 s VOD is
// 5.9 s shorter than createdAt to the end. startPTS is the part's first
// timestamp, nil for an older plan's.
func (f *gapFillFixture) lateVodPlan(t *testing.T, startPTS *float64) {
	t.Helper()
	const late = 5900 * time.Millisecond
	p := covPart(0, 25*time.Second+late, 60*time.Second+late, false)
	p.StartPTS = startPTS
	f.plan(t, []stagedPartCoverage{p},
		[]gapSpan{{FromMs: ms(0), ToMs: ms(25*time.Second + late), Kind: gapKindLateStart, AfterPart: -1}},
		gapStart.Add(25*time.Hour))
	plan := f.stored(t)
	plan.EndKnown = true
	if err := saveTwitchGapFillPlan(f.db, plan, gapStart); err != nil {
		t.Fatal(err)
	}
}

func (f *gapFillFixture) look(t *testing.T) {
	t.Helper()
	row, err := f.db.GetGapFill("tw_1")
	if err != nil || row == nil {
		t.Fatalf("no plan to look at (err %v)", err)
	}
	f.filler.step(context.Background(), *row, gapStart.Add(70*time.Minute))
}

// TestGapFillDriftAcceptsALateStartingVod: a VOD that starts 5.9 s after
// createdAt is 5.9 s shorter than the broadcast, past gapFillDriftLimit,
// though its timeline is sound. Measured from the recording's exact offset it
// has no drift, and the opening is cut where the recording begins (three
// segments, not the four its wall-clock offset of 30.9 s reaches). A plan
// without a timestamp is judged as before and kept.
//
// Mutants: covered left on the wall clock when the last part is exact (the
// drift refuses the VOD); the spans mapped from createdAt (four segments);
// the drift check dropped for a plan without StartPTS.
func TestGapFillDriftAcceptsALateStartingVod(t *testing.T) {
	f := newGapFillFixture(t)
	f.alignSeam(0)
	pts := alignBase + 25
	f.lateVodPlan(t, &pts)
	f.look(t)
	if o := f.outcome(t); o == nil || o.State != GapFillFilled || o.Spans != 1 {
		t.Fatalf("outcome %+v, want filled; logged %v", o, f.log.lines())
	}
	if data, _ := os.ReadFile(filepath.Join(f.dir, "Streamer - Big day - recovered1.mp4")); string(data) != "MP4[v0][v1][v2]" {
		t.Errorf("recovered part holds %q, want the first three VOD segments", data)
	}
	if left, _ := filepath.Glob(filepath.Join(f.dir, "*.gapfill.ts")); len(left) != 0 {
		t.Errorf("the alignment left %v beside the archive", left)
	}

	old := newGapFillFixture(t)
	old.alignSeam(0)
	old.lateVodPlan(t, nil)
	old.look(t)
	if o := old.outcome(t); o == nil || o.State != GapFillKept || o.Reason != "the archive VOD's length differs from the broadcast's by -5.9 s" {
		t.Errorf("without StartPTS: outcome %+v, want kept for the 5.9 s", o)
	}
}

// TestGapFillKeepsAMisalignedVodOut: a VOD whose timestamps do not line up
// with the recording supplies nothing, and the job says why. Nothing is cut
// before that is known, here from a plan whose opening aligns and whose later
// hole does not.
//
// Mutants: errVodMisaligned rescheduled like a failed look; the misaligned
// span skipped and the rest filled; the opening cut before the hole was placed.
func TestGapFillKeepsAMisalignedVodOut(t *testing.T) {
	const reason = "the archive VOD's timeline does not line up with the recording"
	t.Run("the last part", func(t *testing.T) {
		f := newGapFillFixture(t)
		f.alignSeam(20)
		pts := alignBase + 25
		f.lateVodPlan(t, &pts)
		f.look(t)
		if o := f.outcome(t); o == nil || o.State != GapFillKept || o.Reason != reason {
			t.Errorf("outcome %+v, want kept: %s", o, reason)
		}
	})
	t.Run("a part in the middle", func(t *testing.T) {
		f := newGapFillFixture(t)
		f.alignSeam(0)
		muxed := 0
		mux := f.filler.mux
		f.filler.mux = func(ctx context.Context, ts, out string) error { muxed++; return mux(ctx, ts, out) }
		at := func(idx int, from, to time.Duration, off float64) stagedPartCoverage {
			p := covPart(idx, from, to, false)
			pts := alignBase + from.Seconds() + off
			p.StartPTS = &pts
			return p
		}
		f.plan(t, []stagedPartCoverage{
			at(0, 10*time.Second, 20*time.Second, 0),
			at(1, 30*time.Second, 40*time.Second, 15), // its clock slipped
			at(2, 50*time.Second, 60*time.Second, 0),
		}, []gapSpan{
			{FromMs: ms(0), ToMs: ms(10 * time.Second), Kind: gapKindLateStart, AfterPart: -1},
			{FromMs: ms(20 * time.Second), ToMs: ms(30 * time.Second), Kind: gapKindLost, AfterPart: 0},
		}, gapStart.Add(25*time.Hour))
		f.look(t)
		if o := f.outcome(t); o == nil || o.State != GapFillKept || o.Reason != reason {
			t.Errorf("outcome %+v, want kept: %s", o, reason)
		}
		if muxed != 0 {
			t.Errorf("%d spans were cut from a misaligned VOD", muxed)
		}
	})
}

// TestGapFillRetriesAFailedAlignment: a VOD segment that could not be fetched
// to align with is a failed look, not a verdict on the VOD: the plan stays, on
// the short backoff a failed cut waits on.
//
// Mutants: any alignment error settled as misaligned; the failure counted in
// Attempts, whose backoff climbs to three hours.
func TestGapFillRetriesAFailedAlignment(t *testing.T) {
	f := newGapFillFixture(t)
	f.alignSeam(0)
	f.failURL = "https://vod.example/chunked/3.ts" // holds the part's 30.9 s
	pts := alignBase + 25
	f.lateVodPlan(t, &pts)
	f.look(t)
	p := f.row(t)
	if p == nil {
		t.Fatalf("the plan was settled: %+v", f.outcome(t))
	}
	if p.CutFailures != 1 || p.Attempts != 0 || p.LastReason == "" {
		t.Errorf("cut failures %d, attempts %d, reason %q; want one cut failure and a reason", p.CutFailures, p.Attempts, p.LastReason)
	}
}

// TestTwitchMuxPlanReadsStartPTS: the plan a Mux makes carries its parts'
// first timestamps, read from staging by the real ffprobe, and a part ffprobe
// cannot read is planned without one, with a Debug line.
//
// Mutants: twitchMuxGapFillPlan not calling withStartPTS; a failed probe
// dropping the plan or logged above Debug.
func TestTwitchMuxPlanReadsStartPTS(t *testing.T) {
	ffmpegPath, _ := requireFFmpegTools(t)
	log := &captureLogger{}
	w := NewDownloadWorker(openTestDB(t), nil, &config.MoomboxConfig{}, log, nil)
	staging := t.TempDir()
	writeAlignTS(t, ffmpegPath, filepath.Join(staging, "video.ts"), 2, 700, true)
	seg1 := filepath.Join(staging, "seg_1")
	if err := os.MkdirAll(seg1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seg1, "video.ts"), []byte("not a recording"), 0o644); err != nil {
		t.Fatal(err)
	}
	for dir, from := range map[string]time.Duration{staging: 5 * time.Minute, seg1: 20 * time.Minute} {
		r := &coverageRecorder{dir: dir}
		r.note(gapStart.Add(from), 600)
		r.close(false)
	}
	job := &database.Job{ID: "tw_mux", Platform: "twitch", Status: database.StatusError, URL: "https://www.twitch.tv/streamer",
		StreamStartTime: gapStart.Format(time.RFC3339), StreamEndTime: gapStart.Add(time.Hour).Format(time.RFC3339)}
	plan := w.twitchMuxGapFillPlan(context.Background(), job, job, &JobContext{Job: job, StagingDir: staging})
	if plan == nil || len(plan.Parts) != 2 {
		t.Fatalf("plan %+v, want one with two parts", plan)
	}
	if p := plan.Parts[0].StartPTS; p == nil || !near(*p, 700, 0.1) {
		t.Errorf("part 0 starts at %v, want 700", p)
	}
	if p := plan.Parts[1].StartPTS; p != nil {
		t.Errorf("part 1 starts at %v, want none", *p)
	}
	if _, logged := log.field("gap-fill: a recorded part's first timestamp could not be read; it will be placed by the wall clock", "file"); !logged {
		t.Errorf("the failed probe was not logged; got %v", log.lines())
	}
}

// TestTwitchCapturePlanReadsStartPTS: the plan a live capture's own finalize
// makes carries every part's first timestamp, read before the mux, whose
// staging cleanup takes the files.
//
// Mutant: ExecuteTwitch keeping the plan as newTwitchGapFillPlan built it.
func TestTwitchCapturePlanReadsStartPTS(t *testing.T) {
	requireFFmpegTools(t)
	h := newEndVerdictHarness(t, "tw_gapfill_startpts")
	pdt0 := time.Date(2026, 9, 1, 20, 5, 0, 0, time.UTC)
	srv := adBreakBroadcast(t, pdt0)
	h.job.StreamStartTime = pdt0.Add(-5 * time.Minute).Format(time.RFC3339)
	h.db.UpdateJobFields(h.job.ID, map[string]any{"stream_start_time": h.job.StreamStartTime})
	h.jobCtx.OutputDir = t.TempDir()
	h.jobCtx.Filename = "streamer - capture"
	h.variant.URL = srv.URL + "/live.m3u8"
	h.variant.ChannelLogin = "streamer"
	h.variant.GapFillAdBreaks = true
	h.variant.CheckStreamFn = func(context.Context) (bool, error) { return false, nil }

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := h.o.ExecuteTwitch(ctx, h.jobCtx, h.variant, false, nil); err != nil {
		t.Fatalf("ExecuteTwitch = %v", err)
	}
	g, err := h.db.GetGapFill(h.job.ID)
	if err != nil || g == nil {
		t.Fatalf("no gap-fill plan kept (%v)", err)
	}
	var plan twitchGapFillPlan
	if err := json.Unmarshal([]byte(g.Plan), &plan); err != nil {
		t.Fatal(err)
	}
	if len(plan.Parts) != 2 {
		t.Fatalf("parts %+v, want two", plan.Parts)
	}
	for _, p := range plan.Parts {
		if p.StartPTS == nil {
			t.Errorf("part %d has no first timestamp", p.Index)
		}
	}
}

// TestNewTwitchGapFillerReadsTimestamps: the production filler reads
// timestamps with the ffprobe beside its muxer's ffmpeg.
//
// Mutant: the startPTS seam left nil (every exact placement panics).
func TestNewTwitchGapFillerReadsTimestamps(t *testing.T) {
	ffmpegPath, _ := requireFFmpegTools(t)
	w, _ := testWorkerSetup(t)
	ts := filepath.Join(t.TempDir(), "video.ts")
	writeAlignTS(t, ffmpegPath, ts, 2, 62, true)
	if got, err := w.newTwitchGapFiller().startPTS(context.Background(), ts); err != nil || !near(got, 62, 0.1) {
		t.Errorf("startPTS = %v, %v; want 62", got, err)
	}
}

// TestPtsDeltaFoldsTheWrap: the difference of two MPEG-TS timestamps is the
// short way round the 33-bit clock, in either direction.
//
// Mutants: no fold; a fold of positive differences only.
func TestPtsDeltaFoldsTheWrap(t *testing.T) {
	const wrap = 95443.717689
	for _, c := range []struct{ live, vod, want float64 }{
		{372.03, 62.03, 310},
		{62.03, 372.03, -310},
		{4, wrap - 6, 10},  // the part is past the wrap, the VOD's segment is not
		{wrap - 6, 4, -10}, // the other way round
	} {
		if got := ptsDelta(c.live, c.vod); !near(got, c.want, 0.001) {
			t.Errorf("ptsDelta(%v, %v) = %v, want %v", c.live, c.vod, got, c.want)
		}
	}
}

// refuseSegments makes the test VOD answer a lasting 403 for the segments
// named, and records every segment asked for.
func refuseSegments(f *twitchGapFiller, asked *[]string, refused ...int) {
	serve := f.fetch
	f.fetch = func(ctx context.Context, url string) ([]byte, error) {
		name := strings.TrimSuffix(filepath.Base(url), ".ts")
		if n := len(*asked); n == 0 || (*asked)[n-1] != name { // a refusal is asked for three times
			*asked = append(*asked, name)
		}
		for _, i := range refused {
			if name == strconv.Itoa(i) {
				return nil, &httpError{StatusCode: http.StatusForbidden}
			}
		}
		return serve(ctx, url)
	}
}

// TestPartOffsetAlignsAgainstANeighbour: a segment Twitch refuses for good
// says nothing about the part, and any segment near it gives the same answer,
// so the nearest one served is used instead, up to three either side.
//
// Mutants: no neighbour tried; the farthest tried first; one side only; the
// search one segment shorter or longer; the confirming segment left without
// neighbours, or confirmed by the segment it is there to confirm; a 5xx passed
// over like a refusal.
func TestPartOffsetAlignsAgainstANeighbour(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name            string
		approx, partSec float64
		refused         []int
		asked           string
	}{
		{"the one before", 305, 304, []int{30}, "30 29 30 31"},
		{"the one after", 305, 312, []int{29, 30}, "30 29 31"},
		{"the third before", 305, 296, []int{28, 29, 30, 31, 32}, "30 29 31 28 32 27 29 28 30 31 26"},
		{"the third after", 305, 314, []int{27, 28, 29, 30, 31, 32}, "30 29 31 28 32 27 33 31 30 32 29 28 34"},
		{"the confirming one refused", 298, 302, []int{30}, "29 30 31"},
	} {
		f, segs, offsets := alignVod(60, nil)
		var asked []string
		refuseSegments(f, &asked, c.refused...)
		got, err := f.partOffset(ctx, segs, offsets, c.approx, alignBase+c.partSec, t.TempDir())
		if err != nil || !near(got, c.partSec, 0.01) {
			t.Errorf("%s: %v, %v; want %v", c.name, got, err, c.partSec)
		}
		if strings.Join(asked, " ") != c.asked {
			t.Errorf("%s: asked for %v, want %s", c.name, asked, c.asked)
		}
	}

	var asked []string
	f, segs, offsets := alignVod(60, func(i int) float64 {
		if i == 31 {
			return 0.6
		}
		return 0
	})
	refuseSegments(f, &asked, 30)
	if _, err := f.partOffset(ctx, segs, offsets, 298, alignBase+302, t.TempDir()); !errors.Is(err, errVodMisaligned) {
		t.Errorf("the confirming neighbour 0.6 s out: err %v, want errVodMisaligned", err)
	}

	f, segs, offsets = alignVod(60, nil)
	refuseSegments(f, &asked, 27, 28, 29, 30, 31, 32, 33)
	if _, err := f.partOffset(ctx, segs, offsets, 305, alignBase+304, t.TempDir()); !errors.Is(err, errAlignRefused) {
		t.Errorf("all seven refused: err %v, want errAlignRefused", err)
	}

	f, segs, offsets = alignVod(60, nil)
	refuseSegments(f, &asked, 30)
	refusing := f.fetch
	f.fetch = func(ctx context.Context, url string) ([]byte, error) {
		if strings.HasSuffix(url, "/29.ts") {
			return nil, &httpError{StatusCode: http.StatusInternalServerError}
		}
		return refusing(ctx, url)
	}
	if _, err := f.partOffset(ctx, segs, offsets, 305, alignBase+304, t.TempDir()); err == nil || errors.Is(err, errAlignRefused) || errors.Is(err, errVodMisaligned) {
		t.Errorf("a 500 from the neighbour: err %v, want the failure itself", err)
	}
}

// TestSpanRangeWithoutAServedSegment: a span beside a part no served segment
// can place falls back to the wall clock and its pad, unless the part on its
// other side shows the VOD misaligned.
//
// Mutants: either part's refusal returned as an error (the fill would wait out
// its window for a segment that never comes); the refused part answering
// before the other one is read.
func TestSpanRangeWithoutAServedSegment(t *testing.T) {
	part := func(idx int, from, to time.Duration, slip float64) stagedPartCoverage {
		p := covPart(idx, from, to, false)
		pts := alignBase + from.Seconds() + slip
		p.StartPTS = &pts
		return p
	}
	hole := gapSpan{FromMs: ms(300 * time.Second), ToMs: ms(400 * time.Second), Kind: gapKindLost, AfterPart: 0}
	before, after := []int{7, 8, 9, 10, 11, 12, 13}, []int{37, 38, 39, 40, 41, 42, 43}
	for _, c := range []struct {
		refused []int
		slip    float64
		want    error
	}{{before, 0, nil}, {after, 0, nil}, {before, 20, errVodMisaligned}} {
		var asked []string
		f, segs, offsets := alignVod(60, nil)
		refuseSegments(f, &asked, c.refused...)
		parts := []stagedPartCoverage{part(0, 100*time.Second, 300*time.Second, 0), part(1, 400*time.Second, 500*time.Second, c.slip)}
		r, exact, err := f.spanRange(context.Background(), hole, parts, gapStart, segs, offsets, t.TempDir())
		if !errors.Is(err, c.want) || exact {
			t.Errorf("segments %v refused, next part %v s out: exact %v, err %v; want %v", c.refused, c.slip, exact, err, c.want)
		}
		if c.want == nil && (!near(r.From, 299, 0.001) || !near(r.To, 401, 0.001)) {
			t.Errorf("range %+v, want the wall clock's 299 to 401", r)
		}
	}
}

// TestGapFillFillsPastARefusedAlignmentSegment: Twitch refusing the segment a
// part would be aligned with does not cost the fill its other footage: a
// neighbour aligns it, and with every neighbour refused too the wall clock
// places it, as before timestamps were read.
//
// Mutants: a refusal ending the look (the plan waits out its window); the last
// part's refusal not falling back in the covered check.
func TestGapFillFillsPastARefusedAlignmentSegment(t *testing.T) {
	t.Run("one refused", func(t *testing.T) {
		f := newGapFillFixture(t)
		f.alignSeam(0)
		f.refuse = map[string]bool{"https://vod.example/chunked/3.ts": true} // holds the part's 30.9 s
		pts := alignBase + 25
		f.lateVodPlan(t, &pts)
		f.look(t)
		if o := f.outcome(t); o == nil || o.State != GapFillFilled {
			t.Fatalf("outcome %+v, want filled; logged %v", o, f.log.lines())
		}
		if data, _ := os.ReadFile(filepath.Join(f.dir, "Streamer - Big day - recovered1.mp4")); string(data) != "MP4[v0][v1][v2]" {
			t.Errorf("recovered part holds %q, want the first three VOD segments", data)
		}
	})
	t.Run("all refused around the last part", func(t *testing.T) {
		f := newGapFillFixture(t)
		f.alignSeam(0)
		f.refuse = map[string]bool{}
		for _, n := range []string{"2-muted", "3", "4", "5"} {
			f.refuse["https://vod.example/chunked/"+n+".ts"] = true
		}
		first, last := covPart(0, 10*time.Second, 50*time.Second, false), covPart(1, 50*time.Second, time.Minute, false)
		p0, p1 := alignBase+10, alignBase+50
		first.StartPTS, last.StartPTS = &p0, &p1
		f.plan(t, []stagedPartCoverage{first, last},
			[]gapSpan{{FromMs: ms(0), ToMs: ms(10 * time.Second), Kind: gapKindLateStart, AfterPart: -1}},
			gapStart.Add(25*time.Hour))
		f.look(t)
		if o := f.outcome(t); o == nil || o.State != GapFillFilled {
			t.Fatalf("outcome %+v, want filled; logged %v", o, f.log.lines())
		}
	})
}

// TestGapFillAlignsEachPartOncePerLook: the covered check and the spans on
// either side of a part share its offset, and the next look reads it again.
//
// Mutants: no cache (part 1 is read three times); parts sharing one entry;
// the cache kept on the worker's filler (a second VOD would be cut by the
// first one's offsets).
func TestGapFillAlignsEachPartOncePerLook(t *testing.T) {
	f := newGapFillFixture(t)
	f.alignSeam(0)
	reads := 0
	seam := f.filler.startPTS
	f.filler.startPTS = func(ctx context.Context, path string) (float64, error) { reads++; return seam(ctx, path) }
	at := func(idx int, from, to time.Duration) stagedPartCoverage {
		p := covPart(idx, from, to, false)
		pts := alignBase + from.Seconds()
		p.StartPTS = &pts
		return p
	}
	f.plan(t, []stagedPartCoverage{at(0, 5*time.Second, 15*time.Second), at(1, 25*time.Second, 35*time.Second)},
		[]gapSpan{
			{FromMs: ms(15 * time.Second), ToMs: ms(25 * time.Second), Kind: gapKindLost, AfterPart: 0},
			{FromMs: ms(35 * time.Second), Kind: gapKindTail, AfterPart: 1},
		}, gapStart.Add(25*time.Hour))
	f.filler.mux = func(context.Context, string, string) error { return errors.New("no space") }
	f.look(t)
	if reads != 2 {
		t.Errorf("%d timestamps read for two parts, want 2", reads)
	}
	f.look(t)
	if reads != 4 {
		t.Errorf("%d timestamps read after a second look, want 4", reads)
	}
}

// TestGapFillNeverQuotesAVodURL: a VOD's URLs carry tokens, and a transport
// failure is a *url.Error that quotes the one it was for. Whichever request of
// a look fails that way, neither the plan's reason nor any log line has it,
// and the cause is still there to ask for.
//
// Mutants: the URL left in fetchRetry's error, or in any one of the three
// lookups'; the cause dropped with the text.
func TestGapFillNeverQuotesAVodURL(t *testing.T) {
	gone := httptest.NewServer(http.NotFoundHandler())
	base := gone.URL + "/SECRET/"
	gone.Close()
	fail := func(ctx context.Context) error {
		_, err := gapFillFetch(ctx, base+"index-dvr.m3u8?token=SECRET")
		return err
	}
	if _, ok := errors.AsType[*url.Error](fail(context.Background())); !ok {
		t.Fatal("the test's failure is no *url.Error")
	}
	for name, breakIt := range map[string]func(f *gapFillFixture){
		"vod lookup": func(f *gapFillFixture) {
			f.filler.findVod = func(ctx context.Context, _ string, _, _ time.Time) (string, error) { return "", fail(ctx) }
		},
		"vod metadata": func(f *gapFillFixture) {
			f.filler.vodInfo = func(ctx context.Context, _ string) (*twitch.TwitchVodInfo, error) { return nil, fail(ctx) }
		},
		"master playlist": func(f *gapFillFixture) {
			f.filler.vodVariants = func(ctx context.Context, _ string) ([]twitch.TwitchHLSVariant, error) { return nil, fail(ctx) }
		},
		"media playlist":   func(f *gapFillFixture) { f.failFetch("index-dvr.m3u8", fail) },
		"alignment":        func(f *gapFillFixture) { f.failFetch("/3.ts", fail) },
		"a span's segment": func(f *gapFillFixture) { f.failFetch("/0.ts", fail) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newGapFillFixture(t)
			f.alignSeam(0)
			breakIt(f)
			pts := alignBase + 25
			f.lateVodPlan(t, &pts)
			f.look(t)
			p := f.row(t)
			if p == nil || p.LastReason == "" {
				t.Fatalf("plan %+v, want it waiting with a reason", p)
			}
			if said := p.LastReason + fmt.Sprint(f.log.lines()); strings.Contains(said, "SECRET") || strings.Contains(said, "://") {
				t.Errorf("a VOD URL was written down: %s", said)
			}
		})
	}

	f := newGapFillFixture(t)
	f.failFetch("/3.ts", fail)
	_, err := f.filler.fetchRetry(context.Background(), "https://vod.example/chunked/3.ts")
	if _, ok := errors.AsType[*url.Error](err); !ok {
		t.Errorf("fetchRetry's error %v no longer holds its *url.Error", err)
	}
}

// failFetch fails every fetch of a URL ending in suffix with fail's error.
func (f *gapFillFixture) failFetch(suffix string, fail func(context.Context) error) {
	serve := f.filler.fetch
	f.filler.fetch = func(ctx context.Context, u string) ([]byte, error) {
		if strings.HasSuffix(u, suffix) {
			return nil, fail(ctx)
		}
		return serve(ctx, u)
	}
}

// TestGapFillChecksItsPremisesBeforeAligning: an archive whose location is
// unknown is kept without a segment read for it, and a filler that cannot read
// timestamps is not run.
//
// Mutants: the location checked after the alignment (its temp segment lands in
// the system's temp directory); startPTS left out of fill's guard (a panic).
func TestGapFillChecksItsPremisesBeforeAligning(t *testing.T) {
	pts := alignBase + 25

	f := newGapFillFixture(t) // its startPTS fails the test when asked
	if !f.db.UpdateJobFieldsIf("tw_1", database.StatusFinished, map[string]any{"output_file": ""}) {
		t.Fatal("the job was not updated")
	}
	f.lateVodPlan(t, &pts)
	f.look(t)
	if o := f.outcome(t); o == nil || o.Reason != "the archive's location is unknown" {
		t.Errorf("outcome %+v, want kept for the unknown location", o)
	}

	f = newGapFillFixture(t)
	f.filler.startPTS = nil
	f.lateVodPlan(t, &pts)
	f.look(t)
	if p := f.row(t); p == nil || p.LastReason != "no Twitch service to read the archive VOD with" {
		t.Errorf("plan %+v, want it waiting for its service", p)
	}
}
