package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/config"
	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/twitch"
)

// yieldWait is how long a test waits for a download to start or end before
// it fails rather than hangs.
const yieldWait = 10 * time.Second

// blockedLook is a look at a staged plan of a worker's job running in its own
// goroutine, blocked in the fetch of one VOD segment until its context ends.
type blockedLook struct {
	entered  chan struct{}
	returned atomic.Bool // the blocked fetch has returned
	done     chan struct{}
	stop     context.CancelFunc
	// unblocked is the fetch as it was, behind the same mutex.
	unblocked func(context.Context, string) ([]byte, error)
}

// blockFetch makes filler's fetch of a URL ending in block wait for its
// context, then pause and answer the segment as though it arrived just as
// the cancel did: the look writes it to staging after the cancel.
func blockFetch(filler *twitchGapFiller, block string) *blockedLook {
	b := &blockedLook{entered: make(chan struct{}), done: make(chan struct{})}
	orig := filler.fetch
	var once sync.Once
	var mu sync.Mutex
	filler.fetch = func(ctx context.Context, url string) ([]byte, error) {
		if strings.HasSuffix(url, block) {
			once.Do(func() { close(b.entered) })
			<-ctx.Done()
			time.Sleep(100 * time.Millisecond)
			b.returned.Store(true)
			return []byte("[late]"), nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err // as a real request would
		}
		mu.Lock() // the fixture's fetch counts unguarded
		defer mu.Unlock()
		return orig(ctx, url)
	}
	b.unblocked = func(ctx context.Context, url string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		return orig(ctx, url)
	}
	return b
}

