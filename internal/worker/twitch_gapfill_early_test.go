package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/disk"
	"github.com/vampiricwulf/Moombox/internal/twitch"
)

// earlyLead is how long after the broadcast's start the test VOD begins: the
// VODs measured began 1.7 to 5.9 s after createdAt.
const earlyLead = 5 * time.Second

const (
	earlyStartedMsg = "gap-fill: fetching a missed stretch from the archive VOD while the stream is live"
	earlyDoneMsg    = "gap-fill: a missed stretch is fetched and waits in staging for the end of the capture"
	earlySkipMsg    = "gap-fill: a missed stretch is left to the fill after the stream"
	earlyLeftMsg    = "gap-fill: missed stretches are left to the fill after the stream"
	earlyPanicMsg   = "panic in the Twitch early gap-fill"
)

// earlyRig is a live capture's staging, its broadcast's archive VOD still
// recording (segs 10 s segments, starting earlyLead after the broadcast), and
// an early fetcher over in-memory seams. Segment i holds "[vi]" and its first
// timestamp is alignBase + 10i + slip(i); a part's file holds "pts=<x>".
type earlyRig struct {
	t     *testing.T
	dir   string
	start time.Time
	jlog  *captureLogger
	f     *twitchGapFiller
	e     *earlyGapFetcher

	mu         sync.Mutex
	segs       int
	recording  bool
	slip       func(i int) float64
	findVod    func(n int) (string, error)
	finds      int
	fetched    []string // segment names, in order
	sleeps     []time.Duration
	onSleep    func(d time.Duration) bool
	onFetch    func(name string)
	refuse     map[string]bool // segment names answered with a 403
	probeFails int             // the first this many reads of a part's timestamp fail
	online     bool
	critical   bool
	chat       *bool // the capture's download_chat; nil leaves it unknown
	// edgeTimer replaces the fetcher's edge-chat timer when set.
	edgeTimer func(d time.Duration) (<-chan time.Time, func() bool)
}

func newEarlyRig(t *testing.T) *earlyRig {
	t.Helper()
	r := &earlyRig{t: t, dir: t.TempDir(), start: gapStart, jlog: &captureLogger{}, segs: 30, recording: true, online: true}
	r.f = &twitchGapFiller{
		logger: &captureLogger{},
		pause:  func(context.Context, time.Duration) bool { return true },
		findVod: func(context.Context, string, time.Time, time.Time) (string, error) {
			r.mu.Lock()
			r.finds++
			n, find := r.finds, r.findVod
			r.mu.Unlock()
			if find != nil {
				return find(n)
			}
			return "555", nil
		},
		vodInfo: func(context.Context, string) (*twitch.TwitchVodInfo, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			return &twitch.TwitchVodInfo{VodID: "555", IsRecording: r.recording}, nil
		},
		vodVariants: func(context.Context, string) ([]twitch.TwitchHLSVariant, error) {
			return []twitch.TwitchHLSVariant{
				{Name: "720p60", URL: "https://vod.example/720p60/index-dvr.m3u8", Width: 1280, Height: 720, FPS: 60},
				{Name: "chunked", URL: "https://vod.example/chunked/index-dvr.m3u8", Width: 1920, Height: 1080, FPS: 60},
			}, nil
		},
		fetch: func(_ context.Context, url string) ([]byte, error) {
			if url == "https://vod.example/chunked/index-dvr.m3u8" {
				r.mu.Lock()
				n := r.segs
				r.mu.Unlock()
				var b strings.Builder
				b.WriteString("#EXTM3U\n#EXT-X-PLAYLIST-TYPE:EVENT\n#EXT-X-TARGETDURATION:10\n#EXT-X-MEDIA-SEQUENCE:0\n")
				for i := range n {
					fmt.Fprintf(&b, "#EXTINF:10.000,\n%d.ts\n", i)
				}
				return []byte(b.String()), nil
			}
			name := strings.TrimSuffix(filepath.Base(url), ".ts")
			if _, err := strconv.Atoi(name); err != nil || !strings.HasPrefix(url, "https://vod.example/chunked/") {
				return nil, fmt.Errorf("unexpected fetch %s", url)
			}
			r.mu.Lock()
			refused := r.refuse[name]
			r.mu.Unlock()
			if refused {
				return nil, &httpError{StatusCode: http.StatusForbidden}
			}
			r.mu.Lock()
			r.fetched = append(r.fetched, name)
			on := r.onFetch
			r.mu.Unlock()
			if on != nil {
				on(name)
			}
			return []byte("[v" + name + "]"), nil
		},
		startPTS: func(_ context.Context, path string) (float64, error) {
			data, err := os.ReadFile(path)
			if err != nil {
				return 0, err
			}
			if x, ok := strings.CutPrefix(string(data), "pts="); ok {
				r.mu.Lock()
				fail := r.probeFails > 0
				r.probeFails--
				r.mu.Unlock()
				if fail {
					return 0, errors.New("ffprobe: no packet yet")
				}
				return strconv.ParseFloat(x, 64)
			}
			var i int
			if _, err := fmt.Sscanf(string(data), "[v%d]", &i); err != nil {
				return 0, err
			}
			r.mu.Lock()
			slip := r.slip
			r.mu.Unlock()
			pts := alignBase + float64(i)*10
			if slip != nil {
				pts += slip(i)
			}
			return pts, nil
		},
		online: func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.online
		},
		stagingCritical: func() bool {
			r.mu.Lock()
			defer r.mu.Unlock()
			return r.critical
		},
	}
	return r
}

