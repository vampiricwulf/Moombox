package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/config"
	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/twitch"
)

// The spans most finish tests use: tw_1's capture joined at 25 s and lost
// 40-50 s, the recording a single file.
var (
	finishOpening = gapSpan{FromMs: ms(0), ToMs: ms(25 * time.Second), Kind: gapKindLateStart, AfterPart: -1}
	finishLost    = gapSpan{FromMs: ms(40 * time.Second), ToMs: ms(50 * time.Second), Kind: gapKindLost, AfterPart: 0}
	finishParts   = []stagedPartCoverage{covPart(0, 25*time.Second, 40*time.Second, false), covPart(1, 50*time.Second, time.Minute, false)}
)

// stagedRig is gapFillFixture with a staging directory the filler reads as
// tw_1's.
func stagedRig(t *testing.T) (*gapFillFixture, string) {
	t.Helper()
	f := newGapFillFixture(t)
	staging := filepath.Join(t.TempDir(), "tw_1")
	if err := os.MkdirAll(staging, 0o755); err != nil {
		t.Fatal(err)
	}
	f.filler.stagingDir = func(string) string { return staging }
	return f, staging
}

// stageGap stages sp for the broadcast that began at gapStart, in the
// fixture's chunked rendition of VOD 555: media over VOD fromSec-toSec,
// fetched up to nextSec.
func stageGap(t *testing.T, staging string, sp gapSpan, fromSec, toSec, nextSec float64, media string, complete bool) *stagedSpan {
	t.Helper()
	s := stageSpan(t, staging, stagedSpan{Span: sp, StreamStart: gapStart.Format(time.RFC3339), VodID: "555", Variant: "chunked",
		Width: 1920, Height: 1080, FPS: 60, VodFromSec: fromSec, VodToSec: toSec}, media)
	if err := s.update(func() {
		s.NextSec, s.Duration, s.Complete = nextSec, nextSec-fromSec, complete
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

// lookAt runs one look at tw_1's plan at now.
func (f *gapFillFixture) lookAt(t *testing.T, now time.Time) {
	t.Helper()
	row, err := f.db.GetGapFill("tw_1")
	if err != nil || row == nil {
		t.Fatalf("no plan to look at: %v", err)
	}
	f.filler.step(context.Background(), *row, now)
}

// noTwitch fails the test on any request to Twitch.
func noTwitch(t *testing.T, f *gapFillFixture) {
	f.filler.findVod = func(context.Context, string, time.Time, time.Time) (string, error) {
		t.Error("the archive VOD was looked up")
		return "", errors.New("unexpected")
	}
	f.filler.fetch = func(_ context.Context, url string) ([]byte, error) {
		t.Errorf("fetched %s", url)
		return nil, errors.New("unexpected")
	}
}

func partNames(job *database.Job) string {
	var names []string
	for _, s := range job.Segments {
		names = append(names, filepath.Base(s.FilePath))
	}
	return strings.Join(names, " | ")
}

func gapDirExists(staging string) bool {
	_, err := os.Stat(filepath.Join(staging, gapFillDir))
	return err == nil
}

// TestStagedSpansAreAddedWithoutTheVod: every staged span complete, so the
// finish asks nothing of Twitch: each media file is muxed beside the archive,
// cut to the bytes its record vouches for, and added in one commit in time
// order. output_file stays the recording and gapfill/ goes.
//
// Mutants: the VOD looked up although every span is complete; media muxed
// whole (the bytes a kill left past the record's are in the part);
// removeAddedSpans not called (gapfill/ stays); the parts not keyed by their
// spans' starts (the lost stretch sorts before the recording); the rendition
// taken from the plan instead of the span (width lost).
func TestStagedSpansAreAddedWithoutTheVod(t *testing.T) {
	f, staging := stagedRig(t)
	noTwitch(t, f)
	f.plan(t, finishParts, []gapSpan{finishOpening, finishLost}, gapStart.Add(25*time.Hour))
	opening := stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)
	stageGap(t, staging, finishLost, 39, 50, 50, "[l]", true)
	// A kill after a write and before the record's save leaves bytes past Bytes.
	mf, err := os.OpenFile(filepath.Join(opening.dir, gapMediaFile), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	mf.WriteString("JUNK")
	mf.Close()

	f.lookAt(t, gapStart.Add(70*time.Minute))

	job, _ := f.db.GetJob("tw_1")
	want := "Streamer - Big day - recovered1.mp4 | Streamer - Big day.mp4 | Streamer - Big day - recovered2.mp4"
	if got := partNames(job); got != want {
		t.Fatalf("parts %s, want %s", got, want)
	}
	if data, _ := os.ReadFile(job.Segments[0].FilePath); string(data) != "MP4[o]" {
		t.Errorf("the opening holds %q, want the staged media up to its record's bytes", data)
	}
	if data, _ := os.ReadFile(job.Segments[2].FilePath); string(data) != "MP4[l]" {
		t.Errorf("the lost stretch holds %q", data)
	}
	if s := job.Segments[0]; s.UnixStart != gapStart.Unix() || s.DurationSeconds != 26 || s.Quality != "chunked" || s.VideoWidth == nil || *s.VideoWidth != 1920 {
		t.Errorf("opening part %+v, want it from the broadcast's start, 26 s of chunked at 1920 wide", s)
	}
	if job.OutputFile != f.archive {
		t.Errorf("output_file %q, want the recording", job.OutputFile)
	}
	if gapDirExists(staging) {
		t.Error("gapfill/ is still there after its footage was added")
	}
	if o := f.outcome(t); o == nil || o.State != GapFillFilled || o.Spans != 2 || o.Reason != "" {
		t.Errorf("outcome %+v, want filled, 2 spans", o)
	}
}

// TestPartialSpanContinuesFromTheFinalVod: a span fetched partly while live
// continues from its record's next segment once the VOD is final, and the
// whole stretch is added in one commit.
//
// Mutants: the partial span added as it stands without asking the VOD (one
// segment); the fetch started over from the span's start (segment 0 twice).
func TestPartialSpanContinuesFromTheFinalVod(t *testing.T) {
	f, staging := stagedRig(t)
	f.plan(t, []stagedPartCoverage{covPart(0, 25*time.Second, time.Minute, false)}, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
	stageGap(t, staging, finishOpening, 0, 26, 10, "[v0]", false)

	f.lookAt(t, gapStart.Add(70*time.Minute))

	job, _ := f.db.GetJob("tw_1")
	if len(job.Segments) != 2 {
		t.Fatalf("parts %s, want the opening and the recording", partNames(job))
	}
	if data, _ := os.ReadFile(job.Segments[0].FilePath); string(data) != "MP4[v0][v1][v2]" {
		t.Errorf("the opening holds %q, want the staged segment and the two the final VOD added", data)
	}
	if o := f.outcome(t); o == nil || o.State != GapFillFilled || o.Spans != 1 || o.Reason != "" {
		t.Errorf("outcome %+v, want filled, 1 span", o)
	}
}

// TestPartialSpanIsAddedWhenTheVodIsGone: the VOD was deleted with one span
// partly fetched. Before the deadline the plan waits for it; at the last look
// everything staged is added, the partial span as the stretch it holds, and
// the reason says so.
//
// Mutants: the last look settled as "kept" like a plan with nothing staged
// (the footage is never added); the partial span left out; the reason not
// naming it.
func TestPartialSpanIsAddedWhenTheVodIsGone(t *testing.T) {
	f, staging := stagedRig(t)
	f.vodID = ""
	f.plan(t, finishParts, []gapSpan{finishOpening, finishLost}, gapStart.Add(25*time.Hour))
	stageGap(t, staging, finishOpening, 0, 26, 10, "[v0]", false)
	stageGap(t, staging, finishLost, 39, 50, 50, "[l]", true)

	f.lookAt(t, gapStart.Add(70*time.Minute))
	if f.row(t) == nil {
		t.Fatal("the plan settled before its deadline")
	}
	if job, _ := f.db.GetJob("tw_1"); len(job.Segments) != 0 {
		t.Fatalf("parts %s added before the deadline", partNames(job))
	}

	f.lookAt(t, gapStart.Add(26*time.Hour))
	job, _ := f.db.GetJob("tw_1")
	if len(job.Segments) != 3 {
		t.Fatalf("parts %s, want the partial opening, the recording and the lost stretch", partNames(job))
	}
	first := job.Segments[0]
	if data, _ := os.ReadFile(first.FilePath); string(data) != "MP4[v0]" || first.UnixStart != gapStart.Unix() || first.UnixEnd != gapStart.Add(10*time.Second).Unix() {
		t.Errorf("first part %+v holding %q, want the 10 s fetched from the broadcast's start", first, data)
	}
	o := f.outcome(t)
	if o == nil || o.State != GapFillFilled || o.Spans != 2 || !strings.Contains(o.Reason, "1 of 2 spans") || !strings.Contains(o.Reason, "partly") {
		t.Errorf("outcome %+v, want filled, 2 spans, naming 1 of 2 as only partly recovered", o)
	}
}

// TestAStagedSpanNoLongerWantedIsStillAdded: an ad break was staged, then
// the channel stopped filling ad breaks, so the plan lists the opening only.
// The staged ad break is still added: it can be the only copy.
//
// Mutant: the finish working on the plan's spans only.
func TestAStagedSpanNoLongerWantedIsStillAdded(t *testing.T) {
	f, staging := stagedRig(t)
	noTwitch(t, f)
	f.plan(t, finishParts, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
	stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)
	adBreak := finishLost
	adBreak.Kind = gapKindAdBreak
	stageGap(t, staging, adBreak, 39, 50, 50, "[a]", true)

	f.lookAt(t, gapStart.Add(70*time.Minute))

	job, _ := f.db.GetJob("tw_1")
	if len(job.Segments) != 3 {
		t.Fatalf("parts %s, want both staged spans and the recording", partNames(job))
	}
	if data, _ := os.ReadFile(job.Segments[2].FilePath); string(data) != "MP4[a]" {
		t.Errorf("the last part holds %q, want the ad break", data)
	}
}

// TestOneCommitWaitsForTheTail: the opening is staged, the tail is not and
// the VOD is not final yet. Nothing is added until the tail can be cut too,
// then both go in one commit.
//
// Mutant: each span committed as it is ready (the opening is added on the
// first look).
func TestOneCommitWaitsForTheTail(t *testing.T) {
	f, staging := stagedRig(t)
	f.endList = false
	tail := gapSpan{FromMs: ms(40 * time.Second), Kind: gapKindTail, AfterPart: 0}
	f.plan(t, []stagedPartCoverage{covPart(0, 25*time.Second, 40*time.Second, false)}, []gapSpan{finishOpening, tail}, gapStart.Add(25*time.Hour))
	stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)

	f.lookAt(t, gapStart.Add(70*time.Minute))
	if job, _ := f.db.GetJob("tw_1"); len(job.Segments) != 0 {
		t.Fatalf("parts %s added while the tail waits", partNames(job))
	}
	if f.row(t) == nil {
		t.Fatal("the plan settled while the tail waits")
	}

	f.endList = true
	f.lookAt(t, gapStart.Add(80*time.Minute))
	job, _ := f.db.GetJob("tw_1")
	want := "Streamer - Big day - recovered1.mp4 | Streamer - Big day.mp4 | Streamer - Big day - recovered2.mp4"
	if got := partNames(job); got != want {
		t.Fatalf("parts %s, want %s", got, want)
	}
	if data, _ := os.ReadFile(job.Segments[2].FilePath); string(data) != "MP4[v3][v4][v5]" {
		t.Errorf("the tail holds %q, want the VOD from 39 s to its end", data)
	}
	if o := f.outcome(t); o == nil || o.State != GapFillFilled || o.Spans != 2 {
		t.Errorf("outcome %+v, want filled, 2 spans", o)
	}
}

// TestAFullDiskNeverEndsAStagedPlan: with the output volume critically full a
// plan with staged footage waits, before its deadline and after it, and is
// looked at again within three hours. Nothing is added onto the full volume.
//
// Mutant: the finish's disk hold removed (parts are added onto a full volume
// and the plan settles). Step's own hold of the last look is not pinned here:
// the finish's hold covers that look too.
func TestAFullDiskNeverEndsAStagedPlan(t *testing.T) {
	f, staging := stagedRig(t)
	noTwitch(t, f)
	f.filler.diskCritical = func() bool { return true }
	f.plan(t, finishParts, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
	stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)

	for _, now := range []time.Time{gapStart.Add(70 * time.Minute), gapStart.Add(26 * time.Hour)} {
		f.lookAt(t, now)
		if f.row(t) == nil {
			t.Fatalf("at %s the plan settled on a full disk: %+v", now, f.outcome(t))
		}
		g, _ := f.db.GetGapFill("tw_1")
		if next, _ := time.Parse(time.RFC3339, g.NextCheckAt); next.After(now.Add(3 * time.Hour)) {
			t.Errorf("at %s the next look is %s, more than 3 h away", now, g.NextCheckAt)
		}
		if job, _ := f.db.GetJob("tw_1"); len(job.Segments) != 0 {
			t.Fatalf("parts %s added onto a full volume", partNames(job))
		}
	}
	if !stagedGapFootage(staging) {
		t.Error("the staged footage is gone")
	}
}

// TestASpanThatNeverMuxesDoesNotHoldTheOthers: the opening fails to mux on
// every look. Before the deadline nothing is added and each failure is
// counted in its record; once it has three, looks before the deadline mux
// nothing. At the last look the lost stretch is added without it, the plan
// settles, and the opening's footage stays in staging, named in the reason.
//
// Mutants: the failures not saved (never three); the other spans held for
// good; the failed span's footage removed; the reason without the folder;
// the others re-muxed on every look only to be undone.
func TestASpanThatNeverMuxesDoesNotHoldTheOthers(t *testing.T) {
	f, staging := stagedRig(t)
	noTwitch(t, f)
	muxed := 0
	mux := f.filler.mux
	f.filler.mux = func(ctx context.Context, ts, out string) error {
		muxed++
		if data, _ := os.ReadFile(ts); string(data) == "[o]" {
			return errors.New("ffmpeg failed")
		}
		return mux(ctx, ts, out)
	}
	f.plan(t, finishParts, []gapSpan{finishOpening, finishLost}, gapStart.Add(25*time.Hour))
	opening := stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)
	stageGap(t, staging, finishLost, 39, 50, 50, "[l]", true)

	for i := 1; i <= 3; i++ {
		f.lookAt(t, gapStart.Add(time.Duration(i)*time.Hour))
		if job, _ := f.db.GetJob("tw_1"); len(job.Segments) != 0 {
			t.Fatalf("look %d added %s before the deadline", i, partNames(job))
		}
		if got := savedSpan(t, opening).MuxFails; got != i {
			t.Fatalf("after look %d the record counts %d mux failures", i, got)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(f.dir, "*recovered*")); len(left) != 0 {
		t.Errorf("a look that added nothing left %v", left)
	}
	before := muxed
	f.lookAt(t, gapStart.Add(4*time.Hour))
	if muxed != before {
		t.Errorf("a look before the deadline muxed %d times with a span at three failures", muxed-before)
	}

	f.lookAt(t, gapStart.Add(26*time.Hour))
	job, _ := f.db.GetJob("tw_1")
	if got := partNames(job); got != "Streamer - Big day.mp4 | Streamer - Big day - recovered1.mp4" {
		t.Fatalf("parts %s, want the recording and the lost stretch", got)
	}
	if _, err := os.Stat(filepath.Join(opening.dir, gapMediaFile)); err != nil {
		t.Errorf("the opening's footage is gone: %v", err)
	}
	o := f.outcome(t)
	if o == nil || o.State != GapFillFilled || o.Spans != 1 || !strings.Contains(o.Reason, filepath.Join(staging, gapFillDir)) {
		t.Errorf("outcome %+v, want filled, 1 span, naming the gapfill folder", o)
	}
}

// TestCommitIsNotRepeatedAfterACrash: the parts were committed and the
// process died before the outcome was written. The next look adds nothing:
// with the staging still there it removes what was added; with the staging
// already gone it asks nothing of Twitch. Either way the plan settles as
// filled.
//
// Mutants: the staged check removed (a second recovered part is muxed); the
// step check removed (the VOD is looked up and the span cut again); the
// finish fetching before it checks (the VOD is looked up for the partial
// span).
func TestCommitIsNotRepeatedAfterACrash(t *testing.T) {
	for _, stagingLeft := range []bool{true, false} {
		t.Run(fmt.Sprintf("staging left %v", stagingLeft), func(t *testing.T) {
			f, staging := stagedRig(t)
			noTwitch(t, f)
			f.filler.mux = func(context.Context, string, string) error {
				t.Error("a part was muxed again")
				return errors.New("unexpected")
			}
			f.plan(t, finishParts, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
			if stagingLeft {
				// Partial, as at a last look with the VOD gone: nothing more is
				// fetched for parts already committed.
				stageGap(t, staging, finishOpening, 0, 26, 10, "[o]", false)
			}
			rec := filepath.Join(f.dir, "Streamer - Big day - recovered1.mp4")
			os.WriteFile(rec, []byte("MP4[o]"), 0o644)
			if err := f.db.ReplaceJobSegments("tw_1", []database.Segment{
				{SegmentIndex: 0, Filename: filepath.Base(rec), FilePath: rec, DurationSeconds: 26, UnixStart: gapStart.Unix()},
				{SegmentIndex: 1, Filename: filepath.Base(f.archive), FilePath: f.archive, DurationSeconds: 3000, UnixStart: gapStart.Add(25 * time.Second).Unix()},
			}); err != nil {
				t.Fatal(err)
			}

			f.lookAt(t, gapStart.Add(70*time.Minute))

			if job, _ := f.db.GetJob("tw_1"); len(job.Segments) != 2 {
				t.Errorf("parts %s, want the two already committed", partNames(job))
			}
			if o := f.outcome(t); o == nil || o.State != GapFillFilled || o.Spans != 1 {
				t.Errorf("outcome %+v, want filled, 1 span", o)
			}
			if gapDirExists(staging) {
				t.Error("gapfill/ is still there")
			}
		})
	}
}

// finishWorkerJob is a live Twitch job in w's database whose staging holds a
// 10 s recording at its root, coverage from 5 min in (a late start), and a
// complete staged opening.
func finishWorkerJob(t *testing.T, w *DownloadWorker, db *database.Database, id string, fields map[string]any) string {
	t.Helper()
	latchedJob(t, w, db, id, 10, false)
	all := map[string]any{"stream_start_time": gapStart.Format(time.RFC3339), "twitch_quality": "chunked"}
	for k, v := range fields {
		all[k] = v
	}
	db.UpdateJobFields(id, all)
	var stagingBase string
	w.readConfig(func(c *config.MoomboxConfig) { stagingBase = c.Paths.EffectiveStagingDir() })
	staging := filepath.Join(stagingBase, id)
	cov, _ := json.Marshal(partCoverage{StartMs: ms(5 * time.Minute), EndMs: ms(5*time.Minute + 10*time.Second)})
	if err := os.WriteFile(filepath.Join(staging, twitchCoverageFile), cov, 0o644); err != nil {
		t.Fatal(err)
	}
	stageGap(t, staging, gapSpan{FromMs: ms(0), ToMs: ms(5 * time.Minute), Kind: gapKindLateStart, AfterPart: -1}, 0, 300, 300, "[o]", true)
	w.twitchLiveness = func(context.Context, string) (*twitch.TwitchStreamInfo, error) { return nil, nil }
	return staging
}

func storedPlan(t *testing.T, db *database.Database, id string) *twitchGapFillPlan {
	t.Helper()
	g, err := db.GetGapFill(id)
	if err != nil || g == nil {
		return nil
	}
	var p twitchGapFillPlan
	if err := json.Unmarshal([]byte(g.Plan), &p); err != nil {
		t.Fatal(err)
	}
	return &p
}

// TestBootRestoresAPlanFromStaging: a Finished job whose plan.json is in its
// staging and whose row is missing (the process died between the Finished
// write and the row's) gets the row back at boot, due at once. A row that is
// there is left alone.
//
// Mutants: the boot sweep not restoring (no row); a row overwritten by the
// file (the settled outcome lost).
func TestBootRestoresAPlanFromStaging(t *testing.T) {
	w, db := testWorkerSetup(t)
	staging := finishWorkerJob(t, w, db, "tw_b", map[string]any{"status": database.StatusFinished, "download_started_at": gapStart.Format(time.RFC3339)})
	plan := &twitchGapFillPlan{JobID: "tw_b", Login: "streamer", StreamStart: gapStart.Format(time.RFC3339),
		Deadline: time.Now().Add(gapFillWindow).UTC().Format(time.RFC3339),
		Spans:    []gapSpan{{FromMs: ms(0), ToMs: ms(5 * time.Minute), Kind: gapKindLateStart, AfterPart: -1}}}
	if err := writeStagedPlan(staging, plan); err != nil {
		t.Fatal(err)
	}

	w.reclaimBootLeftovers()

	g, _ := db.GetGapFill("tw_b")
	if g == nil {
		t.Fatal("the plan row was not restored")
	}
	if next, _ := time.Parse(time.RFC3339, g.NextCheckAt); next.After(time.Now()) {
		t.Errorf("restored plan due at %s, want at once", g.NextCheckAt)
	}
	if p := storedPlan(t, db, "tw_b"); p.Outcome != nil || len(p.Spans) != 1 {
		t.Errorf("restored plan %+v, want the file's", p)
	}
	if !stagedGapFootage(staging) {
		t.Error("the boot sweep removed the staged footage")
	}

	settled := *plan
	settled.Outcome = &gapFillOutcome{State: GapFillKept, Reason: "earlier"}
	if err := saveTwitchGapFillPlan(db, &settled, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	w.reclaimBootLeftovers()
	if p := storedPlan(t, db, "tw_b"); p == nil || p.Outcome == nil {
		t.Errorf("an existing row was replaced by the file: %+v", p)
	}
}

// TestBootRemuxTakesTheStagedPlan: a capture stopped during its final mux is
// re-muxed at boot. That re-mux plans nothing itself, so it takes the plan
// from plan.json and replaces the old row with it, rather than deleting it.
//
// Mutant: the boot re-mux not reading the file (the row is deleted and the
// staged opening never added).
func TestBootRemuxTakesTheStagedPlan(t *testing.T) {
	w, db := testWorkerSetup(t)
	t.Cleanup(w.Stop)
	staging := finishWorkerJob(t, w, db, "tw_r", map[string]any{"status": database.StatusMuxing, "error": ""})
	plan := &twitchGapFillPlan{JobID: "tw_r", Login: "streamer", StreamStart: gapStart.Format(time.RFC3339),
		Deadline: time.Now().Add(gapFillWindow).UTC().Format(time.RFC3339), VariantName: "chunked",
		Spans: []gapSpan{{FromMs: ms(0), ToMs: ms(5 * time.Minute), Kind: gapKindLateStart, AfterPart: -1}}}
	if err := writeStagedPlan(staging, plan); err != nil {
		t.Fatal(err)
	}
	old := *plan
	old.Spans = nil
	old.Outcome = &gapFillOutcome{State: GapFillKept, Reason: "an earlier archive's"}
	if err := saveTwitchGapFillPlan(db, &old, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	if err := w.muxJob("tw_r", muxActionFailure, true); err != nil {
		t.Fatal(err)
	}
	w.wg.Wait()

	if j, _ := db.GetJob("tw_r"); j == nil || j.Status != database.StatusFinished {
		t.Fatalf("re-muxed row = %v (error %q), want Finished", statusOf(j), errorOf(j))
	}
	p := storedPlan(t, db, "tw_r")
	if p == nil || p.Outcome != nil || len(p.Spans) != 1 || p.Spans[0].Kind != gapKindLateStart {
		t.Fatalf("plan %+v after the boot re-mux, want the staged plan, pending", p)
	}
	if !stagedGapFootage(staging) {
		t.Error("the staged footage did not survive the re-mux's cleanup")
	}
}

// TestMuxOfACancelledCaptureAddsItsStagedOpening: the operator cancelled a
// capture whose opening was fetched early, then muxed it. The Mux plans the
// opening and no tail (owner decision FQ-2), keeps the staged footage, and
// the sweep adds the opening without asking Twitch.
//
// Mutants: the staged footage pruned by the Mux's cleanup; a tail planned for
// a cancelled capture; the production filler without its staging directory
// (nothing is added); no cleanup after the add (the staging stays).
func TestMuxOfACancelledCaptureAddsItsStagedOpening(t *testing.T) {
	w, db := testWorkerSetup(t)
	t.Cleanup(w.Stop)
	staging := finishWorkerJob(t, w, db, "tw_c", map[string]any{"status": database.StatusCancelled})

	if err := w.MuxJob("tw_c"); err != nil {
		t.Fatal(err)
	}
	w.wg.Wait()

	j, _ := db.GetJob("tw_c")
	if j == nil || j.Status != database.StatusFinished {
		t.Fatalf("muxed row = %v (error %q), want Finished", statusOf(j), errorOf(j))
	}
	p := storedPlan(t, db, "tw_c")
	if p == nil || len(p.Spans) != 1 || p.Spans[0].Kind != gapKindLateStart {
		t.Fatalf("plan %+v, want the opening alone", p)
	}

	// The worker's own filler, with only Twitch and the muxer replaced: its
	// staging directory, claim and cleanup are production's.
	filler := w.newTwitchGapFiller()
	filler.findVod = func(context.Context, string, time.Time, time.Time) (string, error) {
		t.Error("the archive VOD was looked up")
		return "", errors.New("unexpected")
	}
	filler.mux = func(_ context.Context, ts, out string) error {
		data, err := os.ReadFile(ts)
		if err != nil {
			return err
		}
		return os.WriteFile(out, append([]byte("MP4"), data...), 0o644)
	}
	row, _ := db.GetGapFill("tw_c")
	filler.step(context.Background(), *row, time.Now())

	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Errorf("the staging directory is still there once its footage was added: %v", err)
	}
	j, _ = db.GetJob("tw_c")
	if len(j.Segments) != 2 || !strings.HasSuffix(j.Segments[0].Filename, " - recovered1.mp4") {
		t.Fatalf("parts %s, want the staged opening, then the recording", partNames(j))
	}
	if data, _ := os.ReadFile(j.Segments[0].FilePath); string(data) != "MP4[o]" {
		t.Errorf("the opening holds %q", data)
	}
	if p := storedPlan(t, db, "tw_c"); p.Outcome == nil || p.Outcome.State != GapFillFilled {
		t.Errorf("outcome %+v, want filled", p.Outcome)
	}
}

// TestTheSweepIsWokenAfterTheCleanup: the sweep is kicked once the Mux's
// staging cleanup has pruned the raw media, and once the Mux's claim is
// free, so its look neither works beside the cleanup nor is refused by it.
//
// Mutants: the kick sent where the plan is kept (the recording still in
// staging); the kick sent before the claim's release.
func TestTheSweepIsWokenAfterTheCleanup(t *testing.T) {
	w, db := testWorkerSetup(t)
	t.Cleanup(w.Stop)
	staging := finishWorkerJob(t, w, db, "tw_k", nil)
	kicks := 0
	gapFillKicked = func(jobID string) {
		kicks++
		if _, err := os.Stat(filepath.Join(staging, "video.mp4")); err == nil {
			t.Error("at the kick the recording is still in staging")
		}
		if !gapDirExists(staging) {
			t.Error("at the kick gapfill/ is gone")
		}
		if w.stagingClaimed(jobID) {
			t.Error("at the kick the Mux still holds the staging claim")
		}
	}
	t.Cleanup(func() { gapFillKicked = nil })

	if err := w.MuxJob("tw_k"); err != nil {
		t.Fatal(err)
	}
	w.wg.Wait()
	if kicks != 1 {
		t.Errorf("%d kicks, want one", kicks)
	}
}

// TestAMuxThatPlansNothingDropsAStalePlanFile: a plan.json an earlier
// finalize left must not outlive a Mux that plans nothing: the boot would
// restore it and cut its spans again.
//
// Mutant: the Mux leaving the file (the boot restores the stale plan).
func TestAMuxThatPlansNothingDropsAStalePlanFile(t *testing.T) {
	w, db := testWorkerSetup(t)
	t.Cleanup(w.Stop)
	latchedJob(t, w, db, "tw_s", 10, false)
	// Ended normally, joined on time: nothing is lacking. The incomplete tail
	// keeps the staging through the cleanup.
	db.UpdateJobFields("tw_s", map[string]any{"stream_start_time": gapStart.Format(time.RFC3339), "twitch_quality": "chunked",
		"stream_end_time": gapStart.Add(time.Minute).Format(time.RFC3339), "incomplete_tail": true})
	var stagingBase string
	w.readConfig(func(c *config.MoomboxConfig) { stagingBase = c.Paths.EffectiveStagingDir() })
	staging := filepath.Join(stagingBase, "tw_s")
	cov, _ := json.Marshal(partCoverage{StartMs: ms(0), EndMs: ms(10 * time.Second)})
	os.WriteFile(filepath.Join(staging, twitchCoverageFile), cov, 0o644)
	os.MkdirAll(filepath.Join(staging, gapFillDir), 0o755)
	if err := writeStagedPlan(staging, &twitchGapFillPlan{JobID: "tw_s", StreamStart: gapStart.Format(time.RFC3339),
		Spans: []gapSpan{{FromMs: ms(10 * time.Second), Kind: gapKindTail, AfterPart: 0}}}); err != nil {
		t.Fatal(err)
	}
	w.twitchLiveness = func(context.Context, string) (*twitch.TwitchStreamInfo, error) { return nil, nil }

	if err := w.MuxJob("tw_s"); err != nil {
		t.Fatal(err)
	}
	w.wg.Wait()

	j, _ := db.GetJob("tw_s")
	if j == nil || j.Status != database.StatusFinished {
		t.Fatalf("muxed row = %v (error %q), want Finished", statusOf(j), errorOf(j))
	}
	if _, err := os.Stat(staging); err != nil {
		t.Fatalf("the fixture's staging is gone, so it proves nothing: %v", err)
	}
	if readStagedPlan(staging) != nil {
		t.Error("the stale plan.json survived a Mux that planned nothing")
	}
}

// TestAMuxFailurePastTheDeadlineIsLookedAtAgain: past the deadline, a span
// that fails to mux for the first time is not given up: the plan stays
// pending, nothing is added, and the next look is within the hour.
//
// Mutant: step settling a staged plan on its last look like one with nothing
// staged (kept as recorded, the footage never added).
func TestAMuxFailurePastTheDeadlineIsLookedAtAgain(t *testing.T) {
	f, staging := stagedRig(t)
	noTwitch(t, f)
	f.filler.mux = func(context.Context, string, string) error { return errors.New("ffmpeg failed") }
	f.plan(t, finishParts, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
	stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)

	now := gapStart.Add(26 * time.Hour)
	f.lookAt(t, now)

	p := f.row(t)
	if p == nil {
		t.Fatalf("the plan settled on a first mux failure: %+v", f.outcome(t))
	}
	g, _ := f.db.GetGapFill("tw_1")
	if next, _ := time.Parse(time.RFC3339, g.NextCheckAt); !next.After(now) || next.After(now.Add(time.Hour)) {
		t.Errorf("next look %s, want within the hour after %s", g.NextCheckAt, now)
	}
	if !stagedGapFootage(staging) {
		t.Error("the staged footage is gone")
	}
}

// TestAPanickingLookKeepsTheStagedFootage: a look that panics settles its
// plan, as before, but leaves the staged footage where it is and names its
// folder in the reason.
//
// Mutant: the reason not naming the folder.
func TestAPanickingLookKeepsTheStagedFootage(t *testing.T) {
	f, staging := stagedRig(t)
	noTwitch(t, f)
	f.filler.mux = func(context.Context, string, string) error { panic("boom") }
	f.plan(t, finishParts, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
	stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)

	row, _ := f.db.GetGapFill("tw_1")
	f.filler.stepRecovered(context.Background(), *row, gapStart.Add(70*time.Minute))

	o := f.outcome(t)
	if o == nil || o.State != GapFillKept || !strings.Contains(o.Reason, filepath.Join(staging, gapFillDir)) {
		t.Errorf("outcome %+v, want kept, naming the gapfill folder", o)
	}
	if !stagedGapFootage(staging) {
		t.Error("the staged footage is gone after a panic")
	}
}

// TestALastLookHoldsOnAFailureInPassing: at the last look a request fails as
// the device goes offline. The partial span is not added as it stands: the
// plan stays pending, as fill's last look does, for the VOD may still supply
// the rest.
//
// Mutant: the last look committing on any failure (the partial opening is
// added and the plan settles).
func TestALastLookHoldsOnAFailureInPassing(t *testing.T) {
	f, staging := stagedRig(t)
	online := true
	f.filler.online = func() bool { return online }
	f.filler.vodInfo = func(context.Context, string) (*twitch.TwitchVodInfo, error) {
		online = false
		return nil, errors.New("connection reset")
	}
	f.plan(t, []stagedPartCoverage{covPart(0, 25*time.Second, time.Minute, false)}, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
	stageGap(t, staging, finishOpening, 0, 26, 10, "[v0]", false)

	f.lookAt(t, gapStart.Add(26*time.Hour))

	if f.row(t) == nil {
		t.Fatalf("the plan settled on a failure in passing: %+v", f.outcome(t))
	}
	if job, _ := f.db.GetJob("tw_1"); len(job.Segments) != 0 {
		t.Errorf("parts %s added", partNames(job))
	}
}

// TestAFullStagingVolumeHoldsTheFetch: with the staging volume critically
// full a partial span is not continued, and the last look does not add it as
// it stands either: the plan waits.
//
// Mutant: the staging check removed (the fetch fails to write and the last
// look adds the partial span).
func TestAFullStagingVolumeHoldsTheFetch(t *testing.T) {
	f, staging := stagedRig(t)
	f.filler.stagingCritical = func() bool { return true }
	f.plan(t, []stagedPartCoverage{covPart(0, 25*time.Second, time.Minute, false)}, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
	s := stageGap(t, staging, finishOpening, 0, 26, 10, "[v0]", false)

	f.lookAt(t, gapStart.Add(26*time.Hour))

	if f.row(t) == nil {
		t.Fatalf("the plan settled on a full staging volume: %+v", f.outcome(t))
	}
	if got := stagedMedia(t, s); got != "[v0]" {
		t.Errorf("staged media %q, want it untouched", got)
	}
	if f.fetched != 0 {
		t.Errorf("%d fetches onto a full staging volume", f.fetched)
	}
}

// TestARefusedClaimLeavesThePlanDue: the job's staging is busy (a Mux, a
// chapter import, a run queued). The look adds nothing and counts nothing:
// the plan stays due as it was. claimGapFill refuses while another operation
// holds the claim and while a run of the job is queued.
//
// Mutants: a refusal counted as a failed look (Attempts or the next look
// moves); claimGapFill ignoring a queued run.
func TestARefusedClaimLeavesThePlanDue(t *testing.T) {
	f, staging := stagedRig(t)
	noTwitch(t, f)
	f.filler.claim = func(string) (func(), error) { return nil, fmt.Errorf("%w (mux in progress)", ErrStagingBusy) }
	f.plan(t, finishParts, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
	stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)
	before, _ := f.db.GetGapFill("tw_1")

	f.lookAt(t, gapStart.Add(70*time.Minute))

	after, _ := f.db.GetGapFill("tw_1")
	p := f.row(t)
	if p == nil || p.Attempts != 0 || p.CutFailures != 0 || after.NextCheckAt != before.NextCheckAt {
		t.Errorf("plan %+v due %s, want it uncounted and due at %s", p, after.NextCheckAt, before.NextCheckAt)
	}
	if job, _ := f.db.GetJob("tw_1"); len(job.Segments) != 0 {
		t.Errorf("parts %s added without the claim", partNames(job))
	}

	w, _ := testWorkerSetup(t)
	release, err := w.claimJobOperation("tw_q", opMux)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.claimGapFill("tw_q"); !errors.Is(err, ErrStagingBusy) {
		t.Errorf("claimGapFill beside a Mux: %v, want ErrStagingBusy", err)
	}
	release()
	w.queue.Enqueue("tw_q", database.StatusUpcoming)
	if rel, err := w.claimGapFill("tw_q"); !errors.Is(err, ErrStagingBusy) {
		if rel != nil {
			rel()
		}
		t.Errorf("claimGapFill of a queued job: %v, want ErrStagingBusy", err)
	}
	if w.stagingClaimed("tw_q") {
		t.Error("a refused claimGapFill kept the claim")
	}
}

// TestUnreadAndForeignFootageIsKept: beside a complete span, staging holds a
// directory whose record is damaged and one of another broadcast. Neither is
// added nor deleted, and the outcome names the folder that keeps them.
//
// Mutants: the reason not naming the folder when only unread or foreign
// directories are left; the removal clearing gapfill/ regardless.
func TestUnreadAndForeignFootageIsKept(t *testing.T) {
	f, staging := stagedRig(t)
	noTwitch(t, f)
	f.plan(t, finishParts, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
	stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)
	foreign := stageSpan(t, staging, stagedSpan{Span: finishLost, StreamStart: "2026-09-30T12:00:00Z", VodID: "444", Variant: "chunked",
		VodFromSec: 39, VodToSec: 50}, "[f]")
	damaged := stageSpan(t, staging, stagedSpan{Span: finishLost, StreamStart: gapStart.Format(time.RFC3339), VodID: "555", Variant: "chunked",
		VodFromSec: 39, VodToSec: 50}, "[d]")
	if err := os.WriteFile(filepath.Join(damaged.dir, gapSpanFile), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	f.lookAt(t, gapStart.Add(70*time.Minute))

	job, _ := f.db.GetJob("tw_1")
	if len(job.Segments) != 2 {
		t.Fatalf("parts %s, want the opening and the recording", partNames(job))
	}
	for _, s := range []*stagedSpan{foreign, damaged} {
		if _, err := os.Stat(filepath.Join(s.dir, gapMediaFile)); err != nil {
			t.Errorf("%s was removed: %v", s.dir, err)
		}
	}
	if o := f.outcome(t); o == nil || o.State != GapFillFilled || !strings.Contains(o.Reason, filepath.Join(staging, gapFillDir)) {
		t.Errorf("outcome %+v, want filled, naming the gapfill folder", o)
	}
}

// TestStagedMediaMuxesWithFFmpeg: the production muxer takes an MPEG-TS
// saved as media.bin, whose name says nothing of its format, and writes a
// playable MP4.
//
// Mutant: none in Go; it pins the assumption that FFmpeg probes the content,
// without which every staged span would fail to mux.
func TestStagedMediaMuxesWithFFmpeg(t *testing.T) {
	ffmpegPath, ffprobePath := requireFFmpegTools(t)
	dir := t.TempDir()
	media := filepath.Join(dir, gapMediaFile)
	gen := exec.Command(ffmpegPath, "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc=duration=2:size=160x120:rate=10",
		"-c:v", "mpeg2video", "-f", "mpegts", media)
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("making the TS: %v: %s", err, out)
	}
	w, _ := testWorkerSetup(t)
	f := w.newTwitchGapFiller()
	out := filepath.Join(dir, "x - recovered1.mp4")
	if err := f.mux(context.Background(), media, out); err != nil {
		t.Fatalf("mux of media.bin: %v", err)
	}
	probe, err := exec.Command(ffprobePath, "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=codec_type", "-of", "csv=p=0", out).Output()
	if err != nil || !strings.Contains(string(probe), "video") {
		t.Errorf("the MP4 has no video stream: %q, %v", probe, err)
	}
}

// TestBootRemuxIgnoresAnotherBroadcastsPlanFile: a plan.json whose broadcast
// start is not the job's is not taken by the boot re-mux, and goes.
//
// Mutant: the boot re-mux taking any plan file (the other broadcast's plan
// becomes the job's row).
func TestBootRemuxIgnoresAnotherBroadcastsPlanFile(t *testing.T) {
	w, db := testWorkerSetup(t)
	t.Cleanup(w.Stop)
	staging := finishWorkerJob(t, w, db, "tw_o", map[string]any{"status": database.StatusMuxing, "error": ""})
	if err := writeStagedPlan(staging, &twitchGapFillPlan{JobID: "tw_o", Login: "streamer", StreamStart: "2026-09-30T12:00:00Z",
		Spans: []gapSpan{{FromMs: ms(0), ToMs: ms(5 * time.Minute), Kind: gapKindLateStart, AfterPart: -1}}}); err != nil {
		t.Fatal(err)
	}

	if err := w.muxJob("tw_o", muxActionFailure, true); err != nil {
		t.Fatal(err)
	}
	w.wg.Wait()

	if p := storedPlan(t, db, "tw_o"); p != nil {
		t.Errorf("plan %+v taken from another broadcast's file", p)
	}
	if readStagedPlan(staging) != nil {
		t.Error("the other broadcast's plan file is still there")
	}
}