// run starts one look at jobID's plan at now and waits until it is blocked
// in the fetch.
func (b *blockedLook) run(t *testing.T, filler *twitchGapFiller, db *database.Database, jobID string, now time.Time) {
	t.Helper()
	row, err := db.GetGapFill(jobID)
	if err != nil || row == nil {
		t.Fatalf("no plan to look at: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	b.stop = cancel
	t.Cleanup(func() {
		cancel()
		<-b.done
	})
	go func() {
		defer close(b.done)
		filler.step(ctx, *row, now)
	}()
	select {
	case <-b.entered:
	case <-time.After(yieldWait):
		t.Fatal("the look never reached the blocked fetch")
	}
}

// ended waits for the look to return.
func (b *blockedLook) ended(t *testing.T) {
	t.Helper()
	select {
	case <-b.done:
	case <-time.After(yieldWait):
		t.Fatal("the look is still downloading after the operation went ahead")
	}
}

// yieldRig is tw_1, Finished, in a worker's database, with a partial staged
// opening (one segment of three) and a plan for the opening and a lost
// stretch, looked at by a fixture filler whose staging, claim, cleanup and
// download registry are the worker's.
func yieldRig(t *testing.T, w *DownloadWorker, db *database.Database) (*gapFillFixture, string) {
	t.Helper()
	f := newGapFillFixture(t)
	if _, err := db.AddJob(&database.Job{ID: "tw_1", VideoID: "1", URL: "https://twitch.tv/streamer", Platform: "twitch",
		Title: "Big day", Status: database.StatusFinished, OutputFile: f.archive, OutputDirectory: f.dir,
		StreamStartTime: gapStart.Format(time.RFC3339), TwitchQuality: "chunked"}); err != nil {
		t.Fatal(err)
	}
	f.db, f.filler.db = db, db
	var stagingBase string
	w.readConfig(func(c *config.MoomboxConfig) { stagingBase = c.Paths.EffectiveStagingDir() })
	staging := filepath.Join(stagingBase, "tw_1")
	stageGap(t, staging, finishOpening, 0, 26, 10, "[v0]", false)
	f.plan(t, finishParts, []gapSpan{finishOpening, finishLost}, gapStart.Add(25*time.Hour))
	f.filler.stagingDir = func(string) string { return staging }
	f.filler.claim = w.claimGapFill
	f.filler.cleanup = w.cleanupStagingAfterMux
	f.filler.download = w.beginGapDownload
	return f, staging
}

// recoveredParts lists the recovered parts in dir.
func recoveredParts(t *testing.T, dir string) []string {
	t.Helper()
	m, err := filepath.Glob(filepath.Join(dir, "* - recovered*.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// gaveWay reports whether the look logged that its download gave way to op.
func gaveWay(log *captureLogger, op string) bool {
	for _, l := range log.lines() {
		if len(l) > 0 && l[0] == "gap-fill: the download gave way to the "+op+"; the next look continues it" {
			return true
		}
	}
	return false
}

// TestReinitializeInterruptsAGapDownload: a Reinitialize arriving while the
// sweep downloads into the job's gapfill/ stops the download, waits for its
// last write, and only then deletes staging; nothing recreates gapfill/
// afterwards (the lost stretch's createStagedSpan would) and nothing is
// added.
//
// The operator's Reinitialize cannot reach a Finished row today (reinitGate);
// this pins the reset verbs' claim and removal, which any reset reaching one
// would go through.
//
// Mutants: the claim not yielding (the Reinitialize waits behind nothing, the
// look never ends); stopGapDownload cancelling without waiting for end (the
// Reinitialize returns before the late segment's write, which lands in or
// keeps alive the staging it deleted); end() before the gave-way check, the
// look going on to the next span (gapfill/ is back).
func TestReinitializeInterruptsAGapDownload(t *testing.T) {
	w, db := testWorkerSetup(t)
	t.Cleanup(w.Stop)
	f, staging := yieldRig(t, w, db)
	look := blockFetch(f.filler, "/chunked/1.ts")
	look.run(t, f.filler, db, "tw_1", gapStart.Add(70*time.Minute))

	// reinitGate refuses a Finished row, the only kind a download runs on, so
	// the reset is driven through the verb's own machinery without its gate:
	// the claim afterJobExit takes, then reinitializeNow's RemoveAll.
	if err := w.afterJobExit("tw_1", string(opReinitialize), true, nil, func(seen database.JobStatus) { w.reinitializeNow("tw_1", seen) }); err != nil {
		t.Fatal(err)
	}
	if !look.returned.Load() {
		t.Error("the Reinitialize went ahead while the download was still fetching")
	}
	look.ended(t)

	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Errorf("staging after the Reinitialize and the look: %v, want it gone", err)
	}
	if j, _ := db.GetJob("tw_1"); j == nil || j.Status != database.StatusUpcoming {
		t.Errorf("job %v, want the Reinitialize applied", statusOf(j))
	}
	if got := recoveredParts(t, f.dir); len(got) > 0 {
		t.Errorf("recovered parts %v added after the Reinitialize", got)
	}
	if !gaveWay(f.log, "reinitialize") {
		t.Errorf("no line naming the Reinitialize; logged %v", f.log.lines())
	}
}

// TestMuxInterruptsAGapDownload: the Mux of a Finished job with an unmuxed
// part, clicked while the sweep downloads, is accepted at once: the download
// gives way, the plan stays due and uncounted, and the span keeps what it
// fetched; the next look continues it rather than starting over.
//
// Mutants: the Mux refused as busy while a download runs; the interrupted
// look counted (Attempts, CutFailures or the next look moved); the segment
// written at the cancel lost from the record (the next look fetches it
// again).
func TestMuxInterruptsAGapDownload(t *testing.T) {
	w, db := testWorkerSetup(t)
	t.Cleanup(w.Stop)
	f, staging := yieldRig(t, w, db)
	// Part 0 was muxed and recorded by the finalize; seg_1 was not.
	stageSplitParts(t, staging, "video.ts")
	part0 := filepath.Join(f.dir, "Big day - part0.mp4")
	if err := os.WriteFile(part0, []byte("PART0"), 0o644); err != nil {
		t.Fatal(err)
	}
	size := int64(5)
	if applied, err := db.ReplaceJobSegmentsIf("tw_1", database.StatusFinished, []database.Segment{{JobID: "tw_1", SegmentIndex: 0,
		Filename: filepath.Base(part0), FilePath: part0, FileSize: &size, DurationSeconds: 15,
		UnixStart: gapStart.Add(25 * time.Second).Unix(), UnixEnd: gapStart.Add(40 * time.Second).Unix()}}); err != nil || !applied {
		t.Fatalf("recording part 0: applied %v, %v", applied, err)
	}
	w.twitchLiveness = func(context.Context, string) (*twitch.TwitchStreamInfo, error) { return nil, nil }
	before, _ := db.GetGapFill("tw_1")
	look := blockFetch(f.filler, "/chunked/1.ts")
	look.run(t, f.filler, db, "tw_1", gapStart.Add(70*time.Minute))

	if err := w.MuxJob("tw_1"); err != nil {
		t.Fatalf("Mux beside a download: %v, want it accepted", err)
	}
	if !look.returned.Load() {
		t.Error("the Mux took the claim while the download was still fetching")
	}
	w.wg.Wait()
	look.ended(t)

	j, _ := db.GetJob("tw_1")
	if j == nil || j.Status != database.StatusFinished {
		t.Fatalf("muxed row = %v (error %q), want Finished", statusOf(j), errorOf(j))
	}
	after, _ := db.GetGapFill("tw_1")
	p := f.row(t)
	if p == nil || p.Attempts != 0 || p.CutFailures != 0 || after.NextCheckAt != before.NextCheckAt {
		t.Fatalf("plan %+v due %v, want it uncounted and due at %s", p, after, before.NextCheckAt)
	}
	if !gaveWay(f.log, "mux") {
		t.Errorf("no line naming the Mux; logged %v", f.log.lines())
	}
	if got := recoveredParts(t, f.dir); len(got) > 0 {
		t.Errorf("recovered parts %v added by the interrupted look", got)
	}
	if read := readStagedSpans(staging, gapStart.Format(time.RFC3339)); len(read.Spans) != 1 || read.Spans[0].Complete || read.Spans[0].NextSec != 20 {
		t.Fatalf("staged after the Mux: %+v, want the opening partial, fetched to 20 s", read.Spans)
	}

	// The next look continues from the segment the cancel let through.
	f.filler.fetch = look.unblocked
	row, _ := db.GetGapFill("tw_1")
	f.filler.step(context.Background(), *row, gapStart.Add(80*time.Minute))
	if o := f.outcome(t); o == nil || o.State != GapFillFilled {
		t.Fatalf("outcome %+v, want filled; logged %v", o, f.log.lines())
	}
	j, _ = db.GetJob("tw_1")
	if data, _ := os.ReadFile(j.Segments[0].FilePath); string(data) != "MP4[v0][late][v2]" {
		t.Errorf("the opening holds %q, want the staged segment, the one the cancel let through, then the rest", data)
	}
}

// TestDeleteEndsAGapDownload: the operator's Delete takes no claim; its
// OnJobDeleted ends a running download before the delete returns, and the
// look commits nothing and writes no plan row for the deleted job.
//
// Mutant: no OnJobDeleted subscription (the look stays blocked).
func TestDeleteEndsAGapDownload(t *testing.T) {
	w, db := testWorkerSetup(t)
	t.Cleanup(w.Stop)
	f, _ := yieldRig(t, w, db)
	before, _ := db.GetGapFill("tw_1")
	look := blockFetch(f.filler, "/chunked/1.ts")
	look.run(t, f.filler, db, "tw_1", gapStart.Add(70*time.Minute))

	job, _ := db.GetJob("tw_1")
	if err := db.DeleteJobLeavingHistory(job); err != nil {
		t.Fatal(err)
	}
	if !look.returned.Load() {
		t.Error("the Delete returned while the download was still fetching")
	}
	look.ended(t)

	if got := recoveredParts(t, f.dir); len(got) > 0 {
		t.Errorf("recovered parts %v added for a deleted job", got)
	}
	if after, _ := db.GetGapFill("tw_1"); after == nil || after.Plan != before.Plan || after.NextCheckAt != before.NextCheckAt {
		t.Errorf("plan row %+v after the delete, want it as it was (the next look drops it)", after)
	}
	if !gaveWay(f.log, "delete") {
		t.Errorf("no line naming the delete; logged %v", f.log.lines())
	}
}

// TestVerbsWaitForARunningCommit: once the gap-fill holds the claim (its
// mux and commit), a verb is refused, naming it, rather than stopping it; a
// download never starts beside a claim, a queued run or another download;
// and the gap-fill's own claim does not stop a download.
//
// Mutants: opGapFill yielding like any claim (the running download is
// cancelled); beginGapDownload ignoring the claim, the queue, or a download
// already running.
func TestVerbsWaitForARunningCommit(t *testing.T) {
	w, db := testWorkerSetup(t)
	t.Cleanup(w.Stop)
	var stagingBase string
	w.readConfig(func(c *config.MoomboxConfig) { stagingBase = c.Paths.EffectiveStagingDir() })
	if _, err := db.AddJob(&database.Job{ID: "tw_g", VideoID: "g", Platform: "twitch", Status: database.StatusCancelled,
		OutputDirectory: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stagingBase, "tw_g"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stagingBase, "tw_g", "video.ts"), []byte("ts"), 0o644); err != nil {
		t.Fatal(err)
	}

	release, err := w.claimJobOperation("tw_g", opGapFill)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.MuxJob("tw_g"); !errors.Is(err, ErrStagingBusy) || !strings.Contains(err.Error(), "gap-fill") {
		t.Errorf("Mux beside the gap-fill's commit: %v, want ErrStagingBusy naming the gap-fill", err)
	}
	if _, end, ok := w.beginGapDownload(context.Background(), "tw_g"); ok {
		end()
		t.Error("a download began while the job's staging was claimed")
	}
	release()

	dlCtx, end, ok := w.beginGapDownload(context.Background(), "tw_g")
	if !ok {
		t.Fatal("no download began on a free job")
	}
	if _, end2, ok := w.beginGapDownload(context.Background(), "tw_g"); ok {
		end2()
		t.Error("a second download began beside the first")
	}
	// In a goroutine: a gap-fill claim that yields waits for this end.
	claimed := make(chan func(), 1)
	go func() {
		rel, err := w.claimJobOperation("tw_g", opGapFill)
		if err != nil {
			t.Error(err)
			rel = func() {}
		}
		claimed <- rel
	}()
	select {
	case rel := <-claimed:
		if dlCtx.Err() != nil {
			t.Error("the gap-fill's own claim stopped the download")
		}
		end()
		rel()
	case <-time.After(2 * time.Second):
		t.Error("the gap-fill's own claim waited for the download")
		end()
		(<-claimed)()
	}
	if dlCtx.Err() == nil {
		t.Error("the download's context outlived its end")
	}

	w.queue.Enqueue("tw_g", database.StatusUpcoming)
	if _, end, ok := w.beginGapDownload(context.Background(), "tw_g"); ok {
		end()
		t.Error("a download began while a run of the job was queued")
	}
	if w.stagingClaimed("tw_g") {
		t.Error("a refused download left a claim")
	}
	w.stopGapDownload("tw_none") // no download: returns at once
}

// TestADeleteJustBeforeTheDownloadIsSeen: a Delete landing between step's
// read of the job and the download's registration fires its OnJobDeleted
// before there is a download to stop; the look reads the job again once
// registered and fetches nothing, writing no plan row.
//
// Mutant: no read of the job after the registration (the look downloads for
// a deleted job).
func TestADeleteJustBeforeTheDownloadIsSeen(t *testing.T) {
	f, staging := stagedRig(t)
	noTwitch(t, f)
	f.plan(t, finishParts, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
	stageGap(t, staging, finishOpening, 0, 26, 10, "[v0]", false)
	before, _ := f.db.GetGapFill("tw_1")
	f.filler.download = func(ctx context.Context, jobID string) (context.Context, func(), bool) {
		if err := f.db.DeleteJob(jobID); err != nil {
			t.Fatal(err)
		}
		return ctx, func() {}, true
	}

	f.lookAt(t, gapStart.Add(70*time.Minute))

	if after, _ := f.db.GetGapFill("tw_1"); after == nil || after.Plan != before.Plan || after.NextCheckAt != before.NextCheckAt {
		t.Errorf("plan row %+v, want it as it was", after)
	}
	if !gapDirExists(staging) {
		t.Error("the staged footage went")
	}
}

// TestAWaitedClaimStopsAGapDownload: a verb that waited behind another
// holder takes the claim through awaitStagingClaim, which stops a download
// begun meanwhile and returns only after its end.
//
// Mutant: awaitStagingClaim taking the claim without yielding (it returns
// while the download still runs).
func TestAWaitedClaimStopsAGapDownload(t *testing.T) {
	w, _ := testWorkerSetup(t)
	dlCtx, end, ok := w.beginGapDownload(context.Background(), "tw_a")
	if !ok {
		t.Fatal("no download began")
	}
	var ended atomic.Bool
	go func() {
		<-dlCtx.Done()
		time.Sleep(100 * time.Millisecond)
		ended.Store(true)
		end()
	}()
	release, ok := w.awaitStagingClaim(context.Background(), "tw_a", string(opResume), anyStagingClaim, true)
	if !ok {
		t.Fatal("the claim was not taken")
	}
	defer release()
	if !ended.Load() {
		end()
		t.Error("the waited claim was handed over while the download still ran")
	}
	if got := gapDownloadYieldedTo(dlCtx); got != string(opResume) {
		t.Errorf("the download gave way to %q, want the resume", got)
	}
}