// at is the wall-clock instant of VOD offset sec.
func (r *earlyRig) at(sec float64) time.Time {
	return r.start.Add(earlyLead + time.Duration(sec*float64(time.Second)))
}

// part stages part idx as recorded from VOD offset from to to: its coverage
// and a file whose first timestamp is that offset's.
func (r *earlyRig) part(idx int, from, to float64) {
	r.t.Helper()
	dir := partStagingDir(r.dir, idx)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		r.t.Fatal(err)
	}
	cov, _ := json.Marshal(partCoverage{StartMs: r.at(from).UnixMilli(), EndMs: r.at(to).UnixMilli()})
	writeFixtureFile(r.t, filepath.Join(dir, twitchCoverageFile), string(cov))
	writeFixtureFile(r.t, filepath.Join(dir, "video.ts"), fmt.Sprintf("pts=%.3f", alignBase+from))
}

// begin starts the fetcher on the job's staging, its clock just past the VOD's
// live edge, its sleeps recorded and answered by onSleep (true when unset).
func (r *earlyRig) begin(t *testing.T) {
	t.Helper()
	job := &database.Job{ID: "tw_early", Platform: "twitch", StreamStartTime: r.start.Format(time.RFC3339)}
	jobCtx := &JobContext{Job: job, StagingDir: r.dir, Logger: r.jlog}
	v := &TwitchVariantInfo{Name: "chunked", ChannelLogin: "streamer", QualityPref: "720p60", DownloadChat: r.chat}
	r.e = newEarlyGapFetcher(r.f, jobCtx, v, r.start)
	r.e.now = func() time.Time {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.at(float64(r.segs*10) + 3)
	}
	r.e.sleep = func(ctx context.Context, d time.Duration) bool {
		r.mu.Lock()
		r.sleeps = append(r.sleeps, d)
		on := r.onSleep
		r.mu.Unlock()
		if ctx.Err() != nil {
			return false
		}
		if on != nil {
			return on(d)
		}
		return true
	}
	if r.edgeTimer != nil {
		r.e.timer = r.edgeTimer
	}
	r.e.begin(context.Background())
	t.Cleanup(r.e.stop)
}

// within waits for ch to close, 10 s at most.
func within(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// waitFor polls cond until it holds or 10 s pass.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// completeSpans is the staged spans that are complete, by FromMs.
func (r *earlyRig) completeSpans() []*stagedSpan {
	var out []*stagedSpan
	for _, s := range readStagedSpans(r.dir, r.start.Format(time.RFC3339)).Spans {
		if s.Complete {
			out = append(out, s)
		}
	}
	return out
}

func (r *earlyRig) spanDirs() []string {
	r.t.Helper()
	dirs, err := gapSpanDirs(r.dir)
	if err != nil {
		r.t.Fatal(err)
	}
	return dirs
}

func (r *earlyRig) logged(msg string) bool {
	_, ok := r.jlog.field(msg, "jobID")
	return ok
}

func (r *earlyRig) backoffs() []time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []time.Duration
	for _, d := range r.sleeps {
		if d >= time.Minute {
			out = append(out, d)
		}
	}
	return out
}

func segMedia(from, to int) string {
	var b strings.Builder
	for i := from; i <= to; i++ {
		fmt.Fprintf(&b, "[v%d]", i)
	}
	return b.String()
}

// TestEarlyVodVerdict: a VOD is this broadcast's only while Twitch says it is
// still recording and its length is within 60 s of the time since the
// broadcast's start.
//
// Mutants: the recording check dropped; the slack one-sided (only shorter, or
// only longer, refused); the slack widened or narrowed.
func TestEarlyVodVerdict(t *testing.T) {
	for _, tc := range []struct {
		recording bool
		vodSec    float64
		accepted  bool
	}{
		{true, 3590, true},
		{true, 3540, true},
		{true, 3660, true},
		{true, 3539, false},
		{true, 3661, false},
		{false, 3590, false},
	} {
		got := earlyVodVerdict(tc.recording, tc.vodSec, time.Hour)
		if (got == "") != tc.accepted {
			t.Errorf("earlyVodVerdict(%v, %v, 1h) = %q, want accepted %v", tc.recording, tc.vodSec, got, tc.accepted)
		}
	}
}

