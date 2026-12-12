package worker

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// The one staging-claim registry (CLAUDE.md, State machines, rule 4): a
// job's lease on its staging outside a queue run, held under the name of the
// operation that took it. The names (jobOp, its constants and IsResetVerb)
// are in worker.go, with opChapterImport and opBootCleanup beside their
// operations.

// claimJobOperation takes one job's staging claim for op and returns the
// release. It refuses with ErrStagingBusy, naming the operation in the way,
// when somebody already holds it.
//
// Taken SYNCHRONOUSLY by the caller, before it spawns anything, so a refusal
// is reported to the operator rather than discovered by two FFmpeg processes.
// The release is always deferred by the goroutine that got it, so a panicking
// run cannot leave a job stuck for the process's life.
func (w *DownloadWorker) claimJobOperation(jobID string, op jobOp) (func(), error) {
	w.stagingClaimMu.Lock()
	if held, busy := w.stagingClaims[jobID]; busy {
		w.stagingClaimMu.Unlock()
		return nil, fmt.Errorf("%w (%s in progress)", ErrStagingBusy, held.op)
	}
	release := w.takeStagingClaimLocked(jobID, op)
	w.stagingClaimMu.Unlock()
	w.yieldGapDownload(jobID, op)
	return release, nil
}

// stagingClaim is one holder of a job's staging claim: the operation, and
// the generation that tells this holding apart from a later one of the same
// job (stagingClaimRelease).
type stagingClaim struct {
	op  jobOp
	gen uint64
}

// takeStagingClaimLocked records op as jobID's claim holder and returns the
// release. Caller holds stagingClaimMu and has seen the claim free.
// A gap-fill download of the job is marked to give way (markGapDownloadLocked),
// and new ones are refused from here on; the caller stops it once it has let
// go of the mutex (yieldGapDownload).
func (w *DownloadWorker) takeStagingClaimLocked(jobID string, op jobOp) func() {
	if w.stagingClaims == nil {
		w.stagingClaims = map[string]stagingClaim{}
	}
	w.stagingClaimGen++
	w.stagingClaims[jobID] = stagingClaim{op: op, gen: w.stagingClaimGen}
	if op != opGapFill {
		w.markGapDownloadLocked(jobID, op)
	}
	return w.stagingClaimRelease(jobID, w.stagingClaimGen)
}

// stagingClaimRelease is the release every claim hands back: it frees the
// claim and wakes whoever waits on it (awaitStagingClaim) — and, outside the
// lock, the heartbeat and the scheduler, which skip a claimed job
// (enqueueRunnable, Scheduler.stagingBusy) and would otherwise leave it for
// their next tick. Both wakes are non-blocking.
//
// Only while the claim is still the one it was handed (gen): a release
// called twice, or late, after the claim was freed and taken anew, used to
// delete the newer holder's claim and let a second operation in under it.
func (w *DownloadWorker) stagingClaimRelease(jobID string, gen uint64) func() {
	return func() {
		w.stagingClaimMu.Lock()
		if held, ok := w.stagingClaims[jobID]; !ok || held.gen != gen {
			w.stagingClaimMu.Unlock()
			return
		}
		delete(w.stagingClaims, jobID)
		if freed, ok := w.stagingClaimFreed[jobID]; ok {
			close(freed)
			delete(w.stagingClaimFreed, jobID)
		}
		w.stagingClaimMu.Unlock()
		select {
		case w.notifyJob <- struct{}{}:
		default:
		}
		if w.scheduler != nil {
			w.scheduler.Wake()
		}
	}
}

// stagingClaimed reports whether any operation holds jobID's staging claim.
func (w *DownloadWorker) stagingClaimed(jobID string) bool {
	_, held := w.StagingClaimHolder(jobID)
	return held
}

// anyStagingClaim is awaitStagingClaim's filter for the reset verbs: every
// operation holding the claim is in their way.
func anyStagingClaim(jobOp) bool { return true }

// isChapterImport is the filter for what waits only on a chapter import: a
// finalize (waitChapterImport) and the automatic mux (afterJobExit).
func isChapterImport(op jobOp) bool { return op == opChapterImport }

