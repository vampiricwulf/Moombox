# Twitch Early Gap-Fill Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Fetch each stretch a live Twitch capture missed from the growing archive VOD as soon as both its ends are known, and add it when the capture finishes, even if the VOD is gone by then.

**Architecture:** A part is placed in the VOD by its first video timestamp (Task 1, which also corrects today's after-stream fill). A goroutine beside each live capture downloads missing stretches into `<staging>/gapfill/<n>/`. The existing gap-fill sweep then muxes and commits what is staged, and gets the rest as it does today.

**Tech Stack:** Go, ffprobe, SQLite plan rows (no schema change), vanilla JS, bubbletea.

**Spec:** `docs/superpowers/specs/2026-12-10-twitch-early-gapfill-design.md`. Read it with each task. Section numbers below are its Design sections.

## Global Constraints

- The early fetch never delays, stops or fails the live capture. Recorded footage is never modified.
- Recovered stretches are separate `<name> - recoveredN.mp4` parts, never the job's main file (PR-R5).
- No new setting, no schema version. Plans and staging written by older builds keep working.
- Timestamp match 0.5 s; misaligned beyond 10 s; hole start 2 s early; VOD length within 60 s of the time since `createdAt`; MPEG-TS wrap 2^33 / 90000 s.
- VOD lookup backoff while live: 1 minute, doubling to 15 minutes.
- CLAUDE.md rules apply: anonymous logger interface, recover in every goroutine, conditional status writes, one staging-claim registry, one Go predicate per rule with a JS twin and a shared fixture.
- Never log a VOD or playlist URL; they carry tokens.
- The spec and this plan must be committed on main before the worktree is made, or the worktree will not contain them.
- End every commit message with `Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>`, whatever model implements the task.
- Work in a worktree from `bash .github/scripts/new-worktree.sh feat/twitch-early-gapfill`. Set `GOTMPDIR` as CLAUDE.md says. Commit with `git commit -m "…" -- <files>`. Do not push.
- Each test names the mutant it kills, as the neighbouring tests do. Write none that cannot fail.

## Review Focus

1. A capture that joins during an ad: its date-times are up to 1.8 s off, and the opening must still end on the right frame. (Task 1)
2. A broadcaster reconnect that makes the VOD's timeline slip: nothing from the wrong place is added. (Tasks 1, 4)
3. An audio-only capture, which has no video timestamp: placed by its audio. (Task 1)
4. The staging disk fills during a fetch: the capture goes on and the stretch stays partial. (Tasks 3, 4)
5. A job joined after 26.5 hours on air: the timestamp wrap does not misplace the opening. (Task 1)

## File Structure

All in `internal/worker/` unless a path is given.

| File | Responsibility |
|---|---|
| `twitch_gapfill_align.go` (new) | Read a start timestamp; place a part in a VOD |
| `twitch_gapfill_staged.go` (new) | The `gapfill/` directory: records, what is left to fetch, pruning |
| `twitch_gapfill_fetch.go` (new) | Download one stretch into staging, resumable |
| `twitch_gapfill_early.go` (new) | The goroutine beside a live capture |
| `twitch_gapfill_finish.go` (new) | Mux and commit staged stretches |
| `twitch_gapfill.go`, `twitch_gapfill_plan.go` | The sweep and plan, extended |
| `orchestrator_twitch.go`, `worker.go`, `worker_verbs.go`, `staging.go`, `boot_leftovers.go` | Wiring, the staging keep, verbs |

---

### Task 1: Place stretches by video timestamp

Stands alone: it corrects today's fill. Spec § 1.

**Files:**
- Create: `twitch_gapfill_align.go`, `twitch_gapfill_align_test.go`
- Modify: `twitch_gapfill.go` (`twitchGapFiller`, `newTwitchGapFiller`, `fill`), `twitch_gapfill_plan.go` (`stagedPartCoverage`, `twitchMuxGapFillPlan`), `orchestrator_twitch.go` (where `gapPlan` is built)

**Interfaces — Produces:**

```go
// seconds; first video packet, else first audio packet
func probeStartPTS(ctx context.Context, ffprobePath, path string) (float64, error)
// live minus vod, folded to the nearest wrap of 2^33/90000
func ptsDelta(live, vod float64) float64
var errVodMisaligned = errors.New("the archive VOD's timeline does not line up with the recording")
// partOffset is the exact VOD offset of a part's first frame. scratch is a dir for a temp segment.
func (f *twitchGapFiller) partOffset(ctx context.Context, segs []engine.HlsSegment, offsets []float64, approxSec, partPTS float64, scratch string) (float64, error)
type vodRange struct{ From, To float64 }
// spanRange places one span; exact is false when a part it needs has no StartPTS (today's mapping is then used)
func (f *twitchGapFiller) spanRange(ctx context.Context, sp gapSpan, parts []stagedPartCoverage, start time.Time, segs []engine.HlsSegment, offsets []float64, scratch string) (r vodRange, exact bool, err error)
func partStagingDir(stagingDir string, index int) string // root for part 0 when rootIsPartZero
func withStartPTS(ctx context.Context, probe func(context.Context, string) (float64, error), stagingDir string, parts []stagedPartCoverage) []stagedPartCoverage
```

New seam `twitchGapFiller.startPTS func(ctx context.Context, path string) (float64, error)`; new field `stagedPartCoverage.StartPTS *float64` (`json:"startPts,omitempty"`).

- [ ] **Step 1: Write the failing tests.** Serve a VOD of 10 s segments through the fixture's `fetch`; the `startPTS` seam answers 62.03 plus the segment's offset.

```go
func TestPartOffsetIsExactWhereWallClockIsNot(t *testing.T)
// partPTS 62.03+300, approx 305.9 (VOD starts 5.9 s after createdAt)  -> 300.00 ±0.01
// partPTS 62.03+300, approx 298.2 (date-times 1.8 s off after an ad)  -> 300.00 ±0.01
// partPTS wrapped: 62.03+100000-95443.717689, approx 100004           -> 100000.00 ±0.01

func TestPartOffsetRefusesASlippedTimeline(t *testing.T)
// the timestamps put the part 10.1 s from approx                       -> errors.Is(err, errVodMisaligned)
// the segment it lands in disagrees by 0.6 s                           -> errors.Is(err, errVodMisaligned)
// the segment fetch fails with a 500                                   -> an error that is NOT errVodMisaligned

func TestSpanRange(t *testing.T)
// late start: From == 0, To == next part's exact offset
// hole: From == previous part's exact offset + its recorded length - 2, To == next part's exact offset
// a part without StartPTS: exact == false and the range equals today's createdAt mapping with gapFillPad

func TestProbeStartPTS(t *testing.T) // requireFFmpegTools
// a generated TS with video starting at 100 s -> 100 ±0.1; an audio-only TS -> its audio start; a text file -> error
// the same TS half written, its writer's handle still open -> 100 ±0.1 (the early fetch probes a growing part)

func TestGapFillDriftAcceptsALateStartingVod(t *testing.T)
// VOD 5.9 s shorter than createdAt..end, EndKnown, StartPTS set -> filled. Same plan without StartPTS -> kept.

func TestGapFillKeepsAMisalignedVodOut(t *testing.T)
// outcome State "kept", Reason "the archive VOD's timeline does not line up with the recording"
```

- [ ] **Step 2:** Run `go test ./internal/worker/ -run 'PartOffset|SpanRange|ProbeStartPTS|GapFillDriftAccepts|GapFillKeepsAMisaligned' -count=1`. Expected: build failure, undefined names.
- [ ] **Step 3: Implement the interfaces above.** `probeStartPTS` runs ffprobe through `childproc.CommandContext` with `-select_streams v:0 -show_entries packet=pts_time -read_intervals %+#1 -of csv=p=0`, then `a:0`, 30 s timeout. `partOffset` writes init plus segment to a temp file in `scratch` and removes it.
- [ ] **Step 4: Use it in `fill`.** Replace the per-span mapping with `spanRange`. With an exact last part, the "covered" length in the short-VOD and drift checks is that part's exact offset plus its recorded length. `errVodMisaligned` settles as kept; any other alignment error reschedules as a failed look.
- [ ] **Step 5: Fill `StartPTS` when a plan is built,** in `ExecuteTwitch` and `twitchMuxGapFillPlan`, both while staging still holds the media. A probe failure leaves it nil and logs at Debug.
- [ ] **Step 6:** Run `go test ./internal/worker/ -run 'GapFill|Gap|Twitch' -count=1`. Expected: PASS, with every existing gap-fill test unchanged.
- [ ] **Step 7: Commit** `fix(worker): place Twitch gap-fill stretches by video timestamp`.

---

### Task 2: The `gapfill/` staging directory

Spec § 3 and § 4 item 3.

**Files:**
- Create: `twitch_gapfill_staged.go`, `twitch_gapfill_staged_test.go`
- Modify: `worker.go` (`stagingKeep`, `expires`, `decideStagingCleanup`, `cleanupStagingAfterMux`), `staging.go` (`HasStagingFiles`), `orphans.go` (comment), `staging_shield_parity_test.go`

**Interfaces — Consumes:** `gapSpan`. **Produces:**

```go
const gapFillDir = "gapfill" // <staging>/gapfill/<n>/{media.bin,span.json}; plan.json, wanted.json, done beside them

type stagedSpan struct {
	Span                        gapSpan
	StreamStart, VodID, Variant string
	Width, Height               int
	FPS                         float64
	VodFromSec, VodToSec        float64
	NextSec                     float64 // VOD offset of the next segment to fetch
	MapURI                      string  // init segment last written
	Bytes                       int64   // media length this record vouches for
	Duration, RefusedSec        float64
	Muted, MuxFails             int
	Complete                    bool
	Checked                     string // the trust checks' result: VOD length, time since start, timestamp difference
	dir                         string
}
func createStagedSpan(stagingDir string, s stagedSpan) (*stagedSpan, error)
func readStagedSpans(stagingDir, streamStart string) []*stagedSpan // other broadcasts' records left out; by FromMs
func (s *stagedSpan) appendMedia(data []byte) error                 // truncates to Bytes first, then writes and syncs
func (s *stagedSpan) save() error                                   // utils.WriteFileAtomic
func (s *stagedSpan) coveredToMs() int64                            // Span.ToMs when Complete, else up to NextSec

type spanWork struct {
	Span   gapSpan
	Resume *stagedSpan // nil: a new directory
}
func remainingSpans(wanted []gapSpan, staged []*stagedSpan) []spanWork
func stagedGapFootage(stagingDir string) bool // any record with Bytes > 0 and no "done" marker
func pruneToGapFill(stagingDir string, keepChat bool) error
func removeGapFill(stagingDir string) error // writes "done" first, then removes
```

New keep `keepStagingForGapFill`, ahead of the tail and chat keeps; `expires()` is false for it.

- [ ] **Step 1: Write the failing tests.**

```go
func TestRemainingSpans(t *testing.T)
// nothing staged -> the wanted spans; a complete span -> nothing left
// a partial span whose end is unchanged -> one work with Resume set
// a hole that grew at its end -> a new span from the staged end; grew at its start -> a new span up to the staged start
// a remainder under 2 s -> dropped; a staged span no longer wanted -> no work, and still in readStagedSpans

func TestStagedSpanSurvivesAKillMidWrite(t *testing.T)
// save at Bytes=4, 3 more bytes on disk unsaved; reopen and appendMedia("XY") -> the file is the 4 bytes + "XY"

func TestGapFillDirIsInvisibleToStagingReaders(t *testing.T)
// staging holding only gapfill/1/{media.bin,span.json}: HasSegmentFiles, HasStagingFiles, discoverStagingMedia,
// stagedSegDirs, stagedAsideRecordings, stagedMuxGaps and hasUnmuxedPartsForJob all report nothing

func TestCleanupKeepsOnlyTheGapFootage(t *testing.T)
// Finished job, raw media and gapfill/ -> raw media gone, gapfill/ kept; ChatStatus incomplete -> chat.json kept too
// a seg_N part still unmuxed -> nothing pruned; "done" marker present -> the staging dir is removed
```

- [ ] **Step 2:** Extend `TestJobNeedsStagingMatchesTheCleanupVerdict` with a seventh shield, `shGapFill`, in the media group.
- [ ] **Step 3:** Run `go test ./internal/worker/ -run 'RemainingSpans|StagedSpan|GapFillDir|CleanupKeepsOnly|JobNeedsStaging' -count=1`. Expected: build failure.
- [ ] **Step 4: Implement.** `cleanupStagingAfterMux` prunes for the new keep, and skips the prune when the row has `IncompleteTail`. Its log line names the folder and says the footage is waiting to be added.
- [ ] **Step 5:** Re-run Step 3's command, then `go test ./internal/worker/ -run 'Staging|Orphan|BootLeftover|Cleanup' -count=1`. Expected: PASS.
- [ ] **Step 6: Commit** `feat(worker): staging for Twitch gap footage, kept until it is added`.

---

### Task 3: Download one stretch into staging

Spec § 2 "Fetching".

**Files:**
- Create: `twitch_gapfill_fetch.go`, `twitch_gapfill_fetch_test.go`

**Interfaces — Consumes:** `stagedSpan`, `twitchGapFiller.fetchRetry`, `refusedVodSegment`, `isMutedVodSegment`. **Produces:**

```go
type vodPlaylist struct {
	Segs    []engine.HlsSegment
	Offsets []float64 // vodSegmentOffsets
	EndList bool
}
func (f *twitchGapFiller) loadVodPlaylist(ctx context.Context, url string) (*vodPlaylist, error)

var errSpanStopped = errors.New("the archive VOD stopped serving the span")

type spanFetchOpts struct {
	// Early: a refusal ends the fetch with errSpanStopped. Otherwise refused segments are skipped, as cutSpan does.
	Early   bool
	Wait    func(ctx context.Context) bool                  // called before each segment; false ends the fetch
	Refresh func(ctx context.Context) (*vodPlaylist, error) // a fresh playlist, asked for once per refused segment
}
func (f *twitchGapFiller) fetchSpan(ctx context.Context, s *stagedSpan, pl *vodPlaylist, opts spanFetchOpts) error
```

- [ ] **Step 1: Write the failing tests** on `gapFillFixture`, VOD range 0–30 s:

```go
func TestFetchSpanResumesWhereItStopped(t *testing.T)
// cancel after segment 1; a second call fetches only segment 2; media "[v0][v1][v2]"; Complete; Muted == 1
func TestEarlyFetchStopsAtARefusedSegment(t *testing.T)
// segment 1 refused, Refresh called once -> errSpanStopped, media "[v0]", NextSec 10, Complete false
func TestAfterStreamFetchSkipsARefusedSegment(t *testing.T)
// Early false -> media "[v0][v2]", RefusedSec 10, Complete true
func TestFetchSpanWriteFailureKeepsWhatItHad(t *testing.T)
// media.bin replaced by a directory before segment 1 -> an error, the record still reads Bytes of segment 0
func TestFetchSpanWritesTheInitOnceAndAgainWhenItChanges(t *testing.T)
```

- [ ] **Step 2:** Run `go test ./internal/worker/ -run 'FetchSpan|EarlyFetchStops|AfterStreamFetch' -count=1`. Expected: build failure.
- [ ] **Step 3: Implement.** The next segment is the first whose offset is at least `NextSec - 0.01`, so a reloaded playlist continues correctly. Order per segment: `Wait`, fetch, `appendMedia`, `save`.
- [ ] **Step 4:** Re-run Step 2's command. Expected: PASS.
- [ ] **Step 5: Commit** `feat(worker): resumable download of a Twitch VOD stretch into staging`.

---

### Task 4: Fetch while the stream is live

Spec § 2.

**Files:**
- Create: `twitch_gapfill_early.go`, `twitch_gapfill_early_test.go`
- Modify: `orchestrator.go` (new field), `orchestrator_twitch.go`, `worker.go` (wiring), `twitch_gapfill.go` (`stagingCritical` seam)

**Interfaces — Consumes:** Tasks 1–3. **Produces:**

```go
// DownloadOrchestrator.newGapFiller, set by the worker to its newTwitchGapFiller; nil runs no early fetch.
newGapFiller func() *twitchGapFiller
// twitchGapFiller.stagingCritical func() bool: the staging volume at disk_critical (read without touching stagingNotClear)

type earlyGapFetcher struct{ /* … */ }
func (o *DownloadOrchestrator) startEarlyGapFetch(ctx context.Context, jobCtx *JobContext, v *TwitchVariantInfo) *earlyGapFetcher // nil-safe methods
func (e *earlyGapFetcher) partStarted()            // non-blocking wake
func (e *earlyGapFetcher) recording(variant string) // the rendition now being captured
func (e *earlyGapFetcher) stop()                   // cancels and waits; idempotent
type earlyVerdict string // "" accepted, else why the VOD is not used
func earlyVodVerdict(recording bool, vodSec float64, sinceStart time.Duration) earlyVerdict
func writeWantedSpans(stagingDir string, spans []gapSpan) error // gapfill/wanted.json
```

- [ ] **Step 1: Write the failing tests.**

```go
func TestEarlyVodVerdict(t *testing.T)
// recording, 3590 s at 3600 s -> accepted; 3539 s -> refused; 3661 s -> refused; not recording -> refused

func TestEarlyFetchTakesTheOpeningThenALaterHole(t *testing.T)
// part 0 starts 25 s in with a 1 min threshold met by the fixture's clock -> one complete late_start span
// seg_1 starts after a 20 s hole, partStarted() -> a second complete span; kinds late_start, lost
func TestEarlyFetchWaitsForTheVod(t *testing.T)
// findVod "" twice -> pauses of 1 min then 2 min, then the span is fetched; the 6th pause is capped at 15 min
func TestEarlyFetchRefusesTheWrongVod(t *testing.T)
// same timestamps, not recording (the previous broadcast) -> nothing staged; a slipped timeline -> nothing staged
func TestEarlyFetchWaitsOfflineAndOnAFullDisk(t *testing.T) // no request while either holds, then it goes on
func TestEarlyFetchOutlivesAPanic(t *testing.T)             // findVod panics -> logged, stop() returns
func TestCaptureFinishesWhileEveryVodRequestFails(t *testing.T)
// newEndVerdictHarness + adBreakBroadcast, every seam returning an error -> Finished, same parts as without the fetcher
func TestResumedCaptureContinuesItsStagedSpan(t *testing.T) // a partial record on disk at start -> Resume used, one dir
```

- [ ] **Step 2:** Run `go test ./internal/worker/ -run 'Early|CaptureFinishesWhile|ResumedCaptureContinues' -count=1`. Expected: build failure.
- [ ] **Step 3: Implement the fetcher.** On each wake: `gapSpansFor(start, stagedPartCoverages, variant.GapFillAdBreaks, false)`, `withStartPTS`, `writeWantedSpans`, `remainingSpans`, then one span at a time, oldest first. Find the VOD, apply `earlyVodVerdict`, require the VOD to extend one segment past the span, call `spanRange` (an inexact range means no early fetch for that span), then `fetchSpan` with `Early: true`. A failure waits on the 1-to-15-minute backoff, which a wake does not shorten. Info lines: span started, span complete, and, at `stop()`, spans left to the after-stream fill with the reason.
- [ ] **Step 4: Wire it into `ExecuteTwitch`,** live captures only. Start it on `parentCtx` beside the category poll and call `partStarted()` once at start. Call it again from the `onSegmentWritten` wrapper at each part's first segment, after `note`. Call `recording()` from `recordVariant`. Call `stop()` directly after the post-loop `segmentMuxWg.Wait()`, and defer it for every other exit.
- [ ] **Step 5:** Re-run Step 2's command, then `go test -race ./internal/worker/ -run 'Twitch|GapFill|Early' -count=1`. Expected: PASS.
- [ ] **Step 6: Commit** `feat(worker): fetch a live Twitch capture's missed stretches while the stream is live`.

---

### Task 5: Add the staged stretches when the capture finishes

Spec § 4 items 1–7, "When adding fails", "Crashes", "Mux of a failed or cancelled capture".

**Files:**
- Create: `twitch_gapfill_finish.go`, `twitch_gapfill_finish_test.go`
- Modify: `twitch_gapfill.go` (`step`, `commit`), `orchestrator_twitch.go` (`keepTwitchGapFillPlan`), `worker.go` (kick, boot), `worker_verbs.go` (`muxJob`), `boot_leftovers.go`

**Interfaces — Consumes:** Tasks 1–3. **Produces:**

```go
func writeStagedPlan(stagingDir string, p *twitchGapFillPlan) error // gapfill/plan.json, only when gapfill/ exists
func readStagedPlan(stagingDir string) *twitchGapFillPlan
func (w *DownloadWorker) restoreStagedPlan(job *database.Job, stagingDir string) bool // Finished, no row, plan.json: writes the row
// finishStaged is step's path for a plan with staged footage.
func (f *twitchGapFiller) finishStaged(ctx context.Context, plan *twitchGapFillPlan, job *database.Job, lastLook bool) (*gapFillOutcome, string)
// seams on twitchGapFiller, nil in tests that need none:
//   stagingDir func(jobID string) string
//   claim      func(jobID string) (release func(), err error) // opGapFill; refuses while queuedOrRunning
//   cleanup    func(jobID, stagingDir string)
const opGapFill jobOp = "gap-fill"
```

`recoveredPart` gains `variant twitch.TwitchHLSVariant`, so each part is recorded with the rendition it came from.

- [ ] **Step 1: Write the failing tests** on `gapFillFixture` with staged spans.

```go
func TestStagedSpansAreAddedWithoutTheVod(t *testing.T)
// every span complete, findVod fails the test if called -> parts recovered1, the recording, recovered2 in time order;
// output_file still the recording; gapfill/ gone; outcome filled, 2 spans
func TestPartialSpanContinuesFromTheFinalVod(t *testing.T) // partial + final VOD -> continued, one commit
func TestPartialSpanIsAddedWhenTheVodIsGone(t *testing.T)
// before the deadline -> still pending; at the last look -> added, Reason names 1 of 2 spans as only partly recovered
func TestAStagedSpanNoLongerWantedIsStillAdded(t *testing.T)
// an ad break staged, then twitch_gap_fill_ad_breaks off: the plan lists only the opening -> both are added
func TestOneCommitWaitsForTheTail(t *testing.T)     // complete opening + open tail -> job's parts unchanged until both are ready
func TestAFullDiskNeverEndsAStagedPlan(t *testing.T) // diskCritical past the deadline -> still due, next look ≤ 3 h
func TestASpanThatNeverMuxesDoesNotHoldTheOthers(t *testing.T)
// span 1 fails to mux on 3 looks, deadline over -> span 2 added; span 1's media kept; Reason contains the gapfill path
func TestCommitIsNotRepeatedAfterACrash(t *testing.T)
// parts already committed, plan still pending -> settled filled, part count unchanged, gapfill/ removed
func TestBootRestoresAPlanFromStaging(t *testing.T)  // Finished, plan.json, no row -> row written, due now
func TestBootRemuxTakesTheStagedPlan(t *testing.T)   // Muxing at boot with plan.json -> Finished with that plan, not deleted
func TestMuxOfACancelledCaptureAddsItsStagedOpening(t *testing.T) // opening added, no tail span
func TestTheSweepIsWokenAfterTheCleanup(t *testing.T) // at the kick the raw media is already gone and gapfill/ is there
```

- [ ] **Step 2:** Run `go test ./internal/worker/ -run 'Staged|PartialSpan|OneCommit|FullDiskNever|NeverMuxes|CommitIsNot|BootRe|MuxOfACancelled|WokenAfter' -count=1`. Expected: build failure.
- [ ] **Step 3: Implement `finishStaged`.** It works on the plan's spans plus every staged span the plan does not list. Complete what is left with `fetchSpan` (`Early: false`) when the VOD is final and passes today's checks, and cut spans with nothing staged by the same route. When every span is complete, or the VOD is unusable, or this is the last look: claim, mux each `media.bin` with `f.mux`, `commit` once, settle, `removeGapFill`, release, `cleanup`. A plan without staged footage keeps taking `fill` unchanged.
- [ ] **Step 4: Make `commit` repeatable.** Before muxing, a recorded part whose file name contains ` - recovered` and whose `UnixStart` equals a span's `FromMs/1000` means the commit already happened.
- [ ] **Step 5: Wire the finalize.** Write `plan.json` before `muxAndFinalize`. In `muxJob`, a boot re-mux uses `readStagedPlan` when it plans nothing itself; only with neither is the row deleted. Move the `gapFillKick` send out of `keepTwitchGapFillPlan` to after each `cleanupStagingAfterMux` in `processJob` and `muxJob`. Call `restoreStagedPlan` from the boot leftovers sweep.
- [ ] **Step 6:** `stepRecovered` keeps staged footage after a panic and puts its folder in the reason.
- [ ] **Step 7:** Re-run Step 2's command, then `go test -race ./internal/worker/ -count=1`. Expected: PASS.
- [ ] **Step 8: Commit** `feat(worker): add early-fetched Twitch stretches to the finished job`.

---

### Task 6: Let the operator's actions interrupt a download

Spec § 4 "Sharing staging".

**Files:**
- Modify: `worker.go` (registry field), `worker_verbs.go` (`afterJobExit`, `muxJob`), `twitch_gapfill_finish.go`
- Create: `twitch_gapfill_yield_test.go`

**Interfaces — Produces:**

```go
func (w *DownloadWorker) beginGapDownload(ctx context.Context, jobID string) (dlCtx context.Context, end func(), ok bool) // ok false: claimed, queued or running
func (w *DownloadWorker) stopGapDownload(jobID string)                                                                   // cancels, waits for end(); no-op when none
```

- [ ] **Step 1: Write the failing tests.**

```go
func TestReinitializeInterruptsAGapDownload(t *testing.T) // blocked in fetch: returns, staging gone, no media handle left open
func TestMuxInterruptsAGapDownload(t *testing.T)          // Finished with an unmuxed part: accepted, and the plan is still due after it
func TestDeleteEndsAGapDownload(t *testing.T)             // OnJobDeleted -> the download ends, nothing is committed
func TestVerbsWaitForARunningCommit(t *testing.T)         // opGapFill held -> Mux refused with ErrStagingBusy naming "gap-fill"
```

- [ ] **Step 2:** Run `go test ./internal/worker/ -run 'InterruptsAGap|EndsAGap|VerbsWait' -count=1`. Expected: build failure.
- [ ] **Step 3: Implement.** The registry is guarded by `stagingClaimMu`, so "claimed" and "downloading" are judged in one step. `afterJobExit` and `muxJob` call `stopGapDownload` before they ask for the claim. An interrupted look counts neither an attempt nor a cut failure.
- [ ] **Step 4:** Re-run Step 2's command with `-race`. Expected: PASS.
- [ ] **Step 5: Commit** `feat(worker): Mux, Reinitialize and Delete interrupt a gap-fill download`.

---

### Task 7: Show progress while recording

Spec § 5.

**Files:**
- Modify: `twitch_gapfill.go` (`GapFillState`, `TwitchGapFillStateOf`), `internal/web/routes/jobs.go`, `cmd/moombox/tui_wiring.go`, `internal/tui/job_details.go`, `internal/tui/app_update.go` (`gapFillFor`), `web/public/modules/utils.js` (`gapFillText`), `web/public/modules/job-details.js`
- Create: `web/tests/fixtures/gap-fill-line-parity.json`
- Test: `cmd/moombox/tui_wiring_pc_test.go` (it pins the `JobGapFill` wiring as source text; update both pinned lines), `twitch_gapfill_state_test.go`, `internal/tui/job_start_gapfill_test.go`, `web/tests/job-start-gapfill.test.mjs`

**Interfaces — Produces:**

```go
const GapFillFetching = "fetching" // the capture is running and stretches are being fetched
// GapFillState and tui.GapFillView gain: Done int `json:"done,omitempty"` — spans fetched so far (fetching only)
func TwitchGapFillStateOf(db *database.Database, job *database.Job, stagingBase string) *GapFillState
```

- [ ] **Step 1: Write the fixture.** Cases `{gapFill, want}`, run by a Go test and a node test:

```json
{ "state": "fetching", "spans": 2, "done": 1 }  -> "Gap-fill: 1 of 2 spans fetched"
{ "state": "fetching", "spans": 1 }             -> "Gap-fill: 0 of 1 span fetched"
{ "state": "fetching", "spans": 0 }             -> ""
```

- [ ] **Step 2: Write the failing state test.** A Downloading live Twitch job with two spans in `wanted.json`, one complete → `{fetching, spans 2, done 1}`. No `wanted.json`, a VOD, a YouTube job or a Cancelled row → nil. A Finished row answers as today.
- [ ] **Step 3:** Run `go test ./internal/worker/ ./internal/tui/ -run 'GapFill' -count=1` and, in `web/tests`, `NO_COLOR=1 node --test job-start-gapfill.test.mjs`. Expected: FAIL.
- [ ] **Step 4: Implement both UIs.** `gapFillFor` also asks for a Downloading job, and `updateJobDetails` also re-fetches while the state is `fetching`. Each asks at most once every 10 s for the same job and status, since progress updates arrive many times a second. Add a test of that limit on each side.
- [ ] **Step 5:** Re-run Step 3's commands, then `go build ./...`. Expected: PASS.
- [ ] **Step 6: Commit** `feat(ui): show gap-fill progress while a Twitch capture records`.

---

### Task 8: Live test, documentation, full gate

**Files:**
- Create: `internal/worker/twitch_gapfill_live_test.go`
- Modify: `.github/scripts/live-tests.sh` (group `twitch`), `docs/spec/architecture.md` (§ Twitch Archive-VOD Gap-Fill), `docs/spec/data-and-storage.md`, `docs/spec/user-interfaces.md`, `docs/spec/operations.md`, `docs/spec/upstream-ports.md`, `docs/spec/appendix-metrics.md`, `SPEC.md`, `docs-site/docs/guide/twitch.md`, `docs-site/docs/guide/terminal-ui.md`, `docs-site/docs/configuration/channels.md`

- [ ] **Step 1: Write `TestLiveTwitchVodAlignsWithLive`,** gated and skipping as `TestLiveTwitchMasterPlaylistParses` does. Find the live channel's growing VOD, skipping with the reason when there is none. Take the live window's newest non-ad segment, wait until the VOD covers it, and assert that `partOffset` succeeds and that the timestamps agree within 0.5 s. Log numbers only.
- [ ] **Step 2:** Add it to the `twitch` group, then run `bash .github/scripts/live-tests.sh twitch --run TestLiveTwitchVodAlignsWithLive --worktree <worktree>`. Expected: PASS. On a SKIP, choose another channel with `--twitch-channel`.
- [ ] **Step 3: Update the documents.** Say what is true now, including the 2026-12-10 measurements in `architecture.md`. The guide says when stretches are fetched, that a deleted VOD no longer loses what was fetched, that an unfinished ending can delay the others by up to 24 hours, and what *N of M spans fetched* means.
- [ ] **Step 4:** Run `go test ./internal/docs/ -count=1`. Expected: PASS.
- [ ] **Step 5:** Run `bash .github/scripts/local-gate.sh --full`. Expected: every gate PASS.
- [ ] **Step 6:** Delete this plan file (implemented plans are not kept) and **commit** `docs: Twitch gap-fill while the stream is live`.

## After the merge

Field checks, for the first real captures: one that joins late on a channel with VODs, one that joins during an ad, and one where the broadcaster reconnects. The last is the only behaviour nobody has measured.