// TestEarlyFetchTakesTheOpeningThenALaterHole: a capture that joined 85 s
// into the VOD has its opening fetched as soon as its first part starts, and a
// hole closed by a later part as soon as that part starts. Each is cut where
// the VOD's timestamps place the parts, waits in staging complete, with its
// trust checks recorded, and wanted.json lists every span wanted. Nothing
// logged quotes a URL.
//
// Mutants: a part start not waking the fetcher (the hole is never fetched);
// the opening placed by the wall clock (a ninth segment); the hole begun
// without the 2 s lead or from the VOD's start; Checked left empty;
// wanted.json not written; a URL logged.
func TestEarlyFetchTakesTheOpeningThenALaterHole(t *testing.T) {
	r := newEarlyRig(t)
	r.part(0, 85, 145)
	r.begin(t)
	r.e.partStarted()
	waitFor(t, "the opening", func() bool { return len(r.completeSpans()) == 1 })
	open := r.completeSpans()[0]
	if open.Span.Kind != gapKindLateStart || stagedMedia(t, open) != segMedia(0, 8) || open.Variant != "chunked" || open.VodID != "555" {
		t.Errorf("opening %+v holds %q, want late_start of 555/chunked, segments 0-8", open, stagedMedia(t, open))
	}
	if open.Checked == "" {
		t.Error("the trust checks' result was not recorded")
	}

	r.part(1, 165, 200) // after a 20 s hole
	r.e.partStarted()
	waitFor(t, "the hole", func() bool { return len(r.completeSpans()) == 2 })
	hole := r.completeSpans()[1]
	if hole.Span.Kind != gapKindLost || stagedMedia(t, hole) != segMedia(14, 16) {
		t.Errorf("hole %+v holds %q, want lost, segments 14-16", hole.Span, stagedMedia(t, hole))
	}
	if !near(hole.VodFromSec, 143, 0.01) || !near(hole.VodToSec, 165, 0.01) {
		t.Errorf("hole VOD range %v-%v, want 143-165", hole.VodFromSec, hole.VodToSec)
	}

	var wanted wantedFile
	data, err := os.ReadFile(filepath.Join(r.dir, gapFillDir, "wanted.json"))
	if err != nil || json.Unmarshal(data, &wanted) != nil || len(wanted.Spans) != 2 {
		t.Errorf("wanted.json = %s (%v), want two spans", data, err)
	}
	if !r.logged(earlyStartedMsg) || !r.logged(earlyDoneMsg) {
		t.Error("the span's start or completion was not logged to the job log")
	}
	r.e.stop()
	for _, line := range r.jlog.lines() {
		if strings.Contains(fmt.Sprint(line...), "://") {
			t.Errorf("a log line quotes a URL: %v", line)
		}
	}
}

// TestEarlyFetchWaitsForTheVod: while no archive VOD is listed the fetcher
// looks again after 1 minute, doubling to 15 minutes, and fetches the span
// once one is listed, and while the VOD stops short of a span it waits the
// same way.
//
// Mutants: no backoff (looks back to back); the backoff not doubled; the cap
// missing or at the wrong value; a not-listed VOD treated as final; a span
// begun before the VOD runs a segment past its end (placed against a VOD that
// stops short of it).
func TestEarlyFetchWaitsForTheVod(t *testing.T) {
	t.Run("listed on the third look", func(t *testing.T) {
		r := newEarlyRig(t)
		r.findVod = func(n int) (string, error) {
			if n <= 2 {
				return "", nil
			}
			return "555", nil
		}
		r.part(0, 85, 145)
		r.begin(t)
		r.e.partStarted()
		waitFor(t, "the opening", func() bool { return len(r.completeSpans()) == 1 })
		if got := r.backoffs(); fmt.Sprint(got) != fmt.Sprint([]time.Duration{time.Minute, 2 * time.Minute}) {
			t.Errorf("waits %v, want 1m then 2m", got)
		}
	})
	t.Run("capped at 15 minutes", func(t *testing.T) {
		r := newEarlyRig(t)
		r.findVod = func(int) (string, error) { return "", nil }
		stopped := make(chan struct{})
		r.onSleep = func(time.Duration) bool {
			if len(r.backoffs()) < 6 {
				return true
			}
			close(stopped)
			return false
		}
		r.part(0, 85, 145)
		r.begin(t)
		r.e.partStarted()
		within(t, stopped, "the sixth wait")
		want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute}
		if got := r.backoffs(); fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("waits %v, want %v", got, want)
		}
		if len(r.spanDirs()) != 0 {
			t.Error("a span was staged with no VOD listed")
		}
	})
	t.Run("not yet past the span", func(t *testing.T) {
		// 90 s of VOD, and the part after the opening starts at 85 s: the
		// span waits until the VOD runs a segment past it.
		r := newEarlyRig(t)
		r.segs = 9
		r.onSleep = func(time.Duration) bool {
			if dirs := r.spanDirs(); len(dirs) != 0 {
				t.Errorf("staged %v before the VOD passed the span", dirs)
			}
			r.mu.Lock()
			r.segs = 30
			r.mu.Unlock()
			return true
		}
		r.part(0, 85, 145)
		r.begin(t)
		r.e.partStarted()
		waitFor(t, "the opening", func() bool { return len(r.completeSpans()) == 1 })
		if got := r.backoffs(); fmt.Sprint(got) != fmt.Sprint([]time.Duration{time.Minute}) {
			t.Errorf("waits %v, want one of 1m", got)
		}
	})
}