// tryStagingClaim is awaitStagingClaim without the wait: it reports whether
// nothing that blocks holds jobID's claim right now and, when take, takes it
// for what in the same step. The release is a no-op when nothing was taken.
func (w *DownloadWorker) tryStagingClaim(jobID, what string, blocks func(jobOp) bool, take bool) (func(), bool) {
	w.stagingClaimMu.Lock()
	if held, ok := w.stagingClaims[jobID]; ok && (take || blocks(held.op)) {
		w.stagingClaimMu.Unlock()
		return nil, false
	}
	if !take {
		w.stagingClaimMu.Unlock()
		return func() {}, true
	}
	release := w.takeStagingClaimLocked(jobID, jobOp(what))
	w.stagingClaimMu.Unlock()
	w.yieldGapDownload(jobID, jobOp(what))
	return release, true
}

// awaitStagingClaim returns once no operation that blocks holds jobID's
// staging claim — taking it for what in the same step when take — or reports
// false when ctx ends first (the release is then a no-op). What waits (what)
// and on which operation is logged once, when there is something to wait
// for. No timeout: the operations that hold the claim are bounded by their
// own FFmpeg, which Stop cancels through the mux root.
func (w *DownloadWorker) awaitStagingClaim(ctx context.Context, jobID, what string, blocks func(jobOp) bool, take bool) (func(), bool) {
	logged := false
	for {
		w.stagingClaimMu.Lock()
		claim, held := w.stagingClaims[jobID]
		op := claim.op
		// Taking the claim waits for whoever holds it, whatever blocks says.
		if !held || (!take && !blocks(op)) {
			release := func() {}
			if take {
				release = w.takeStagingClaimLocked(jobID, jobOp(what))
			}
			w.stagingClaimMu.Unlock()
			if take {
				w.yieldGapDownload(jobID, jobOp(what))
			}
			return release, true
		}
		if w.stagingClaimFreed == nil {
			w.stagingClaimFreed = map[string]chan struct{}{}
		}
		freed, ok := w.stagingClaimFreed[jobID]
		if !ok {
			freed = make(chan struct{})
			w.stagingClaimFreed[jobID] = freed
		}
		w.stagingClaimMu.Unlock()
		if !logged {
			if op == opChapterImport {
				w.logger.Info("waiting for the chapter import rewriting the archive to finish before "+what, "jobID", jobID)
			} else {
				w.logger.Info("waiting for the "+string(op)+" holding the job's staging to finish before "+what, "jobID", jobID)
			}
			logged = true
		}
		select {
		case <-freed:
			// Asked again: the claim may have been taken anew since.
		case <-ctx.Done():
			return func() {}, false
		}
	}
}

// StagingClaimHolder reports which operation holds jobID's staging claim, if
// any: the REST layer's question before Resume, Retry and Reinitialize, which
// it refuses with 409 naming the operation while one does. A Resume started a
// run that writes the staging a recovery or a Mux is reading; a Reinitialize
// deleted it under FFmpeg.
func (w *DownloadWorker) StagingClaimHolder(jobID string) (jobOp, bool) {
	w.stagingClaimMu.Lock()
	defer w.stagingClaimMu.Unlock()
	held, ok := w.stagingClaims[jobID]
	return held.op, ok
}

// stagingClaimCount is how many jobs' staging claims are held — the
// scheduler's allowance for the Queued rows it skips as claimed
// (Scheduler.stagingClaimedCount).
func (w *DownloadWorker) stagingClaimCount() int {
	w.stagingClaimMu.Lock()
	defer w.stagingClaimMu.Unlock()
	return len(w.stagingClaims)
}

// gapDownload is the gap-fill sweep's download into one job's gapfill/
// (finishStaged's completeStaged). It runs without the staging claim, since
// it can take hours, and gives way to every claim but the gap-fill's own:
// the claim marks it (yieldTo) under stagingClaimMu, then cancels it and
// waits for done outside the mutex before the claim is handed over
// (stopGapDownload), so nothing writes into a staging an operation is about
// to remove.
type gapDownload struct {
	cancel  context.CancelCauseFunc
	done    chan struct{}
	yieldTo string // what asked it to stop; under stagingClaimMu
}

// errGapDownloadYielded is the cause of a download context that gave way
// to an operation on the job's staging.
type errGapDownloadYielded struct{ op string }

