package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/twitch"
	"github.com/vampiricwulf/Moombox/internal/utils"
)

// Finishing what the early fetch staged (twitch_gapfill_early.go): once the
// capture is over, the gap-fill sweep adds each stretch waiting in
// <staging>/gapfill/ to the finished job as a recovered part of its own. The
// VOD may be gone by then, so a complete stretch needs nothing from Twitch; a
// partial one continues from the final VOD while there is one, and is added
// as the stretch it holds once the 24-hour wait is over. Every part goes in
// one commit, which keeps today's part numbering.
//
// The footage can be the only copy. Nothing here deletes a stretch that was
// not added, and nothing ends a plan that still holds footage except adding
// it.

// opGapFill holds a job's staging claim while the gap-fill adds the stretches
// staged for it.
const opGapFill jobOp = "gap-fill"

// gapPlanFile in gapfill/ is the plan the finalize made, so a crash between
// the finalize and the plan's row loses neither (restoreStagedPlan, muxJob's
// boot re-mux).
const gapPlanFile = "plan.json"

// gapFillMuxAttempts is how many looks a staged stretch may fail to mux
// before the others are added without it, once the 24-hour wait is over.
const gapFillMuxAttempts = 3

// writeStagedPlan saves p as gapfill/plan.json, making gapfill/ when there is
// none: a plan with nothing staged (only the open tail to fill) still needs
// the file, or a crash during the mux leaves the boot re-mux nothing to plan
// from. A lone plan.json is no footage (stagedGapFootage counts span
// directories), so the cleanup removes it with the staging. A staging
// directory that is gone is not made again. A removal cut short is finished
// first, as writeWantedSpans does.
func writeStagedPlan(stagingDir string, p *twitchGapFillPlan) error {
	if _, err := os.Stat(stagingDir); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if gapFillDone(stagingDir) {
		if err := finishGapRemoval(stagingDir); err != nil {
			return err
		}
	}
	root := filepath.Join(stagingDir, gapFillDir)
	if err := os.Mkdir(root, 0o755); err != nil && !os.IsExist(err) {
		return err
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return utils.WriteFileAtomic(filepath.Join(root, gapPlanFile), data, 0o644)
}

// removeStagedPlan deletes gapfill/plan.json, so a plan a finalize no longer
// makes cannot come back from it.
func removeStagedPlan(stagingDir string) error {
	err := os.Remove(filepath.Join(stagingDir, gapFillDir, gapPlanFile))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// dropStagedPlan removes jobID's plan.json once a commit of its plan has
// applied. The file was written before the commit and holds none, so if the
// row were later dropped (a settle that cannot be written) the boot would
// restore it, due at once, and add the committed stretches again. The staged
// finish calls it under the job's staging claim; fill takes no claim.
func (f *twitchGapFiller) dropStagedPlan(jobID string) {
	stagingDir := f.jobStagingDir(jobID)
	if stagingDir == "" {
		return
	}
	if err := removeStagedPlan(stagingDir); err != nil {
		f.logger.Warn("gap-fill: the plan file in staging could not be removed after the commit", "jobID", jobID, "err", err)
	}
}

// stageGapFillPlan writes p to staging, or removes the file when there is no
// plan. A failure is logged: the row is still written.
func stageGapFillPlan(lg logger, jobID, stagingDir string, p *twitchGapFillPlan) {
	if stagingDir == "" {
		return
	}
	var err error
	if p != nil {
		err = writeStagedPlan(stagingDir, p)
	} else {
		err = removeStagedPlan(stagingDir)
	}
	if err != nil {
		lg.Warn("gap-fill: the plan file in staging could not be updated", "jobID", jobID, "err", err)
	}
}

// readStagedPlan is gapfill/plan.json, nil when there is none or it cannot be
// read.
func readStagedPlan(stagingDir string) *twitchGapFillPlan {
	if gapFillDone(stagingDir) {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(stagingDir, gapFillDir, gapPlanFile))
	if err != nil {
		return nil
	}
	var p twitchGapFillPlan
	if json.Unmarshal(data, &p) != nil || p.JobID == "" {
		return nil
	}
	p.Outcome = nil
	return &p
}

// restoreStagedPlan writes job's plan row from its plan.json when the row is
// missing: the process died between the Finished write and the row's. Only
// for a Finished live Twitch job that downloaded into this staging, and only
// a plan of the same job and broadcast. It reports whether it wrote the row,
// due at once.
func (w *DownloadWorker) restoreStagedPlan(job *database.Job, stagingDir string) bool {
	if job == nil || job.Status != database.StatusFinished || job.Platform != "twitch" || job.IsVod || job.DownloadStartedAt == "" {
		return false
	}
	if g, err := w.db.GetGapFill(job.ID); err != nil || g != nil {
		return false
	}
	p := readStagedPlan(stagingDir)
	if p == nil || p.JobID != job.ID || !sameInstant(p.StreamStart, job.StreamStartTime) {
		return false
	}
	if part := partCommittedSince(job, p); part != "" {
		// The row was dropped after its commit (its settle could not be
		// written): restored, it would add the same stretches again.
		w.logger.Info("boot cleanup: not restoring a gap-fill plan from staging; the job already holds a recovered part made after it",
			"jobID", job.ID, "part", part, "path", filepath.Join(stagingDir, gapFillDir))
		return false
	}
	if err := saveTwitchGapFillPlan(w.db, p, time.Now()); err != nil {
		w.logger.Warn("boot cleanup: the gap-fill plan in staging could not be restored", "jobID", job.ID, "err", err)
		return false
	}
	w.logger.Info("boot cleanup: restored a finished job's gap-fill plan from its staging",
		"jobID", job.ID, "spans", len(p.Spans), "path", filepath.Join(stagingDir, gapFillDir, gapPlanFile))
	return true
}

// partCommittedSince is the first of job's recovered parts that a commit of
// p made, "" when there is none. A recovered part is one named as
// recoveredPartPath names them, and it is p's when its file is no older than
// p's finalize: one an earlier fill made, kept through a re-finalize, is
// older. A part whose age cannot be read counts as p's, since a plan
// restored over its own commit adds every stretch twice.
func partCommittedSince(job *database.Job, p *twitchGapFillPlan) string {
	ended, err := time.Parse(time.RFC3339, p.EndedAt)
	for _, s := range job.Segments {
		if !isRecoveredPart(s) {
			continue
		}
		if err != nil {
			return s.Filename
		}
		if fi, serr := os.Stat(s.FilePath); serr != nil || !fi.ModTime().Before(ended) {
			return s.Filename
		}
	}
	return ""
}

// isRecoveredPart reports a part the gap-fill added: one named as
// recoveredPartPath names them.
func isRecoveredPart(s database.Segment) bool {
	name := s.Filename
	if name == "" {
		name = filepath.Base(s.FilePath)
	}
	return strings.Contains(name, " - recovered")
}

// firstRecordedPart is the first of segments the capture recorded, not one
// the gap-fill added; segments[0] when every one is recovered. The zero
// Segment for none.
func firstRecordedPart(segments []database.Segment) database.Segment {
	for _, s := range segments {
		if !isRecoveredPart(s) {
			return s
		}
	}
	if len(segments) > 0 {
		return segments[0]
	}
	return database.Segment{}
}

// claimGapFill is the filler's claim in production: the job's staging claim
// for opGapFill, refused while a run of the job is queued or still stopping.
func (w *DownloadWorker) claimGapFill(jobID string) (func(), error) {
	release, err := w.claimJobOperation(jobID, opGapFill)
	if err != nil {
		return nil, err
	}
	if why := w.queuedOrRunning(jobID); why != "" {
		release()
		return nil, fmt.Errorf("%w (%s)", ErrStagingBusy, why)
	}
	return release, nil
}

// gapFillKicked is called with the job at each kick of the gap-fill sweep. A
// test seam; nil in production.
var gapFillKicked func(jobID string)

// kickGapFills wakes the gap-fill sweep after jobID's finish: its staging
// cleanup has run and its claim is free, so the look neither works beside
// the cleanup nor is refused by it.
func (w *DownloadWorker) kickGapFills(jobID string) {
	if gapFillKicked != nil {
		gapFillKicked(jobID)
	}
	if w.orchestrator == nil {
		return
	}
	select {
	case w.orchestrator.gapFillKick <- struct{}{}:
	default:
	}
}

// gapFillCommit is a commit of recovered parts as the plan's row records it,
// written in the transaction that records the parts on the job (commit), so
// a row that holds one is a commit that applied: Parts is how many it added,
// Dirs the staged spans' directory names under gapfill/ they were muxed
// from. The staged finish adds what its outcome needs.
type gapFillCommit struct {
	Parts   int      `json:"parts"`
	Dirs    []string `json:"dirs,omitempty"`
	Staged  bool     `json:"staged,omitempty"`
	Total   int      `json:"total,omitempty"`
	Partial int      `json:"partial,omitempty"`
	Failed  int      `json:"failed,omitempty"`
	Why     string   `json:"why,omitempty"`
	// Chats is each staged directory's part chat file, as its row records
	// it (recoverCommit copies one that is missing).
	Chats map[string]string `json:"chats,omitempty"`
}

// recoverCommit finishes a look a crash cut off after its commit: it removes
// the staged spans the committed parts came from and settles the plan, with
// no new look. While the job's staging is busy it leaves the plan due.
//
// Only the commit's own record decides: a recovered part the job already had
// (an earlier fill, kept through a re-finalize) is never read as this plan's.
func (f *twitchGapFiller) recoverCommit(plan *twitchGapFillPlan, job *database.Job, row database.GapFill, now time.Time) {
	c := plan.Commit
	stagingDir := f.jobStagingDir(job.ID)
	folder := filepath.Join(stagingDir, gapFillDir)
	dirs := map[string]bool{}
	for _, d := range c.Dirs {
		dirs[d] = true
	}
	var read stagedGapRead
	if stagingDir != "" {
		read = readStagedSpans(stagingDir, plan.StreamStart)
	}
	if read.Err != nil {
		// The committed spans cannot be told from the rest: settling now
		// would keep footage already added as if it were not.
		f.logger.Debug("gap-fill: the staged footage cannot be listed; the commit is recorded at the next sweep", "jobID", job.ID, "err", read.Err)
		f.holdLastLook(plan, row, fmt.Sprintf("the staged footage in %s could not be listed (%v)", folder, read.Err))
		return
	}
	var added []*stagedSpan
	for _, s := range read.Spans {
		if dirs[filepath.Base(s.dir)] {
			added = append(added, s)
		}
	}
	if len(added) > 0 {
		release := func() {}
		if f.claim != nil {
			rel, err := f.claim(job.ID)
			if err != nil {
				// The added spans are removed under the claim, or a later
				// look would keep them as footage not added.
				f.logger.Debug("gap-fill: the job's staging is busy; the added footage is removed at the next sweep", "jobID", job.ID, "err", err)
				f.holdLastLook(plan, row, fmt.Sprintf("the job's staging is busy (%v)", err))
				return
			}
			release = rel
		}
		restoreCommittedChat(f.logger, job.ID, c, added)
		if err := removeAddedSpans(stagingDir, added); err != nil {
			f.logger.Warn("gap-fill: staged footage already added could not all be removed", "jobID", job.ID, "err", err)
		}
		release()
		if f.cleanup != nil {
			f.cleanup(job.ID, stagingDir)
		}
	}
	// A crash between the commit and its removal of plan.json left it.
	f.dropStagedPlan(job.ID)
	out := &gapFillOutcome{State: GapFillFilled, Spans: c.Parts}
	if c.Staged {
		sum := stagedSummary{folder: folder, why: c.Why, total: c.Total, made: c.Parts, partial: c.Partial, failed: c.Failed,
			unread: len(read.Unread)+len(read.Foreign) > 0}
		out = sum.outcome(stagingDir != "" && stagedGapFootage(stagingDir))
	}
	f.logger.Info("gap-fill: the recovered parts were already added; recording the outcome", "jobID", job.ID, "spans", out.Spans)
	f.settleOrDrop(plan, out, now)
}

// restoreCommittedChat copies a committed part's chat from its staged
// stretch when the file the commit recorded beside the part (c.Chats, which
// its row's ChatFile names) is missing. A file already there is left as it
// is, so a recovery run twice copies once. A commit recorded before Chats
// existed names none and copies nothing. Under the job's staging claim.
func restoreCommittedChat(lg logger, jobID string, c *gapFillCommit, added []*stagedSpan) {
	for _, s := range added {
		dst := c.Chats[filepath.Base(s.dir)]
		if dst == "" {
			continue
		}
		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			continue
		}
		src := filepath.Join(s.dir, stagedChatName)
		if _, err := os.Stat(src); err != nil {
			continue
		}
		if err := copyFile(src, dst); err != nil {
			lg.Warn("gap-fill: a recovered part's chat could not be copied beside it", "jobID", jobID, "file", filepath.Base(dst), "err", err)
			continue
		}
		lg.Info("gap-fill: copied a recovered part's chat beside it after a crash", "jobID", jobID, "file", filepath.Base(dst))
	}
}

// stagedComplete reports whether every span of plan is staged whole, so
// adding them needs nothing of Twitch.
func stagedComplete(stagingDir string, plan *twitchGapFillPlan) bool {
	read := readStagedSpans(stagingDir, plan.StreamStart)
	return read.Err == nil && len(stagedWork(plan.Spans, read.Spans)) == 0
}

// finishStaged is step's look at a plan whose job has staged footage. It
// completes what the final VOD can still supply, then adds everything staged
// in one commit once every span is complete, the VOD is found unusable, or
// this is the last look. It returns the outcome once the footage is added,
// else nil and why not. plan.held marks a look that could not run.
func (f *twitchGapFiller) finishStaged(ctx context.Context, plan *twitchGapFillPlan, job *database.Job, lastLook bool) (*gapFillOutcome, string) {
	stagingDir := f.jobStagingDir(job.ID)
	if f.diskCritical != nil && f.diskCritical() {
		plan.held = true
		return nil, gapFillDiskFullReason
	}
	read := readStagedSpans(stagingDir, plan.StreamStart)
	if read.Err != nil {
		plan.held = true
		return nil, fmt.Sprintf("the staged footage in %s could not be listed (%v)", filepath.Join(stagingDir, gapFillDir), read.Err)
	}
	why := ""
	// Chat behind its stretch's video gets one try before the claim, under
	// the same registered download: it does not wait for a final VOD, and
	// what it cannot fetch never holds the add (tryStagedChat).
	// Offline, complete footage is added without asking Twitch for anything.
	captures := f.vodChat != nil && !f.offline() && jobCapturesChat(plan, job)
	work := stagedWork(plan.Spans, read.Spans)
	chatOnly := len(work) == 0 && captures && anyChatBehind(read.Spans) &&
		(f.stagingCritical == nil || !f.stagingCritical())
	// A commit already made is recoverCommit's, which step runs first.
	if len(work) > 0 || chatOnly {
		if len(work) > 0 && f.stagingCritical != nil && f.stagingCritical() {
			// The rest would be fetched into staging, and a fetch that
			// cannot write would end the last look with less than the VOD
			// still holds.
			plan.held = true
			return nil, "the staging volume is critically full"
		}
		dlCtx, end, ok := ctx, func() {}, true
		if f.download != nil {
			dlCtx, end, ok = f.download(ctx, job.ID)
		}
		if !ok && chatOnly {
			// Only chat was to be fetched: the add goes on without it, and
			// the claim below says whether the staging is free.
			goto add
		}
		if !ok {
			plan.held = true
			return nil, "the job's staging is busy"
		}
		// The download's end follows its last write to staging and comes
		// before the claim below, which an operation waiting on it holds.
		// Deferred too, so a panicking look still lets that operation in.
		defer end()
		// Registered now, so a Delete or a reset from here on stops it; one
		// that landed since step read the job is seen here.
		if cur, err := f.db.GetJob(job.ID); err != nil || cur == nil || cur.Status != database.StatusFinished {
			end()
			if err != nil {
				plan.held = true
				return nil, fmt.Sprintf("the job could not be read (%v)", err)
			}
			plan.gaveWay = true
			f.logger.Info("gap-fill: the job changed before its staged footage was fetched; nothing done", "jobID", job.ID)
			return nil, ""
		}
		read = readStagedSpans(stagingDir, plan.StreamStart)
		if read.Err != nil {
			end()
			plan.held = true
			return nil, fmt.Sprintf("the staged footage in %s could not be listed (%v)", filepath.Join(stagingDir, gapFillDir), read.Err)
		}
		done, unusable, reason := true, "", ""
		if work := stagedWork(plan.Spans, read.Spans); len(work) > 0 {
			done, unusable, reason = f.completeStaged(dlCtx, plan, job, stagingDir, read.Spans, work)
		}
		if captures && dlCtx.Err() == nil && (done || unusable != "" || lastLook) {
			// Only on a look that goes on to add: the chat of what the video
			// now holds, the stretches completed above included.
			f.tryStagedChat(dlCtx, plan, stagingDir)
		}
		end()
		if op := gapDownloadYieldedTo(dlCtx); op != "" && ctx.Err() == nil {
			// Neither an attempt nor a cut failure: a request the cancel cut
			// short may have set either. What was fetched stays staged, and
			// the next look continues it if the job still has the plan.
			plan.gaveWay = true
			f.logger.Info("gap-fill: the download gave way to the "+op+"; the next look continues it", "jobID", job.ID)
			return nil, ""
		}
		switch {
		case ctx.Err() != nil:
			return nil, ""
		case unusable != "":
			why = unusable
		case !done && !lastLook:
			return nil, reason
		case !done:
			// The last look adds what is staged on the VOD's own answer
			// (not listed, still recording, not final). A request that
			// failed in passing may be an outage the connectivity monitor
			// has not read yet: as step does for fill, the look waits once
			// and holds if the device turns out offline.
			if (plan.unreached || plan.cutFailed) && !f.outlastsPassingFailure(ctx) {
				if ctx.Err() != nil {
					return nil, ""
				}
				plan.held = true
				return nil, reason
			}
			why = reason
		}
	}
add:
	if ctx.Err() != nil {
		return nil, ""
	}
	release := func() {}
	if f.claim != nil {
		rel, err := f.claim(job.ID)
		if err != nil {
			plan.held = true
			return nil, fmt.Sprintf("the job's staging is busy (%v)", err)
		}
		release = rel
	}
	var out *gapFillOutcome
	var reason string
	func() {
		defer release()
		out, reason = f.addStaged(ctx, plan, job, stagingDir, lastLook, why)
	}()
	if out != nil && f.cleanup != nil {
		f.cleanup(job.ID, stagingDir)
	}
	return out, reason
}

// outlastsPassingFailure reports whether the device is still online after
// the pause the fetch retries add up to, so a failed request at the last look
// was not an outage just beginning. False when offline or ctx ended.
func (f *twitchGapFiller) outlastsPassingFailure(ctx context.Context) bool {
	if f.offline() {
		return false
	}
	pause := f.pause
	if pause == nil {
		pause = gapFillPause
	}
	var wait time.Duration
	for _, d := range gapFillRetryPauses {
		wait += d
	}
	return pause(ctx, wait) && !f.offline()
}

// stagedWork is what is left to fetch at the finish: every staged span not
// complete, wanted or not (resuming fetches the rest), and the pieces of the
// plan's spans nothing staged holds.
func stagedWork(spans []gapSpan, staged []*stagedSpan) []spanWork {
	var out []spanWork
	for _, s := range staged {
		if !s.Complete {
			out = append(out, spanWork{Span: s.Span, Resume: s})
		}
	}
	for _, w := range remainingSpans(spans, staged) {
		if w.Resume == nil {
			out = append(out, w)
		}
	}
	return out
}

// completeStaged fetches work from the final VOD into staging: a staged span
// continues in its own rendition, and only from the VOD it began on; a piece
// nothing holds is placed and cut as fill cuts it. done reports every span
// complete or holding nothing to take. unusable is why the VOD can never
// supply the rest; reason why it cannot yet.
func (f *twitchGapFiller) completeStaged(ctx context.Context, plan *twitchGapFillPlan, job *database.Job, stagingDir string, staged []*stagedSpan, work []spanWork) (done bool, unusable, reason string) {
	rv, out, reason := f.readyVod(ctx, plan, job)
	if out != nil {
		return false, out.Reason, ""
	}
	if rv == nil {
		return false, "", reason
	}
	look := rv.look
	playlists := map[string]*vodPlaylist{rv.pick.Name: rv.vod}
	// playlistOf is the final playlist of the rendition named name, nil when
	// the VOD does not offer it or it is not final.
	playlistOf := func(name string) (*vodPlaylist, error) {
		if pl, ok := playlists[name]; ok {
			return pl, nil
		}
		for _, v := range rv.variants {
			if v.Name != name {
				continue
			}
			pl, err := look.loadVodPlaylist(ctx, v.URL)
			if err != nil {
				return nil, err
			}
			if !pl.EndList {
				pl = nil
			}
			playlists[name] = pl
			return pl, nil
		}
		playlists[name] = nil
		return nil, nil
	}
	failed := func(err error) (bool, string, string) {
		plan.cutFailed = true
		return false, "", fmt.Sprintf("a staged stretch could not be completed from the archive VOD (%v)", withoutURLs(err))
	}
	staged = append([]*stagedSpan(nil), staged...)
	for _, w := range work {
		s := w.Resume
		var pl *vodPlaylist
		if s == nil {
			r, _, err := look.spanRange(ctx, w.Span, plan.Parts, rv.start, rv.vod.Segs, rv.vod.Offsets, rv.outDir)
			if errors.Is(err, errVodMisaligned) {
				return false, errVodMisaligned.Error(), ""
			}
			if err != nil {
				return failed(err)
			}
			// A piece beside a staged span starts or ends where that one does.
			for _, st := range staged {
				if st.Span.endMs() == w.Span.FromMs {
					r.From = max(r.From, st.VodToSec)
				}
				if w.Span.ToMs > 0 && st.Span.FromMs == w.Span.ToMs {
					r.To = min(r.To, st.VodFromSec)
				}
			}
			r.From = max(r.From, 0)
			if _, _, ok := vodSegmentRange(rv.vod.Offsets, r.From, r.To); !ok || r.To <= r.From {
				f.logger.Info("gap-fill: the archive VOD does not reach a lost span; it stays a gap",
					"jobID", plan.JobID, "kind", w.Span.Kind, "fromSec", math.Round(r.From), "toSec", math.Round(r.To))
				continue
			}
			s, err = createStagedSpan(stagingDir, stagedSpan{
				Span: w.Span, StreamStart: plan.StreamStart, VodID: plan.VodID, Variant: rv.pick.Name,
				Width: rv.pick.Width, Height: rv.pick.Height, FPS: rv.pick.FPS,
				VodFromSec: r.From, VodToSec: r.To,
				Checked: "the archive VOD was final and passed the fill's checks",
			})
			if err != nil {
				return failed(fmt.Errorf("the stretch's staging could not be made: %w", err))
			}
			staged = append(staged, s)
			pl = rv.vod
		} else {
			if s.VodID != plan.VodID {
				continue // another VOD's footage is added as it stands
			}
			var err error
			if pl, err = playlistOf(s.Variant); err != nil {
				return failed(err)
			}
			if pl == nil {
				continue // its rendition is gone: added as it stands
			}
		}
		if _, found := pl.next(s); !found {
			continue // the final VOD holds none of it
		}
		err := look.fetchSpan(ctx, s, pl, spanFetchOpts{})
		switch {
		case ctx.Err() != nil:
			return false, "", ""
		case errors.Is(err, errSpanRefused):
			f.logger.Info("gap-fill: the archive VOD refuses every segment of a lost span; it stays a gap",
				"jobID", plan.JobID, "kind", s.Span.Kind)
		case err != nil:
			return failed(err)
		case !s.Complete:
			return false, "", "the archive VOD stopped short of a staged stretch"
		}
	}
	return true, "", ""
}

// addStaged muxes every staged stretch and adds them to the job in one
// commit, under the job's staging claim. A stretch that fails to mux is
// counted in its record; the others wait for it until it has failed
// gapFillMuxAttempts times and the 24-hour wait is over. why is why the VOD
// could not supply more, for the outcome's reason.
func (f *twitchGapFiller) addStaged(ctx context.Context, plan *twitchGapFillPlan, job *database.Job, stagingDir string, lastLook bool, why string) (*gapFillOutcome, string) {
	folder := filepath.Join(stagingDir, gapFillDir)
	read := readStagedSpans(stagingDir, plan.StreamStart)
	if read.Err != nil {
		plan.held = true
		return nil, fmt.Sprintf("the staged footage in %s could not be listed (%v)", folder, read.Err)
	}
	fresh, err := f.db.GetJob(job.ID)
	if err != nil || fresh == nil || fresh.Status != database.StatusFinished {
		return nil, "the job changed while its gap-fill ran"
	}
	sum := stagedSummary{folder: folder, why: why, unread: len(read.Unread)+len(read.Foreign) > 0,
		total: len(read.Spans) + len(remainingWithoutStaging(plan.Spans, read.Spans))}

	if !lastLook {
		for _, s := range read.Spans {
			if s.MuxFails >= gapFillMuxAttempts {
				plan.cutFailed = true
				return nil, fmt.Sprintf("a staged stretch in %s failed to mux %d times; the others are added when the 24-hour wait is over", s.dir, s.MuxFails)
			}
		}
	}

	outDir, base := gapFillOutputLocation(fresh)
	if outDir == "" {
		f.logger.Warn("gap-fill: the archive's location is unknown; the staged footage is kept", "jobID", job.ID, "path", folder)
		return &gapFillOutcome{State: GapFillKept, Reason: "the archive's location is unknown; the footage fetched early stays in " + folder}, ""
	}
	releaseStem := claimOutputStem(job.ID, filepath.Join(outDir, base+" - recovered"))
	defer releaseStem()

	// A stretch that has failed gapFillMuxAttempts times is left out at the
	// last look, and the others are muxed again without it.
	skip := map[*stagedSpan]bool{}
	for {
		made, added, bad, err := f.muxAll(ctx, job.ID, read.Spans, skip, outDir, base)
		if bad == nil {
			return f.commitStaged(plan, fresh, stagingDir, made, added, sum)
		}
		if ctx.Err() != nil || (f.shuttingDown != nil && f.shuttingDown()) {
			plan.held = true
			return nil, "the mux was stopped"
		}
		if (f.diskCritical != nil && f.diskCritical()) || (f.stagingCritical != nil && f.stagingCritical()) {
			// A failure on a full volume (the output, or staging where the
			// cut to Bytes writes) is the volume's, not the stretch's.
			plan.held = true
			if f.diskCritical != nil && f.diskCritical() {
				return nil, gapFillDiskFullReason
			}
			return nil, "the staging volume is critically full"
		}
		if serr := bad.update(func() { bad.MuxFails++ }); serr != nil {
			f.logger.Warn("gap-fill: a staged stretch's mux failure could not be recorded", "jobID", job.ID, "path", bad.dir, "err", serr)
		}
		f.logger.Warn("gap-fill: a staged stretch could not be muxed", "jobID", job.ID, "path", bad.dir, "failures", bad.MuxFails, "err", err)
		if !lastLook || bad.MuxFails < gapFillMuxAttempts {
			plan.cutFailed = true
			return nil, fmt.Sprintf("a staged stretch in %s could not be muxed (%v)", bad.dir, err)
		}
		skip[bad] = true
		sum.failed++
	}
}

// muxAll muxes each of spans that holds media and is not in skip, in time
// order. At the first failure it removes what it muxed and returns the span
// that failed.
func (f *twitchGapFiller) muxAll(ctx context.Context, jobID string, spans []*stagedSpan, skip map[*stagedSpan]bool, outDir, base string) (made []recoveredPart, added []*stagedSpan, bad *stagedSpan, err error) {
	for _, s := range spans {
		if skip[s] || s.Bytes == 0 {
			continue
		}
		part, err := f.muxStaged(ctx, jobID, s, outDir, base, len(made)+1)
		if err != nil {
			for _, p := range made {
				removeRecoveredPart(p)
			}
			return nil, nil, s, err
		}
		made, added = append(made, part), append(added, s)
	}
	return made, added, nil, nil
}

// commitStaged commits made, with the commit recorded on the plan's row in
// the same transaction, then removes what it was muxed from: a crash after
// the commit is read by recoverCommit, and nothing is added twice.
func (f *twitchGapFiller) commitStaged(plan *twitchGapFillPlan, job *database.Job, stagingDir string, made []recoveredPart, added []*stagedSpan, sum stagedSummary) (*gapFillOutcome, string) {
	for _, s := range added {
		if !s.Complete {
			sum.partial++
		}
	}
	if len(made) > 0 {
		// What the outcome needs goes on the row with the commit, so a crash
		// after it settles the plan as this look would (recoverCommit).
		plan.Commit = &gapFillCommit{Staged: true, Total: sum.total, Partial: sum.partial, Failed: sum.failed, Why: sum.why}
		if err := f.commit(plan, job, made); err != nil {
			for _, p := range made {
				removeRecoveredPart(p)
			}
			plan.cutFailed = true
			return nil, fmt.Sprintf("the recovered parts could not be recorded (%v)", err)
		}
		for i, p := range made {
			f.logger.Info("gap-fill: added a stretch fetched early as its own part",
				"jobID", job.ID, "vodID", added[i].VodID, "kind", p.span.Kind, "file", filepath.Base(p.path),
				"seconds", math.Round(p.duration), "complete", added[i].Complete)
		}
	}
	if err := removeAddedSpans(stagingDir, added); err != nil {
		f.logger.Warn("gap-fill: staged footage already added could not all be removed", "jobID", job.ID, "err", err)
	}
	sum.made = len(made)
	out := sum.outcome(stagedGapFootage(stagingDir))
	f.logger.Info("gap-fill: the staged footage is added", "jobID", job.ID, "spans", sum.made, "reason", out.Reason)
	return out, ""
}

// muxStaged muxes s's media, cut to the bytes its record vouches for, into
// the next free "<base> - recovered<k>.mp4", with the stretch's chat beside
// it as <partBase>.chat.json when it has one. The MP4 is removed on failure.
func (f *twitchGapFiller) muxStaged(ctx context.Context, jobID string, s *stagedSpan, outDir, base string, k int) (recoveredPart, error) {
	var part recoveredPart
	if f.mux == nil {
		return part, errors.New("no muxer")
	}
	media := filepath.Join(s.dir, gapMediaFile)
	fi, err := os.Stat(media)
	if err != nil {
		return part, err
	}
	if fi.Size() > s.Bytes {
		// A kill after a write and before the record's save: only the bytes
		// the record names are known to be whole segments.
		if err := os.Truncate(media, s.Bytes); err != nil {
			return part, err
		}
	}
	outPath, err := recoveredPartPath(ctx, outDir, base, k)
	if err != nil {
		return part, err
	}
	if err := f.mux(ctx, media, outPath); err != nil {
		_ = os.Remove(outPath)
		return part, err
	}
	out, err := os.Stat(outPath)
	if err != nil {
		return part, err
	}
	part = recoveredPart{
		span: s.Span, path: outPath, size: out.Size(), duration: s.Duration, muted: s.Muted,
		refusedSec: s.RefusedSec,
		variant:    twitch.TwitchHLSVariant{Name: s.Variant, Width: s.Width, Height: s.Height, FPS: s.FPS},
		dir:        filepath.Base(s.dir),
		// The stretch's chat goes beside the part before the commit, which
		// records it; a copy that fails drops the chat, never the part.
		chat: f.copyPartChat(jobID, filepath.Join(s.dir, stagedChatName), outPath),
	}
	return part, nil
}

// remainingWithoutStaging is the pieces of spans nothing staged holds.
func remainingWithoutStaging(spans []gapSpan, staged []*stagedSpan) []gapSpan {
	var out []gapSpan
	for _, w := range remainingSpans(spans, staged) {
		if w.Resume == nil {
			out = append(out, w.Span)
		}
	}
	return out
}

// stagedSummary is what a finish came to, for its outcome.
type stagedSummary struct {
	folder  string
	why     string // why the VOD supplied no more
	total   int    // spans staged or planned
	made    int    // added
	partial int    // added, though only partly fetched
	failed  int    // left out after failing to mux
	unread  bool   // unreadable or another broadcast's directories were left
}

// outcome is the plan's outcome; footageLeft says staging still holds
// footage, which the reason then names the folder of.
func (s stagedSummary) outcome(footageLeft bool) *gapFillOutcome {
	var parts []string
	if s.partial > 0 {
		parts = append(parts, fmt.Sprintf("%d of %d spans only partly recovered: the archive VOD supplied no more", s.partial, s.total))
	}
	if gaps := s.total - s.made - s.failed; gaps > 0 {
		parts = append(parts, fmt.Sprintf("%d of %d spans stay gaps: the archive VOD does not hold them", gaps, s.total))
	}
	if s.why != "" && (s.partial > 0 || s.total > s.made) {
		parts = append(parts, s.why)
	}
	if s.failed > 0 {
		parts = append(parts, fmt.Sprintf("%d staged stretches could not be muxed and stay in %s", s.failed, s.folder))
	} else if s.unread || footageLeft {
		parts = append(parts, "fetched footage that was not added stays in "+s.folder)
	}
	out := &gapFillOutcome{State: GapFillFilled, Spans: s.made, Reason: strings.Join(parts, "; ")}
	if s.made == 0 {
		out.State = GapFillKept
		if out.Reason == "" {
			out.Reason = "the staged footage held nothing to add"
		}
	}
	return out
}