// TestEarlyFetchRefusesTheWrongVod: a VOD with matching timestamps that
// Twitch no longer records is the previous broadcast's, and one whose
// timeline slipped between the two segments that place a part cannot place
// it. Neither is used, and nothing is staged; the reason is logged.
//
// Mutants: the verdict not applied (the previous broadcast's footage is
// staged); a misaligned span fetched by the wall clock; the reason left out
// of stop's line.
func TestEarlyFetchRefusesTheWrongVod(t *testing.T) {
	t.Run("previous broadcast", func(t *testing.T) {
		r := newEarlyRig(t)
		r.recording = false
		waited := make(chan struct{})
		var once sync.Once
		r.onSleep = func(time.Duration) bool { once.Do(func() { close(waited) }); return false }
		r.part(0, 85, 145)
		r.begin(t)
		r.e.partStarted()
		within(t, waited, "the backoff")
		r.e.stop()
		if len(r.spanDirs()) != 0 || len(r.fetched) != 0 {
			t.Errorf("staged %v, fetched %v from the previous broadcast's VOD", r.spanDirs(), r.fetched)
		}
		if reason, _ := r.jlog.field(earlyLeftMsg, "reason"); !strings.Contains(fmt.Sprint(reason), "not recording") {
			t.Errorf("stop's reason = %v, want the VOD not recording", reason)
		}
	})
	t.Run("slipped timeline", func(t *testing.T) {
		r := newEarlyRig(t)
		r.slip = func(i int) float64 {
			if i >= 9 {
				return 3
			}
			return 0
		}
		r.part(0, 85, 145)
		r.begin(t)
		r.e.partStarted()
		waitFor(t, "the span left out", func() bool { return r.logged(earlySkipMsg) })
		r.e.stop()
		if len(r.spanDirs()) != 0 {
			t.Errorf("staged %v from a misaligned VOD", r.spanDirs())
		}
	})
}

// TestEarlyFetchWaitsOfflineAndOnAFullDisk: nothing is asked of Twitch while
// the device is offline or the staging volume is at disk_critical, each looked
// at again every 30 s; a fetch that goes offline mid-span stops between
// segments and goes on where it stopped.
//
// Mutants: the offline gate dropped, or the disk gate; the wait not passed to
// fetchSpan (segments fetched while offline); a different recheck period.
func TestEarlyFetchWaitsOfflineAndOnAFullDisk(t *testing.T) {
	r := newEarlyRig(t)
	r.online = false
	rechecks, sawRequests, midSpan := 0, false, -1
	r.onSleep = func(d time.Duration) bool {
		if d != 30*time.Second {
			t.Errorf("waited %v, want rechecks every 30 s", d)
			return true
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		rechecks++
		if midSpan < 0 && (r.finds > 0 || len(r.fetched) > 0) {
			sawRequests = true
		}
		switch {
		case midSpan >= 0:
			if len(r.fetched) != midSpan {
				t.Errorf("fetched %v while offline mid-span", r.fetched)
			}
			r.online = true
		case rechecks == 2:
			r.online, r.critical = true, true
		case rechecks == 4:
			r.critical = false
		}
		return true
	}
	r.onFetch = func(name string) {
		if name == "3" {
			r.mu.Lock()
			r.online, midSpan = false, len(r.fetched)
			r.mu.Unlock()
		}
	}
	r.part(0, 85, 145)
	r.begin(t)
	r.e.partStarted()
	waitFor(t, "the opening", func() bool { return len(r.completeSpans()) == 1 })
	r.mu.Lock()
	defer r.mu.Unlock()
	if sawRequests || rechecks < 5 {
		t.Errorf("requests while waiting %v, rechecks %d", sawRequests, rechecks)
	}
	if strings.Join(r.fetched, ",") != "9,8,0,1,2,3,4,5,6,7,8" { // 9 and 8 place the part
		t.Errorf("fetched %v, want the two that place the part, then each segment once in order", r.fetched)
	}
}

// TestEarlyFetchOutlivesAPanic: a panic in the fetcher is logged, and stop and
// partStarted still return.
//
// Mutants: the recover removed (the test binary dies); partStarted blocking
// once the goroutine is gone.
func TestEarlyFetchOutlivesAPanic(t *testing.T) {
	r := newEarlyRig(t)
	r.findVod = func(int) (string, error) { panic("boom") }
	r.part(0, 85, 145)
	r.begin(t)
	r.e.partStarted()
	waitFor(t, "the panic logged", func() bool { _, ok := r.jlog.field(earlyPanicMsg, "panic"); return ok })
	done := make(chan struct{})
	go func() {
		r.e.partStarted()
		r.e.partStarted()
		r.e.stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stop or partStarted did not return after a panic")
	}
}

// TestEarlyFetchStopReturnsMidRequest: stop cancels a request in flight
// instead of waiting it out, and every method is safe on a nil fetcher.
//
// Mutants: the requests run on a context stop does not cancel; stop not
// waiting for the goroutine; a nil receiver dereferenced.
func TestEarlyFetchStopReturnsMidRequest(t *testing.T) {
	r := newEarlyRig(t)
	inFlight, returned := make(chan struct{}), make(chan struct{})
	r.f.findVod = func(ctx context.Context, _ string, _, _ time.Time) (string, error) {
		close(inFlight)
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond) // a slow return: stop must wait for it
		close(returned)
		return "", ctx.Err()
	}
	r.part(0, 85, 145)
	r.begin(t)
	r.e.partStarted()
	within(t, inFlight, "the lookup")
	stopped := make(chan struct{})
	go func() { r.e.stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stop did not cancel the request in flight")
	}
	select {
	case <-returned:
	default:
		t.Error("stop returned before the fetcher did")
	}

	var e *earlyGapFetcher
	e.partStarted()
	e.recording("chunked")
	e.stop()
}