func (e *errGapDownloadYielded) Error() string {
	return "the gap-fill download gave way to the " + e.op
}

// gapDownloadYieldedTo is the operation a download whose context is ctx gave
// way to, "" when it did not.
func gapDownloadYieldedTo(ctx context.Context) string {
	var y *errGapDownloadYielded
	if errors.As(context.Cause(ctx), &y) {
		return y.op
	}
	return ""
}

// beginGapDownload registers a download into jobID's gapfill/ and returns its
// context and the end that must follow its last write to staging. It refuses
// (ok false) while the job's staging is claimed, a run of the job is queued
// or still running, or another download of it is registered.
//
// The queue is asked after the registration, outside the mutex: a reset verb
// queues the job only under its claim, and a claim taken from here on waits
// for this download's end, so a run queued before is seen and none can be
// queued while the download runs.
//
// No DB write of the job may happen between this call and end(). Job
// subscribers run synchronously in the writer's goroutine, and a Delete's
// (endGapDownloadOnDelete) waits there for end(): made by the download's own
// goroutine, such a write would wait for itself.
func (w *DownloadWorker) beginGapDownload(ctx context.Context, jobID string) (context.Context, func(), bool) {
	w.stagingClaimMu.Lock()
	if _, claimed := w.stagingClaims[jobID]; claimed || w.gapDownloads[jobID] != nil {
		w.stagingClaimMu.Unlock()
		return nil, nil, false
	}
	dlCtx, cancel := context.WithCancelCause(ctx)
	d := &gapDownload{cancel: cancel, done: make(chan struct{})}
	if w.gapDownloads == nil {
		w.gapDownloads = map[string]*gapDownload{}
	}
	w.gapDownloads[jobID] = d
	w.stagingClaimMu.Unlock()
	end := sync.OnceFunc(func() {
		w.stagingClaimMu.Lock()
		if w.gapDownloads[jobID] == d {
			delete(w.gapDownloads, jobID)
		}
		op := d.yieldTo
		w.stagingClaimMu.Unlock()
		// A stop marked but not yet sent still names its operation, so the
		// look reads it as the interruption it is.
		if op != "" {
			cancel(&errGapDownloadYielded{op: op})
		} else {
			cancel(nil)
		}
		close(d.done)
	})
	if w.queuedOrRunning(jobID) != "" {
		end()
		return nil, nil, false
	}
	return dlCtx, end, true
}

// markGapDownloadLocked asks jobID's download, if one runs, to give way to
// op. Caller holds stagingClaimMu; stopGapDownload, after the unlock, stops
// it.
func (w *DownloadWorker) markGapDownloadLocked(jobID string, op jobOp) {
	if d := w.gapDownloads[jobID]; d != nil && d.yieldTo == "" {
		d.yieldTo = string(op)
	}
}

// stopGapDownload cancels jobID's download and waits for its end, so its
// files are closed and nothing more is written; a no-op when none runs. Never
// called under stagingClaimMu: the download's end takes it.
func (w *DownloadWorker) stopGapDownload(jobID string) {
	w.stagingClaimMu.Lock()
	d := w.gapDownloads[jobID]
	var op string
	if d != nil {
		op = d.yieldTo
	}
	w.stagingClaimMu.Unlock()
	if d == nil {
		return
	}
	if op == "" {
		op = "operation on the job's staging"
	}
	d.cancel(&errGapDownloadYielded{op: op})
	<-d.done
}

// yieldGapDownload is what every claim but the gap-fill's own does once it
// holds the claim and has let go of stagingClaimMu: it stops the job's
// download, which takeStagingClaimLocked marked, before the claim is handed
// over. The download asks for no claim before its end, so the wait cannot
// deadlock against it.
func (w *DownloadWorker) yieldGapDownload(jobID string, op jobOp) {
	if op != opGapFill {
		w.stopGapDownload(jobID)
	}
}

// endGapDownloadOnDelete is the operator's Delete, which takes no claim: its
// OnJobDeleted stops the job's download the way a claim does.
func (w *DownloadWorker) endGapDownloadOnDelete(jobID string) {
	w.stagingClaimMu.Lock()
	w.markGapDownloadLocked(jobID, "delete")
	w.stagingClaimMu.Unlock()
	w.stopGapDownload(jobID)
}