// TestEarlyFetchExtendsAGrownHole: a hole that grew after part of it was
// staged gets a span for the part it grew by, starting in the VOD where the
// staged one ends, not again from the hole's start.
//
// Mutant: the remainder cut from spanRange's whole-hole range (segments 14 and
// 15 fetched twice).
func TestEarlyFetchExtendsAGrownHole(t *testing.T) {
	r := newEarlyRig(t)
	r.part(0, 0, 145)
	r.part(1, 170, 200)
	start := r.start.Format(time.RFC3339)
	stageSpan(t, r.dir, stagedSpan{Span: gapSpan{FromMs: r.at(145).UnixMilli(), ToMs: r.at(165).UnixMilli(), Kind: gapKindLost, AfterPart: 0},
		StreamStart: start, VodID: "555", Variant: "chunked", VodFromSec: 143, VodToSec: 165, NextSec: 170, Complete: true}, segMedia(14, 16))
	r.begin(t)
	r.e.partStarted()
	waitFor(t, "the remainder", func() bool { return len(r.completeSpans()) == 2 })
	grown := r.completeSpans()[1]
	if !near(grown.VodFromSec, 165, 0.01) || !near(grown.VodToSec, 170, 0.01) || stagedMedia(t, grown) != segMedia(16, 16) {
		t.Errorf("remainder %v-%v holds %q, want 165-170, segment 16", grown.VodFromSec, grown.VodToSec, stagedMedia(t, grown))
	}
}

// TestResumedCaptureContinuesItsStagedSpan: a capture that resumes after a
// restart continues the stretch it had partly fetched, in the same directory,
// from the VOD and rendition its record names, whatever is recorded now. A VOD
// that has not yet reached the rest of the stretch is waited for on the
// backoff, not counted as a failure.
//
// Mutants: the partial record ignored (a second directory, segments 0-2
// fetched again); the rendition taken from what is recorded now (720p60, which
// this VOD does not serve); a VOD that has not reached further logged as a
// failure.
func TestResumedCaptureContinuesItsStagedSpan(t *testing.T) {
	r := newEarlyRig(t)
	r.part(0, 85, 145)
	stageSpan(t, r.dir, stagedSpan{Span: gapSpan{FromMs: r.start.UnixMilli(), ToMs: r.at(85).UnixMilli(), Kind: gapKindLateStart, AfterPart: -1},
		StreamStart: r.start.Format(time.RFC3339), VodID: "555", Variant: "chunked", VodFromSec: 0, VodToSec: 85, NextSec: 30,
		Duration: 30, Checked: "earlier"}, segMedia(0, 2))
	r.segs = 6 // the VOD reaches 60 s of the 85 for now
	r.onSleep = func(time.Duration) bool {
		r.mu.Lock()
		r.segs = 30
		r.mu.Unlock()
		return true
	}
	r.begin(t)
	r.e.recording("720p60")
	r.e.partStarted()
	waitFor(t, "the opening", func() bool { return len(r.completeSpans()) == 1 })
	if dirs := r.spanDirs(); len(dirs) != 1 {
		t.Errorf("span dirs %v, want the one resumed", dirs)
	}
	if got := stagedMedia(t, r.completeSpans()[0]); got != segMedia(0, 8) {
		t.Errorf("media %q, want segments 0-8 once", got)
	}
	if strings.Join(r.fetched, ",") != "3,4,5,6,7,8" {
		t.Errorf("fetched %v, want 3-8", r.fetched)
	}
	if got := r.backoffs(); fmt.Sprint(got) != fmt.Sprint([]time.Duration{time.Minute}) {
		t.Errorf("waits %v, want one of 1m while the VOD grew", got)
	}
	if _, failed := r.jlog.field("gap-fill: the early fetch failed; it tries again later", "err"); failed {
		t.Error("a VOD that had not reached further was logged as a failure")
	}
}

// TestCaptureFinishesWhileEveryVodRequestFails: a live capture whose early
// fetcher meets nothing but errors, and a lookup that hangs until it is
// cancelled, finishes as it does with no fetcher: Finished, the same parts,
// the same gap-fill plan, and promptly.
//
// Mutants: a fetcher failure returned into the capture; the fetcher not
// stopped before the finalize, or stopped without cancelling its requests
// (the capture hangs on the lookup).
func TestCaptureFinishesWhileEveryVodRequestFails(t *testing.T) {
	run := func(t *testing.T, filler func() *twitchGapFiller) (*database.Job, *twitchGapFillPlan) {
		h := newEndVerdictHarness(t, "tw_early_fails")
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
		h.o.newGapFiller = filler

		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		began := time.Now()
		if err := h.o.ExecuteTwitch(ctx, h.jobCtx, h.variant, false, nil); err != nil {
			t.Fatalf("ExecuteTwitch = %v", err)
		}
		if took := time.Since(began); took > 30*time.Second {
			t.Errorf("the capture took %v", took)
		}
		job, _ := h.db.GetJob(h.job.ID)
		g, err := h.db.GetGapFill(h.job.ID)
		if err != nil || g == nil {
			t.Fatalf("no gap-fill plan kept (%v)", err)
		}
		var plan twitchGapFillPlan
		if err := json.Unmarshal([]byte(g.Plan), &plan); err != nil {
			t.Fatal(err)
		}
		return job, &plan
	}
	fail := errors.New("refused")
	wantJob, wantPlan := run(t, nil)
	gotJob, gotPlan := run(t, func() *twitchGapFiller {
		return &twitchGapFiller{
			logger: &captureLogger{},
			findVod: func(ctx context.Context, _ string, _, _ time.Time) (string, error) {
				<-ctx.Done()
				return "", fail
			},
			vodInfo:     func(context.Context, string) (*twitch.TwitchVodInfo, error) { return nil, fail },
			vodVariants: func(context.Context, string) ([]twitch.TwitchHLSVariant, error) { return nil, fail },
			fetch:       func(context.Context, string) ([]byte, error) { return nil, fail },
			mux:         func(context.Context, string, string) error { return fail },
			startPTS:    func(context.Context, string) (float64, error) { return 0, fail },
		}
	})
	if gotJob.Status != database.StatusFinished || len(gotJob.Segments) != len(wantJob.Segments) {
		t.Errorf("job %s with %d parts, want %s with %d", gotJob.Status, len(gotJob.Segments), wantJob.Status, len(wantJob.Segments))
	}
	for i := range min(len(gotJob.Segments), len(wantJob.Segments)) {
		if filepath.Base(gotJob.Segments[i].FilePath) != filepath.Base(wantJob.Segments[i].FilePath) {
			t.Errorf("part %d is %s, want %s", i, gotJob.Segments[i].FilePath, wantJob.Segments[i].FilePath)
		}
	}
	if fmt.Sprint(gotPlan.Spans) != fmt.Sprint(wantPlan.Spans) {
		t.Errorf("plan spans %+v, want %+v", gotPlan.Spans, wantPlan.Spans)
	}
}

// TestEarlyGapFetchIsWired pins the wiring the harnesses cannot see: the
// worker hands the orchestrator its filler, and ExecuteTwitch wakes the
// fetcher at start and at each part's first segment, names each adopted
// rendition, and stops it once the part muxes have landed.
//
// Mutant: any one of those lines removed.
func TestEarlyGapFetchIsWired(t *testing.T) {
	for file, lines := range map[string][]string{
		"worker.go": {"orchestrator.newGapFiller = w.newTwitchGapFiller"},
		"orchestrator_twitch.go": {
			"early = o.startEarlyGapFetch(parentCtx, jobCtx, variant)",
			"defer early.stop()",
			"early.partStarted()",
			"woke.Do(early.partStarted)",
			"early.recording(v.Name)",
			"segmentMuxWg.Wait()\n\tearly.stop()",
		},
	} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		text := strings.ReplaceAll(string(src), "\r\n", "\n")
		for _, l := range lines {
			if !strings.Contains(text, l) {
				t.Errorf("%s no longer carries %q", file, l)
			}
		}
	}
}

// TestStagingCriticalReadsTheStagingVolume: the worker's filler reads the
// staging directory's volume against disk_critical, and leaves the admission
// gate's memory of it alone.
//
// Mutants: the output volume read instead; stagingNotClear written.
func TestStagingCriticalReadsTheStagingVolume(t *testing.T) {
	w, _ := testWorkerSetup(t)
	w.cfg.Disk.CriticalPercent = 95
	w.cfg.Paths.OutputDirectory = filepath.Join(t.TempDir(), "out")
	staging := w.cfg.Paths.EffectiveStagingDir()
	full := false
	w.diskSpace = func(path string) (*disk.DiskSpace, error) {
		if path == staging && full {
			return &disk.DiskSpace{UsedPct: 99}, nil
		}
		return &disk.DiskSpace{UsedPct: 10}, nil
	}
	f := w.newTwitchGapFiller()
	if f.stagingCritical == nil || f.stagingCritical() {
		t.Fatal("staging read critical at 10%")
	}
	full = true
	if !f.stagingCritical() {
		t.Error("staging at 99% not read critical")
	}
	if w.stagingNotClear.Load() {
		t.Error("the admission gate's memory was written")
	}
}

// TestEarlyFetchRereadsAReusedPartsTimestamp: a short part discarded at a
// quality change leaves its directory, and its index, to the next part. That
// part's first timestamp is read afresh, not taken from the one before.
//
// Mutant: the timestamp kept by part index alone (the new part reads as
// misaligned and the rest of the opening is never fetched).
func TestEarlyFetchRereadsAReusedPartsTimestamp(t *testing.T) {
	r := newEarlyRig(t)
	r.part(0, 85, 95)
	r.begin(t)
	r.e.partStarted()
	waitFor(t, "the opening", func() bool { return len(r.completeSpans()) == 1 })

	r.part(0, 100, 145) // the short part set aside; the next one starts at 100 s
	r.e.partStarted()
	waitFor(t, "the rest of the opening", func() bool { return len(r.completeSpans()) == 2 })
	rest := r.completeSpans()[1]
	if !near(rest.VodFromSec, 85, 0.01) || !near(rest.VodToSec, 100, 0.01) || stagedMedia(t, rest) != segMedia(8, 9) {
		t.Errorf("rest %v-%v holds %q, want 85-100, segments 8-9", rest.VodFromSec, rest.VodToSec, stagedMedia(t, rest))
	}
}

// TestEarlyFetchStopsAtARefusedSegmentAndComesBack: a segment the growing VOD
// refuses stops the span there, partial, as a failure logged once; the next
// look continues it in the same directory. A completed span resets the
// backoff, and a VOD that has not reached a later span is a wait, not a
// failure.
//
// Mutants: the backoff not reset after a span completes (the second wait is
// 2m); errSpanStopped not a failure (no backoff, no line); the not-reached
// wait logged as a failure; the start logged again on each resume; the
// refused segment skipped (a hole in the span's media).
func TestEarlyFetchStopsAtARefusedSegmentAndComesBack(t *testing.T) {
	r := newEarlyRig(t)
	r.segs = 17 // the hole after part 0 ends past it
	r.refuse = map[string]bool{"4": true}
	r.onSleep = func(time.Duration) bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		switch len(r.sleeps) {
		case 1:
			r.refuse = nil
		case 2:
			r.segs = 30
		}
		return true
	}
	r.part(0, 85, 145)
	r.part(1, 165, 200)
	r.begin(t)
	r.e.partStarted()
	waitFor(t, "both spans", func() bool { return len(r.completeSpans()) == 2 })
	if got := r.backoffs(); fmt.Sprint(got) != fmt.Sprint([]time.Duration{time.Minute, time.Minute}) {
		t.Errorf("waits %v, want 1m after the refusal and 1m again after the opening completed", got)
	}
	if dirs := r.spanDirs(); len(dirs) != 2 {
		t.Errorf("span dirs %v, want two", dirs)
	}
	if got := stagedMedia(t, r.completeSpans()[0]); got != segMedia(0, 8) {
		t.Errorf("opening holds %q, want segments 0-8", got)
	}
	count := func(msg string) (n int) {
		for _, line := range r.jlog.lines() {
			if line[0] == msg {
				n++
			}
		}
		return n
	}
	if n := count("gap-fill: the early fetch failed; it tries again later"); n != 1 {
		t.Errorf("%d failure lines, want the refusal's alone", n)
	}
	if n := count(earlyStartedMsg); n != 2 {
		t.Errorf("%d start lines, want one per span", n)
	}
}

// TestEarlyFetchRetriesAPlacementThatCanPass: a span placed inexactly because
// a part's first timestamp could not be read yet, or because the growing VOD
// refused the segments to align with, waits on the backoff and is fetched at
// a later look, though no part starts in between.
//
// Mutant: an inexact placement skipped for good (the opening is never
// fetched early on a capture that never splits).
func TestEarlyFetchRetriesAPlacementThatCanPass(t *testing.T) {
	t.Run("a failed probe", func(t *testing.T) {
		r := newEarlyRig(t)
		r.segs = 9       // the first look's VOD stops short of the span
		r.probeFails = 2 // the first two looks cannot read part 0's timestamp
		r.onSleep = func(time.Duration) bool {
			r.mu.Lock()
			r.segs = 30
			r.mu.Unlock()
			return true
		}
		r.part(0, 85, 145)
		r.begin(t)
		r.e.partStarted()
		waitFor(t, "the opening", func() bool { return len(r.completeSpans()) == 1 })
		if got := r.backoffs(); fmt.Sprint(got) != fmt.Sprint([]time.Duration{time.Minute, 2 * time.Minute}) {
			t.Errorf("waits %v, want 1m (VOD short), then 2m (no timestamp)", got)
		}
		if got := stagedMedia(t, r.completeSpans()[0]); got != segMedia(0, 8) {
			t.Errorf("opening holds %q, want segments 0-8", got)
		}
	})
	t.Run("refused alignment segments", func(t *testing.T) {
		r := newEarlyRig(t)
		r.refuse = map[string]bool{}
		for i := 6; i <= 12; i++ { // every segment that could place part 0
			r.refuse[strconv.Itoa(i)] = true
		}
		r.onSleep = func(time.Duration) bool {
			r.mu.Lock()
			r.refuse = nil
			r.mu.Unlock()
			return true
		}
		r.part(0, 85, 145)
		r.begin(t)
		r.e.partStarted()
		waitFor(t, "the opening", func() bool { return len(r.completeSpans()) == 1 })
		if got := r.backoffs(); fmt.Sprint(got) != fmt.Sprint([]time.Duration{time.Minute}) {
			t.Errorf("waits %v, want one of 1m", got)
		}
		if dirs := r.spanDirs(); len(dirs) != 1 {
			t.Errorf("span dirs %v, want one: nothing is staged from a placement by the wall clock", dirs)
		}
	})
}

// TestEarlyFetchGoesPastAStuckSpan: an oldest span stuck at a segment the VOD
// refuses does not hold up a later hole, which is fetched in the same look.
//
// Mutant: the look ended at the first span that waits.
func TestEarlyFetchGoesPastAStuckSpan(t *testing.T) {
	r := newEarlyRig(t)
	r.refuse = map[string]bool{"4": true}
	var holeDone, openingPartial bool
	waited := make(chan struct{})
	var once sync.Once
	r.onSleep = func(time.Duration) bool {
		once.Do(func() {
			for _, s := range readStagedSpans(r.dir, r.start.Format(time.RFC3339)).Spans {
				switch s.Span.Kind {
				case gapKindLost:
					holeDone = s.Complete
				case gapKindLateStart:
					openingPartial = !s.Complete && s.Bytes > 0
				}
			}
			close(waited)
		})
		return false
	}
	r.part(0, 85, 145)
	r.part(1, 165, 200)
	r.begin(t)
	r.e.partStarted()
	within(t, waited, "the backoff")
	if !holeDone || !openingPartial {
		t.Errorf("at the first backoff: hole complete %v, opening partial %v; want both", holeDone, openingPartial)
	}
}

// TestEarlyFetchStopLineNamesItsSpans: a capture that ends during the first
// look says why each span it leaves was not fetched, the one in flight and
// the one not reached alike.
//
// Mutants: the line's reason left as the last one set; the cancelled lookup
// logged as a failure.
func TestEarlyFetchStopLineNamesItsSpans(t *testing.T) {
	r := newEarlyRig(t)
	inFlight := make(chan struct{})
	r.f.findVod = func(ctx context.Context, _ string, _, _ time.Time) (string, error) {
		close(inFlight)
		<-ctx.Done()
		return "", ctx.Err()
	}
	r.part(0, 85, 145)
	r.part(1, 165, 200)
	r.begin(t)
	r.e.partStarted()
	within(t, inFlight, "the lookup")
	r.e.stop()
	spans, _ := r.jlog.field(earlyLeftMsg, "spans")
	reason, _ := r.jlog.field(earlyLeftMsg, "reason")
	if _, failed := r.jlog.field("gap-fill: the early fetch failed; it tries again later", "err"); failed {
		t.Error("the stop was logged as a failure")
	}
	if spans != 2 || !strings.Contains(fmt.Sprint(reason), earlyInterrupted) || !strings.Contains(fmt.Sprint(reason), earlyNotReached) {
		t.Errorf("stop's line: %v spans, reason %q; want 2, naming the span in flight and the one not reached", spans, reason)
	}
}

// TestPlacementCanPass: an inexact placement is worth another look only when
// each end of the span is bounded by a part that has a first timestamp or the
// media to read one from.
//
// Mutants: always true (a span that can never be placed backs off for the
// rest of the stream); the media check dropped (a failed probe ends the
// span's early fetch); a part not beside the span consulted; an end no part
// bounds read as one that may pass (the piece before a staged span, a part
// since gone).
func TestPlacementCanPass(t *testing.T) {
	pts := 1.0
	hole := gapSpan{FromMs: ms(10 * time.Second), ToMs: ms(20 * time.Second), Kind: gapKindLost, AfterPart: 0}
	part := func(idx int, from time.Duration, media bool, p *float64) stagedPartCoverage {
		c := covPart(idx, from, from+5*time.Second, false)
		c.HasMedia, c.StartPTS = media, p
		return c
	}
	for _, tc := range []struct {
		name  string
		parts []stagedPartCoverage
		want  bool
	}{
		{"both read", []stagedPartCoverage{part(0, 5*time.Second, true, &pts), part(1, 20*time.Second, true, &pts)}, true},
		{"next not read yet", []stagedPartCoverage{part(0, 5*time.Second, true, &pts), part(1, 20*time.Second, true, nil)}, true},
		{"previous muxed away unread", []stagedPartCoverage{part(0, 5*time.Second, false, nil), part(1, 20*time.Second, true, &pts)}, false},
		{"next muxed away unread", []stagedPartCoverage{part(0, 5*time.Second, true, &pts), part(1, 20*time.Second, false, nil)}, false},
		{"an unrelated part unread", []stagedPartCoverage{part(0, 5*time.Second, true, &pts), part(1, 20*time.Second, true, &pts), part(2, 40*time.Second, false, nil)}, true},
		{"no part starts where it ends", []stagedPartCoverage{part(0, 5*time.Second, true, &pts), part(1, 25*time.Second, true, &pts)}, false},
		{"the part it follows is gone", []stagedPartCoverage{part(1, 20*time.Second, true, &pts)}, false},
	} {
		if got := placementCanPass(hole, tc.parts); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestEarlyFetchSkipsASpanThatCanNeverBePlaced: the piece of a hole before a
// staged stretch ends where no part starts, so it can never be placed
// exactly. It is left to the after-stream fill without arming the backoff,
// and a new hole is fetched as soon as its part starts.
//
// Mutant: such a piece read as one that may pass (every look backs off, and
// a new hole waits out the backoff).
func TestEarlyFetchSkipsASpanThatCanNeverBePlaced(t *testing.T) {
	r := newEarlyRig(t)
	r.part(0, 0, 145)
	r.part(1, 170, 200)
	stageSpan(t, r.dir, stagedSpan{Span: gapSpan{FromMs: r.at(155).UnixMilli(), ToMs: r.at(170).UnixMilli(), Kind: gapKindLost, AfterPart: 0},
		StreamStart: r.start.Format(time.RFC3339), VodID: "555", Variant: "chunked", VodFromSec: 153, VodToSec: 170, NextSec: 170, Complete: true}, segMedia(15, 16))
	r.begin(t)
	r.e.partStarted()
	waitFor(t, "the piece left out", func() bool { return r.logged(earlySkipMsg) })

	r.part(2, 220, 250) // a new 20 s hole after part 1
	r.e.partStarted()
	waitFor(t, "the new hole", func() bool { return len(r.completeSpans()) == 2 })
	if got := stagedMedia(t, r.completeSpans()[1]); got != segMedia(19, 21) {
		t.Errorf("new hole holds %q, want segments 19-21", got)
	}
	if got := r.backoffs(); len(got) != 0 {
		t.Errorf("waits %v, want none: nothing left can be fetched later", got)
	}
}
