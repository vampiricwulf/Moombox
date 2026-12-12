package worker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vampiricwulf/Moombox/internal/config"
	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/engine"
	"github.com/vampiricwulf/Moombox/internal/notifications"
	"github.com/vampiricwulf/Moombox/internal/utils"
)

// partBaseRe extracts the shared base from a part filename
// ("{base} - partN.mp4"). muxSegment uses it to pin every later part to the
// FIRST recorded part's base name — see the pinning comment there.
var partBaseRe = regexp.MustCompile(`^(.+) - part\d+\.mp4$`)

// writeDescriptionAtomic writes the description through utils.WriteFileAtomic:
// a uniquely named temp file in the same directory, fsync, chmod 0644 and
// utils.ReplaceFile.
//
// It used to do this by hand — os.WriteFile to a FIXED finalPath + ".tmp",
// then a bare os.Rename — and the old comment's promise, that "a crash
// mid-write can't leave a partially-written .description file that the DB row
// still points at", was only half kept. Three gaps, all closed by the shared
// writer:
//
//   - No fsync at all. os.WriteFile does not sync, so a crash could journal
//     the rename while the data pages never reached disk, leaving exactly the
//     torn file the comment said was impossible.
//   - A fixed temp name. Two jobs whose resolved filename base collides in one
//     output directory shared that single temp; os.CreateTemp gives each
//     writer its own.
//   - A bare os.Rename. Every other output write in this package goes through
//     utils.ReplaceFile, which retries the Windows AV/indexer sharing window
//     instead of reporting it as a hard failure. This one did not.
//
// Plus one deferred temp cleanup in place of the hand-written one. Those
// properties are pinned by writefile_test.go's
// TestWriteFileAtomicSyncsBeforeReplacingTarget,
// TestWriteFileAtomicSyncFailureLeavesNoTempAndTargetUntouched,
// TestWriteFileAtomicRenameFailureLeavesNoTempAndTargetIntact and
// TestWriteFileAtomicUsesAUniqueTempName — cited here rather than re-tested
// from this side.
//
// The bytes on disk are unchanged: the body is written verbatim, there is no
// encoder, and TestWriteDescriptionAtomicWritesTheBodyVerbatim pins it. The
// one deliberate difference is the POSIX mode — exactly 0644 now
// (WriteFileAtomic chmods) rather than 0644 masked by the process umask. A
// no-op on Windows and on a default-umask Linux host; on a umask 077 host the
// .description widens from 0600 to 0644, matching every other file the shared
// writer produces.
func writeDescriptionAtomic(finalPath, body string) error {
	return utils.WriteFileAtomic(finalPath, []byte(body), 0o644)
}

// resolveFreshFilename resolves the filename template against fresh job
// metadata (title, channel name, and start time may have been updated during
// stream processing). Returns the resolved name (falling back to the current
// jobCtx.Filename when the lookup or template comes up empty) and the fresh
// job row (nil when the lookup failed). Does NOT mutate jobCtx — background
// part-mux goroutines call this concurrently with the download loop.
func (o *DownloadOrchestrator) resolveFreshFilename(jobCtx *JobContext) (string, *database.Job) {
	freshJob, err := o.db.GetJob(jobCtx.Job.ID)
	if err != nil || freshJob == nil {
		return jobCtx.Filename, nil
	}
	template := jobCtx.Config.FilenameTemplate
	var dateStr *string
	if freshJob.StreamStartTime != "" {
		dateStr = &freshJob.StreamStartTime
	} else if freshJob.CreatedAt != "" {
		dateStr = &freshJob.CreatedAt
	}
	templateID := freshJob.VideoID
	if freshJob.Platform == "twitch" {
		templateID = freshJob.ID
	}
	resolved := config.ResolveTemplate(template, config.TemplateVariables{
		Title:   freshJob.Title,
		ID:      templateID,
		Channel: freshJob.ChannelName,
		Date:    dateStr,
	})
	if resolved == "" {
		resolved = jobCtx.Filename
	}
	return resolved, freshJob
}

const (
	// muxShortfallTolerance is how much shorter than its input a muxed output
	// may be before it is treated as truncated. Two Twitch VOD segments'
	// worth (10 s each) — the coarsest segment duration in play — so ordinary
	// container-metadata rounding never trips it.
	muxShortfallTolerance = 20 * time.Second
	// muxDurationCheckFloor is the shortest input the check judges at all. A
	// fragmented raw stream's container metadata is unreliable and often
	// reports a fraction of the real length, so only a plausibly long input
	// is compared; anything shorter is skipped rather than guessed at.
	muxDurationCheckFloor = 60 * time.Second
)

// muxedOutputIsShort reports whether a muxed output is short enough to mean
// FFmpeg's `-c copy` stopped at the first undemuxable fragment. It exits 0
// when that happens, so a truncated .mp4 used to finish as a clean job with
// nothing comparing it against what went in (sweep-2 ENGINE-9).
//
// Both durations are seconds as ffprobe reports them. The check is
// deliberately one-sided and conservative: an input the probe could not read
// (0) or one too short to judge is never flagged, and an output LONGER than
// its input never is either.
func muxedOutputIsShort(inputSec, outputSec float64) bool {
	if inputSec < muxDurationCheckFloor.Seconds() || outputSec <= 0 {
		return false
	}
	return inputSec-outputSec > muxShortfallTolerance.Seconds()
}

// verifyMuxedDuration probes the longest input beside the already-probed
// output and returns an error naming both durations when the output is short.
// It is the check for inputs whose own fragments cannot measure a copy —
// MPEG-TS and WebM captures, progressive MP4s, and a fragmented MP4 the walk
// could not read — and verifyAgainstStaging hands it those; a fragmented MP4
// the walk reads is measured track by track by its fragments instead, since
// ffprobe's mov demuxer stops at a damaged fragment exactly where the copy
// did (W30-A11).
//
// Failing the mux is the point: the alternative this replaces was a Finished
// row over a third of a recording, with the staging the missing part still
// lives in deleted on the way out. An error leaves the job in Error with the
// numbers in its message and staging untouched (both cleanup paths only run
// after a mux that returned nil), so the Mux action can re-run the copy once
// the input is repaired. Every call site runs it through verifiedCopy, on the
// copy still under FFmpeg's temporary name, so a rejected copy is removed
// without ever taking the archive's name — the footage is in the INPUT, and a
// short file under that name is what the re-mux used to have to write over.
//
// The flag path is deliberately NOT used here: incomplete_tail means "the
// DOWNLOAD is missing segments" and steers Retry into re-downloading, which
// fixes nothing when the bytes are already on disk and it is the copy that
// stopped early.
//
// An input is measured by its SPAN (ffprobeData.spanSec), not its probed
// duration: a fragmented MP4 that begins past the start of the broadcast —
// every later part of a split, a recording resumed or started at sq>0 —
// probes with its start time folded into its duration, and the copy, which
// starts at zero, read as exactly that many seconds short. The check rejected
// such a part at every attempt, finalize and Mux action alike, and left it in
// staging with nothing wrong with it.
func (o *DownloadOrchestrator) verifyMuxedDuration(ctx context.Context, jobID string, outputSec float64, inputs ...string) error {
	var longest float64
	for _, in := range inputs {
		if in == "" {
			continue
		}
		if span := o.runFFprobe(ctx, in).spanSec(); span > longest {
			longest = span
		}
	}
	if !muxedOutputIsShort(longest, outputSec) {
		return nil
	}
	o.logger.Error("muxed output is shorter than its input — the copy stopped at a bad fragment",
		"jobID", jobID, "inputSeconds", longest, "outputSeconds", outputSec)
	return fmt.Errorf("mux produced %.0fs from a %.0fs input (%.0fs missing) — the copy stopped at a bad fragment; the short output was removed and staging is preserved, re-run the Mux action",
		outputSec, longest, longest-outputSec)
}

// muxVerdict is what verifiedCopy found out about a copy: the probe of the
// finished file, which the row's resolution and length come from, the
// shortfall verdict when it came out short, and the inputs as copyStaged
// walked them — whether one was repaired, or could not be vouched for, is
// what keeps a caller's staging (stagedInputs.keepsStaging).
type muxVerdict struct {
	probe  *ffprobeData
	short  error
	inputs *stagedInputs
}

// verifiedCopy is ENGINE-9's duration check as the copy's engine.OutputCheck.
// It probes the finished copy while it is still under FFmpeg's temporary name
// and rejects it when verifyAgainstStaging finds it short of its inputs, so a
// short copy is removed before it can take the archive's name
// (engine.Muxer.writeOutput). It records what it found in v; a copy ffprobe
// cannot read passes, as it did when the check ran after the mux.
//
// Unless ctx ended under the check. Every probe here runs on ctx, so a
// Cancel (or a Stop) that lands after FFmpeg has returned kills them: the
// copy's probe comes back nil, or the inputs' do and nothing reads as short —
// "could not be read" where the truth is "was not checked". Such a copy
// fails with the context's error, as one whose FFmpeg was cancelled does, and
// never takes the archive's name. It matters since owner ruling R-H2: the
// finishing mark re-claims a row cancelled after a copy that returned nil,
// writes it Finished and lets its staging go, so nil must mean the copy was
// compared with what was staged.
func (o *DownloadOrchestrator) verifiedCopy(jobID string, v *muxVerdict, ins *stagedInputs) engine.OutputCheck {
	return func(ctx context.Context, path string) error {
		o.logger.Debug("checking the muxed copy against its staged inputs", "jobID", jobID)
		v.probe = o.runFFprobe(ctx, path)
		if v.probe != nil {
			v.short = o.verifyAgainstStaging(ctx, jobID, v.probe, ins)
		}
		if v.short != nil {
			return v.short
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("the copy's check was cut short: %w", err)
		}
		return nil
	}
}

// discardRejectedMuxOutput deletes a muxed output the finalize rejected after
// it was renamed into place: a part whose chat could not be copied beside it.
// A copy found short never gets that far (verifiedCopy).
//
// The alternative is what shipped with ENGINE-9: the truncated .mp4 stayed in
// the output directory wearing the archive's own name while the row went to
// Error with output_file empty, so no UI could play or delete it, the orphan
// sweep offered it as an unowned file, and the Mux action's retry landed
// beside a bad file rather than over it. The footage is not lost by this —
// the INPUT is what holds it, and staging is preserved for exactly that
// reason. Best-effort: a removal that fails leaves the old situation, which
// the error message already describes.
func (o *DownloadOrchestrator) discardRejectedMuxOutput(jobID, outputFile string) {
	if err := os.Remove(outputFile); err != nil && !os.IsNotExist(err) {
		o.logger.Warn("could not remove the rejected muxed output; it stays under the archive's name",
			"output", outputFile, "err", err, "jobID", jobID)
	}
}

// stagedRestartAsides returns the set-aside recordings in ONE dir, oldest
// stamp first (the order they were captured in).
//
// The engine preserves rather than truncates a headed recording it cannot
// resume (engine.StagedRestartSuffix), and until this list existed nothing in
// the worker could see those files: they are not what discoverStagingMedia
// recognises, so they were invisible to the mux, to the part scan, and to
// every cleanup — which meant a fresh capture finishing cleanly deleted them.
// The sidecar twin (<file>.restart-<ts>.resume.json) is excluded by
// engine.IsStagedRestartPath: muxing a JSON file is not a recovery.
//
// Asides only, never the live recording, and no Stat of candidate media
// names: the orphan sweep asks for asides and nothing else, for every job,
// on every pass (jobNeedsStaging and scanStagingOrphans in
// internal/worker/orphans.go, via stagedAsideRecordings): one ReadDir per dir
// is the whole cost, and a result that never contains the live recording is
// also the correct ANSWER there — an ordinary staging file is not
// captured-and-never-muxed footage.
func stagedRestartAsides(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var asides []string
	for _, e := range entries {
		if e.IsDir() || !engine.IsStagedRestartPath(e.Name()) {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if fileExists(p + asideRecoveredMarker) {
			continue // already muxed; only its removal failed
		}
		asides = append(asides, p)
	}
	sort.SliceStable(asides, func(i, j int) bool {
		return stagedRestartStamp(asides[i]) < stagedRestartStamp(asides[j])
	})
	return asides
}

// stagedRestartStamp is the unix timestamp the engine stamped into an aside's
// name, or 0 for anything else (which sorts such a name first — a name
// engine.IsStagedRestartPath already vouched for cannot reach that branch).
func stagedRestartStamp(path string) int64 {
	name := filepath.Base(path)
	i := strings.LastIndex(name, engine.StagedRestartSuffix)
	if i < 0 {
		return 0
	}
	stamp, err := strconv.ParseInt(name[i+len(engine.StagedRestartSuffix):], 10, 64)
	if err != nil {
		return 0
	}
	return stamp
}

// stagedAsideRecordings returns every set-aside recording under a job's
// staging tree — the root and each seg_N part dir — in recording order.
// Empty for the overwhelmingly common case of a staging dir the engine never
// had to set anything aside in.
func stagedAsideRecordings(stagingDir string) []string {
	var out []string
	dirs := []string{stagingDir}
	// Every seg_N dir, tombstoned ones included. A tombstone marks a part's
	// MEDIA as folded into a merge; a recording set aside in that dir is not
	// merged content, and a scan that skipped the dir made it invisible to
	// both the aside recovery and every shield that keeps staging for it.
	for _, sd := range segDirsOf(stagingDir, true) {
		dirs = append(dirs, sd.dir)
	}
	for _, dir := range dirs {
		out = append(out, stagedRestartAsides(dir)...)
	}
	return out
}

// asideGroup is one restart's worth of set-aside recordings: the video and
// audio halves the engine set aside together (a DASH capture runs one
// SegmentDownloader per stream and both stamp the same second), or whichever
// single file a single-stream capture left behind.
type asideGroup struct {
	stamp string   // the literal timestamp text, reused in the output name
	video string   // "" when the restart set aside audio only
	audio string   // "" for a muxed HLS capture, a single-file VOD and video-only DASH
	files []string // every file in the group, in the order the scan found them
}

// groupStagedAsides folds a flat list of asides into one group per (staging
// dir, timestamp, recording), classifying each file by the stem the engine
// stamped — the same names discoverStagingMedia recognises. Input order is
// preserved, so groups come back oldest recording first.
//
// A shared stamp does not make one recording. setAsideStagedMedia sets every
// live-shape capture in a dir aside under ONE stamp, so an HLS video.ts an
// earlier session left beside a DASH capture shares the DASH pair's stamp.
// Grouped by the stamp alone it joined the pair's group with no slot of its
// own: muxStagedAsides muxed the pair, verified the copy against the pair,
// and then removed every file in the group — the video.ts unmuxed. The
// recording a stem belongs to (asideRecordingOf) is part of the key, so the
// video.ts is a group, and a sibling, of its own.
//
// The two halves of one DASH restart are stamped by two SegmentDownloaders,
// each reading the clock itself, so a restart that straddles a second
// boundary stamps them a second apart. Grouping by the exact stamp alone made
// that one recording two single-stream siblings; pairStraddledHalves rejoins
// them.
func groupStagedAsides(asides []string) []asideGroup {
	var order []string
	byKey := map[string]*asideGroup{}
	bucketOf := map[string]string{}
	for _, p := range asides {
		base := filepath.Base(p)
		i := strings.LastIndex(base, engine.StagedRestartSuffix)
		if i < 0 {
			continue // engine.IsStagedRestartPath already vouched for the name
		}
		stem, stamp := base[:i], base[i+len(engine.StagedRestartSuffix):]
		bucket := filepath.Dir(p) + "\x00" + asideRecordingOf(stem)
		key := bucket + "\x00" + stamp
		g := byKey[key]
		if g == nil {
			g = &asideGroup{stamp: stamp}
			byKey[key] = g
			bucketOf[key] = bucket
			order = append(order, key)
		}
		g.files = append(g.files, p)
		if stem == "audio_stream" || stem == "audio.m4a" || stem == hlsAudioFile {
			g.audio = p
		} else {
			g.video = p
		}
	}
	out := make([]asideGroup, 0, len(order))
	buckets := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, *byKey[k])
		buckets = append(buckets, bucketOf[k])
	}
	return pairStraddledHalves(out, buckets)
}

// asideRecordingOf names the recording an aside's stem belongs to: the two
// halves of one DASH capture (video_stream, audio_stream) are one recording,
// and so are the two halves of one whole-file download (video.mp4,
// audio.m4a), and the two halves of one demuxed HLS capture (video.ts,
// audio.ts). A video.ts with no audio.ts beside it — a muxed master's
// capture — is a recording of its own all the same.
func asideRecordingOf(stem string) string {
	switch stem {
	case "audio_stream":
		return "video_stream"
	case "audio.m4a":
		return "video.mp4"
	case hlsAudioFile:
		return "video.ts"
	}
	return stem
}

// pairStraddledHalves merges a video-only group into the audio-only group of
// the same staging dir and recording stamped one second either side of it —
// one DASH restart whose two downloaders read the clock on either side of a
// second boundary. Two separate restarts are never a second apart (each is a
// full downloader restart), so the pairing cannot join two recordings; nor
// can it join a video.ts to an audio_stream, which are never one recording
// however close their stamps. The merged group keeps the video half's stamp
// and position. buckets[i] is groups[i]'s (dir, recording).
func pairStraddledHalves(groups []asideGroup, buckets []string) []asideGroup {
	used := make([]bool, len(groups))
	for i := range groups {
		if used[i] || groups[i].video == "" || groups[i].audio != "" {
			continue
		}
		vs, err := strconv.ParseInt(groups[i].stamp, 10, 64)
		if err != nil {
			continue
		}
		for j := range groups {
			if j == i || used[j] || buckets[j] != buckets[i] || groups[j].audio == "" || groups[j].video != "" {
				continue
			}
			as, err := strconv.ParseInt(groups[j].stamp, 10, 64)
			if err != nil || (as-vs != 1 && vs-as != 1) {
				continue
			}
			groups[i].audio = groups[j].audio
			groups[i].files = append(groups[i].files, groups[j].files...)
			used[j] = true
			break
		}
	}
	out := groups[:0]
	for i, g := range groups {
		if !used[i] {
			out = append(out, g)
		}
	}
	return out
}

// Aside is one restart's worth of set-aside recording, as the UIs see it: the
// GROUP, never the individual files. A DASH restart sets the video and audio
// halves aside under the same second and muxStagedAsides recombines them into
// a single output, so "two asides" must mean two recordings an operator can
// get back, not four files on disk.
type Aside struct {
	// Path is the group's video half (its audio half for an audio-only
	// capture) — enough to identify the recording in a tooltip or a log line,
	// and never used to address it: recovery works from the staging dir.
	Path string `json:"path"`
	// Size is every byte of the group, both halves included.
	Size int64 `json:"size"`
	// Timestamp is the second the engine stamped into the name, rendered as
	// RFC 3339 UTC — the project's wire format for a time. Empty only if the
	// stamp is unparseable, which engine.IsStagedRestartPath already excludes.
	Timestamp string `json:"timestamp"`
	// HasResumeSidecar reports whether the aside still has its .resume.json
	// twin. Informational: recovery muxes the bytes either way, and the twin
	// is deleted with the recording it describes.
	HasResumeSidecar bool `json:"hasResumeSidecar"`
}

// AsideReport is one job's staging directory as the recovery surfaces read it.
type AsideReport struct {
	// Groups is in stagedAsideRecordings' order: the staging root's asides
	// first, then each seg_N part dir's, oldest first WITHIN each — a split
	// job's part-1 restart therefore follows a later root restart. Never nil:
	// the UIs index into it, and a job that never staged anything must answer
	// [] rather than null.
	Groups []Aside `json:"groups"`
	// KeptChatSidecar reports whether the staging dir still holds the chat
	// capture keepOnlyChatCapture preserves (worker.go). A recovery carries it
	// beside the first recovered file, which is the only way it ever reaches
	// the output directory for a job whose own finalize had no chat to copy.
	//
	// Only computed when Groups is non-empty: finding it costs a tree walk,
	// this report is built on every GET /api/jobs/{id}, and neither UI renders
	// the flag without a recording to recover beside.
	KeptChatSidecar bool `json:"keptChatSidecar"`
}

// ScanAsides reports the set-aside recordings in one job's staging directory.
//
// Takes (stagingBase, jobID) rather than a directory for the same reason
// HasSegmentFiles (staging.go) does: the REST layer already reads the base out
// of the config store and has no worker instance to ask.
func ScanAsides(stagingBase, jobID string) AsideReport {
	return asideReport(filepath.Join(stagingBase, jobID))
}

// asideReport is ScanAsides over an already-resolved directory — the form the
// orchestrator uses, where the job context carries the path.
func asideReport(stagingDir string) AsideReport {
	groups := groupStagedAsides(stagedAsideRecordings(stagingDir))
	out := AsideReport{Groups: make([]Aside, 0, len(groups))}
	if len(groups) == 0 {
		// Short-circuit the tree walk. This runs on every GET /api/jobs/{id},
		// and the overwhelmingly common answer is "nothing was ever set
		// aside" — for which the chat flag is not rendered by either UI
		// anyway, because both gate the whole section on having a recording
		// to recover.
		return out
	}
	out.KeptChatSidecar = findKeptChatCapture(stagingDir) != ""
	for _, g := range groups {
		// groupStagedAsides classifies every file into video or audio, and a
		// group only exists because a file landed in one of them, so exactly
		// one of these is set for a single-stream capture and video wins for a
		// DASH pair.
		path := g.video
		if path == "" {
			path = g.audio
		}
		a := Aside{Path: path, Timestamp: asideTimestamp(g.stamp)}
		for _, p := range g.files {
			if info, err := os.Stat(p); err == nil {
				a.Size += info.Size()
			}
			if fileExists(engine.StagedRestartSidecar(p)) {
				a.HasResumeSidecar = true
			}
		}
		out.Groups = append(out.Groups, a)
	}
	return out
}

// asideTimestamp renders the unix-seconds stamp the engine wrote into an
// aside's name as RFC 3339 UTC. Empty for anything unparseable — which
// engine.IsStagedRestartPath has already excluded by the time a name reaches
// here, so the empty return is a guard, not a case.
func asideTimestamp(stamp string) string {
	secs, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil {
		return ""
	}
	return time.Unix(secs, 0).UTC().Format(time.RFC3339)
}

// findKeptChatCapture returns the chat capture a preserved staging dir still
// holds, or "" when there is none.
//
// The set of files that COUNT as the chat capture is isChatCaptureFile's
// (worker.go) — the same rule keepOnlyChatCapture prunes down to, so the two
// cannot disagree about what survived. The file this returns is the narrow
// member of that set: chat.json itself is the only one a recovery can copy
// beside an output, because chat.json.resume.json is a resume offset map and
// chat.json.lostbatch.json is a spill, and neither is a chat archive.
//
// Any depth, because a quality- or gap-split job keeps each part's chat beside
// that part's media in seg_N/.
func findKeptChatCapture(stagingDir string) string {
	if stagingDir == "" {
		return ""
	}
	var found string
	_ = filepath.WalkDir(stagingDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if !isChatCaptureFile(name) {
			return nil
		}
		if name == "chat.json" {
			found = p
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// asideOutputCollisionLimit bounds asideOutputPath's counter. Reaching it
// needs a hundred asides sharing one stem and one second, which no capture
// produces; the bound exists so the search can never run away, and the false
// return so it can never hand back a name it did not check.
const asideOutputCollisionLimit = 100

// asideOutputPath is where one group's recovered file lands: the archive's own
// name with the aside's suffix on it, so the two sort together in the output
// directory. Two groups collide when a root and a seg_N restart share a
// second, or when two recordings in one dir were set aside under one stamp
// (setAsideStagedMedia's video.ts beside a DASH pair); the counter keeps both
// files rather than overwriting one. Reports
// false when every name within the bound is taken — the caller must then leave
// the aside in staging rather than write over somebody's archive.
func asideOutputPath(outputDir, filenameBase, stamp string, used map[string]bool) (string, bool) {
	base := filepath.Join(outputDir, filenameBase+engine.StagedRestartSuffix+stamp)
	for n := 1; n <= asideOutputCollisionLimit; n++ {
		candidate := base + ".mp4"
		if n > 1 {
			candidate = fmt.Sprintf("%s-%d.mp4", base, n)
		}
		if used[normalizePath(candidate)] || fileExists(candidate) {
			continue
		}
		used[normalizePath(candidate)] = true
		return candidate, true
	}
	return "", false
}

// muxStagedAsides muxes every recording the engine set aside into its own file
// beside the job's archive, then deletes it and its resume twin.
//
// An aside is a headed recording the no-truncate guard could not resume
// (engine.StagedRestartSuffix). The fresh capture that replaced it restarted
// at sq=0, so the two OVERLAP: concatenating them into the archive would
// replay the opening, and registering the recovered file as a part would put
// that replay in the job's part list. It is therefore a SIBLING — no segment
// row, surfaced by name in the Warn below, which is the only place an operator
// learns it exists.
//
// Best-effort by design. A mux that fails leaves the aside exactly where it
// was, where hasUnmuxedPartsForJob keeps the whole staging dir from being
// swept — and a later Mux action retries it WHILE THE DIR STILL HOLDS
// RECOGNISED MEDIA; an aside-only dir is not offered the Mux action at all,
// because HasSegmentFiles (discoverStagingMedia) does not know the suffix.
// Either way it never fails the job, whose own recording muxed fine. A copy
// that returned an error is reported in JobContext.FinalizeMuxFailed, which
// the finalize reads during a shutdown (errFinalizeCutShortByShutdown).
//
// Returns the sibling outputs it wrote, oldest recording first. Finalize
// ignores them (its own chat, thumbnail and description handling is about the
// ARCHIVE, not the asides); recoverAsides needs the first one, because the
// chat capture a preserved staging dir is still holding has to land beside
// something.
func (o *DownloadOrchestrator) muxStagedAsides(ctx context.Context, jobCtx *JobContext, outputDir, filenameBase string) []string {
	o.removeRecoveredAsides(jobCtx)
	groups := groupStagedAsides(stagedAsideRecordings(jobCtx.StagingDir))
	if len(groups) == 0 {
		return nil
	}
	used := map[string]bool{}
	var recovered []string
	for _, g := range groups {
		out, ok := asideOutputPath(outputDir, filenameBase, g.stamp, used)
		if !ok {
			o.logger.Error("no free name for a recovered set-aside recording; it stays in staging",
				"aside", strings.Join(g.files, " | "), "tried", filenameBase+engine.StagedRestartSuffix+g.stamp,
				"limit", asideOutputCollisionLimit, "jobID", jobCtx.Job.ID)
			continue
		}
		// ENGINE-9, aside edition — and the one copy whose source is deleted
		// right after it: `-c copy` exits 0 after the first fragment it cannot
		// demux, and an aside is exactly a recording the engine could not
		// resume, its tail the likeliest to hold one. The main and part muxes
		// check the copy's length against their inputs; this one deleted the
		// only copy of the footage behind a sibling holding a fraction of it.
		//
		// A copy that fails, is cancelled or comes out short leaves nothing
		// behind: FFmpeg writes a temporary file the engine renames onto out
		// only once it has exited 0 and this check passed, and removes
		// otherwise. A partial left under out was a moov-less file wearing the
		// archive's own stem, which the output sweep OWNS
		// (engine.RestartSiblingStem) and so never offered for deletion, while
		// asideOutputPath's counter wrote the successful retry to "-2" beside
		// it.
		verdict, err := o.copyStaged(ctx, jobCtx.Job.ID, g.video, g.audio, out, "", nil)
		if err != nil {
			if verdict.short != nil {
				o.logger.Error("a set-aside recording's copy came out short; it stays in staging and the dir is kept",
					"aside", strings.Join(g.files, " | "), "err", err, "jobID", jobCtx.Job.ID)
				continue
			}
			// Reported to the finalize, which reads it only while the
			// worker is stopping (RV-1, RV-7).
			jobCtx.FinalizeMuxFailed = true
			// An FFmpeg the shutdown signalled is not a failed copy (R3-8).
			o.muxFailed("could not mux a set-aside recording; it stays in staging and the dir is kept for a later Mux action",
				"the set-aside recording stays in staging: a finalize left Muxing copies it again at the next start, otherwise a later Mux or Recover action does",
				"aside", strings.Join(g.files, " | "), "err", err, "jobID", jobCtx.Job.ID)
			continue
		}
		o.logger.Warn("a set-aside recording was muxed to its own file beside the archive; it overlaps the start of the main recording, so it is NOT one of the job's parts",
			"output", out, "aside", strings.Join(g.files, " | "), "jobID", jobCtx.Job.ID)
		recovered = append(recovered, out)
		if verdict.inputs.keepsStaging() {
			// Muxed from a repaired copy, or with nothing to vouch for the
			// copy: the aside holds bytes its sibling does not, so it is
			// marked recovered — no later pass muxes it again to "-2" — and
			// NOT removed. Its mux-gap record is what keeps it, and the
			// staging dir, from every removal (removeRecoveredAsides, the
			// boot sweep, the staging cleanup); a half of the same restart
			// that was whole is held with it, so the pair stays a pair.
			o.keepRepairedAside(jobCtx.Job.ID, g, out)
			continue
		}
		for _, p := range g.files {
			// Marked BEFORE the removal: an aside left as it was — its
			// removal failed (a Windows handle), or the process died between
			// the verified copy and the removal — was found again by the next
			// finalize or recovery and muxed a second time, to "-2". The
			// marker takes it out of every aside scan, and
			// removeRecoveredAsides finishes the removal on a later pass.
			if mErr := os.WriteFile(p+asideRecoveredMarker, []byte(out), 0o644); mErr != nil {
				o.logger.Warn("could not mark a recovered set-aside recording before removing it",
					"aside", p, "err", mErr, "jobID", jobCtx.Job.ID)
			}
			if err := removeAsideFile(p); err != nil {
				o.logger.Warn("could not remove a recovered set-aside recording; its marker keeps it from being recovered again",
					"aside", p, "err", err, "jobID", jobCtx.Job.ID)
				continue
			}
			if err := os.Remove(engine.StagedRestartSidecar(p)); err != nil && !os.IsNotExist(err) {
				o.logger.Warn("could not remove a recovered aside's resume sidecar", "sidecar", engine.StagedRestartSidecar(p), "err", err, "jobID", jobCtx.Job.ID)
			}
			if err := os.Remove(p + asideRecoveredMarker); err != nil && !os.IsNotExist(err) {
				o.logger.Warn("could not remove a recovered aside's marker", "marker", p+asideRecoveredMarker, "err", err, "jobID", jobCtx.Job.ID)
			}
		}
	}
	return recovered
}

// asideRecoveredMarker, appended to an aside's path, names the file written
// beside an aside once its recovery is verified, just before the aside is
// removed; it outlives the aside only when the removal fails (a Windows
// handle on it) or the process dies in between. It holds the sibling the
// aside was recovered to.
const asideRecoveredMarker = ".recovered"

// removeAsideFile is os.Remove, a variable so a test can make an aside's
// removal fail the way a Windows handle does.
var removeAsideFile = os.Remove

// removeRecoveredAsides retries the removal of every aside a previous pass
// recovered but could not delete, taking its resume twin and marker with it.
func (o *DownloadOrchestrator) removeRecoveredAsides(jobCtx *JobContext) {
	dirs := []string{jobCtx.StagingDir}
	for _, sd := range segDirsOf(jobCtx.StagingDir, true) {
		dirs = append(dirs, sd.dir)
	}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name, ok := strings.CutSuffix(e.Name(), asideRecoveredMarker)
			if !ok || e.IsDir() || !engine.IsStagedRestartPath(name) {
				continue
			}
			p := filepath.Join(dir, name)
			if hasMuxGapRecord(p) {
				continue // recovered from a repaired copy: kept on purpose (keepRepairedAside)
			}
			if err := removeAsideFile(p); err != nil && !os.IsNotExist(err) {
				continue // still held; the marker keeps it out of the scans
			}
			if err := os.Remove(engine.StagedRestartSidecar(p)); err != nil && !os.IsNotExist(err) {
				o.logger.Warn("could not remove a recovered aside's resume sidecar", "sidecar", engine.StagedRestartSidecar(p), "err", err, "jobID", jobCtx.Job.ID)
			}
			os.Remove(p + asideRecoveredMarker)
		}
	}
}

// pinnedPartLocation returns where a recorded part says its recording lives:
// the part file's directory, the base its "<base> - partN.mp4" name carries,
// and that base relative to outputRoot (the shape the job's filename column
// takes). ok is false when the part has no path, its name is not a part
// name, or it lies outside outputRoot (the output directory moved mid-job),
// in which case the caller keeps the fresh template.
func pinnedPartLocation(outputRoot string, seg database.Segment) (dir, base, rel string, ok bool) {
	if seg.FilePath == "" {
		return "", "", "", false
	}
	m := partBaseRe.FindStringSubmatch(seg.Filename)
	if m == nil {
		return "", "", "", false
	}
	dir = filepath.Dir(seg.FilePath)
	absRoot, rootErr := filepath.Abs(outputRoot)
	absDir, dirErr := filepath.Abs(dir)
	if rootErr != nil || dirErr != nil {
		return "", "", "", false
	}
	r, err := filepath.Rel(absRoot, absDir)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", "", "", false
	}
	return dir, m[1], filepath.Join(r, m[1]), true
}

// recordedArchiveLocation splits a job's recorded output_file into its
// directory and the stem the job's assets share. A part's " - partN" comes
// off, as pinnedPartLocation takes it off for the finalize.
func recordedArchiveLocation(outputFile string) (dir, base string, ok bool) {
	if outputFile == "" {
		return "", "", false
	}
	name := filepath.Base(outputFile)
	if m := partBaseRe.FindStringSubmatch(name); m != nil {
		return filepath.Dir(outputFile), m[1], true
	}
	return filepath.Dir(outputFile), strings.TrimSuffix(name, filepath.Ext(name)), true
}

// copyKeptChatSidecar puts the chat capture a preserved staging dir is still
// holding beside a recovered set-aside recording, and returns where it landed
// ("" when there was nothing to copy, or a copy of it is already in the output
// directory).
//
// The destination is the recovered file's STEM plus ".chat.json", which is how
// every other chat archive in the output directory is named
// (copyAssets writes filenameBase+".chat.json"), so the player and the output
// sweep recognise it without a special case.
//
// Only ever called for the FIRST recovered recording: a stream has one chat
// archive, and copying it beside every sibling would multiply it by the number
// of restarts.
//
// Two ways it can already be there, and they are different:
//   - dst itself, which only a PREVIOUS RECOVERY can have written — finalize
//     never uses the .restart-<ts> stem for an asset.
//   - jobChatPath, the job's own <filenameBase>.chat.json, which a job that
//     finalized before its chat was flagged incomplete really does have.
//     Without this arm a chat-incomplete job that DID finalize ends up with
//     two copies of the same comments under different names.
//
// jobChatPath may be "" for a caller that has no such path to offer.
func copyKeptChatSidecar(stagingDir, output, jobChatPath string) (string, error) {
	src := findKeptChatCapture(stagingDir)
	if src == "" {
		return "", nil
	}
	dst := strings.TrimSuffix(output, filepath.Ext(output)) + ".chat.json"
	if fileExists(dst) || (jobChatPath != "" && fileExists(jobChatPath)) {
		return "", nil
	}
	if err := copyFile(src, dst); err != nil {
		return "", err
	}
	// The capture's raw sidecar goes with it (owner decision FE-16), as
	// copyAssets carries it beside the archive: <stem>.chat.raw.jsonl, which
	// the sweep folds under the recovered recording as it does the chat.
	//
	// A failed copy is an ERROR, returned with the chat's dst: the raw sidecar
	// is the only record of the banners, polls and markers the chat file does
	// not carry (and of every action past the message cap), and the staged one
	// is the only copy. The error used to be dropped (`_ = copyFile`), the
	// recovery's cleanup then saw nothing to keep and deleted it with staging.
	// The caller keeps the capture exactly as it does for a failed chat.json
	// copy (owner decision PR-M6).
	rawSrc := filepath.Join(filepath.Dir(src), "chat.raw.jsonl")
	if fileExists(rawSrc) {
		if err := copyFile(rawSrc, strings.TrimSuffix(dst, ".json")+".raw.jsonl"); err != nil {
			return dst, fmt.Errorf("copy the chat's raw sidecar: %w", err)
		}
	}
	return dst, nil
}

// recoverAsides is the standalone form of the muxStagedAsides call finalize
// makes: same sibling naming, same output directory, same best-effort
// per-group behaviour — reached on demand for a staging dir that holds nothing
// BUT asides, which no finalize will ever visit again.
//
// It is deliberately NOT a widening of the Mux action. /mux and the TUI's A M
// mean "mux the recording", and their HasSegmentFiles gate is what makes that
// true; an aside is footage that overlaps the recording from sequence 0 and
// can only ever be a sibling. Recovery is its own verb (spec §5).
//
// A partial success is REPORTED, not swallowed: muxStagedAsides leaves a group
// it could not read exactly where it was, the aside shield keeps the dir, and
// the caller has to know the recovery did not finish.
func (o *DownloadOrchestrator) recoverAsides(ctx context.Context, jobCtx *JobContext) error {
	// Same fresh-metadata re-resolve muxAndFinalize does: a title edited since
	// the capture must not produce a sibling under the old name.
	if resolved, freshJob := o.resolveFreshFilename(jobCtx); freshJob != nil {
		jobCtx.Filename = resolved
		jobCtx.Job = freshJob
	}
	// The same three lines muxAndFinalize uses to split a template that may
	// carry a subdirectory ("${channel}/...") into a directory and a base.
	filenameBase := jobCtx.Filename
	outputDir := filepath.Dir(filepath.Join(jobCtx.OutputDir, filenameBase+".mp4"))
	filenameBase = filepath.Base(filenameBase)
	// A job that already has an archive gets its siblings beside it, under
	// its stem: where its finalize put the ones it recovered, and the stem the
	// output sweep folds them under. The fresh name is for a job with no
	// archive yet (Cancelled, Error). A title or template edited after the
	// finalize used to send them to a name no archive has, and the sweep then
	// offered them as deletable strays.
	if dir, base, ok := recordedArchiveLocation(jobCtx.Job.OutputFile); ok {
		outputDir, filenameBase = dir, base
	}
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return fmt.Errorf("create output dir: %w", err)
	}
	// The siblings and the copied chat capture share the archive's stem and
	// reach no column of the row, so for the sweep they are strays while
	// FFmpeg writes them — and for a Cancelled or Error job no known stem
	// folds them in either. Claimed like a finalize's output.
	defer claimOutputStem(jobCtx.Job.ID, filepath.Join(outputDir, filenameBase))()

	before := len(groupStagedAsides(stagedAsideRecordings(jobCtx.StagingDir)))
	if before == 0 {
		return ErrNoAsides
	}
	o.logger.Info("recovering set-aside recordings", "groups", before, "jobID", jobCtx.Job.ID)

	recovered := o.muxStagedAsides(ctx, jobCtx, outputDir, filenameBase)
	if len(recovered) > 0 {
		// The job's own chat archive, if its finalize wrote one — the second
		// thing copyKeptChatSidecar refuses to duplicate. Read from the ROW,
		// not rebuilt from the template: chat_file is the absolute path
		// copyAssets recorded, whereas filenameBase was re-resolved from fresh
		// metadata twenty lines up — so a title edited since the finalize would
		// have this look for <new name>.chat.json while the archive on disk
		// still wears the old one, the guard would miss, and the same comments
		// would land twice under two names. The rebuilt path stays as the
		// fallback for a row that never recorded one.
		jobChat := jobCtx.Job.ChatFile
		if jobChat == "" {
			jobChat = filepath.Join(outputDir, filenameBase+".chat.json")
		}
		dst, err := copyKeptChatSidecar(jobCtx.StagingDir, recovered[0], jobChat)
		switch {
		case err != nil:
			// The staged capture is the only copy of what did not land (the
			// chat, or its raw sidecar), and RecoverAsides' cleanup reclaims
			// staging once no media is left in it. "incomplete" is what keeps
			// it there, pruned down to the capture, exactly as copyAssets
			// keeps it after a failed chat copy at finalize (PR-M6). The log
			// line said "it stays in staging" before this write made it true.
			o.db.UpdateJobFields(jobCtx.Job.ID, map[string]any{"chat_status": database.ChatIncomplete})
			o.logger.Error("could not copy the kept chat capture beside a recovered recording; it is kept in staging",
				"err", err, "jobID", jobCtx.Job.ID)
		case dst != "":
			o.logger.Info("the kept chat capture was copied beside the first recovered recording",
				"chat", dst, "jobID", jobCtx.Job.ID)
		}
	}

	if left := len(groupStagedAsides(stagedAsideRecordings(jobCtx.StagingDir))); left > 0 {
		return fmt.Errorf("recovered %d of %d set-aside recordings; %d could not be muxed and stay in staging",
			len(recovered), before, left)
	}
	o.logger.Info("every set-aside recording was recovered", "recovered", len(recovered), "jobID", jobCtx.Job.ID)
	return nil
}

// sendMuxingStarting announces the mux for all THREE mux shapes: both
// finalize paths inside muxAndFinalize (single-file and multi-segment) and
// muxFromStaging's direct-finalize arm, which reaches FFmpeg without passing
// through muxAndFinalize at all.
//
// It used to sit inline in muxAndFinalize, 28 lines BELOW the
// `len(segments) > 0` branch that returns into finalizeMultiSegmentJob — so
// every quality-split and gap-split job silently skipped the `muxing` event,
// which operations.md documents as "FFmpeg mux step begins". A subscriber got
// it for some jobs and not others with no pattern they could see. Called
// before the branch now; owner ruling keeps `muxing` as its own event rather
// than folding it into `finished`.
//
// The job is re-read rather than taken from the status write that comes
// before it, because that write is a conditional one that returns no row,
// and none of the fields below depends on it.
func (o *DownloadOrchestrator) sendMuxingStarting(jobCtx *JobContext) {
	if o.notifier == nil {
		return
	}
	job := jobCtx.Job
	if fresh, err := o.db.GetJob(jobCtx.Job.ID); err == nil && fresh != nil {
		job = fresh
	} else if err != nil {
		// Not fatal — the in-memory job carries the same fields, only
		// staler — but a database read failing here is worth a line, because
		// nothing else in this function would show it and the counts in the
		// embed would simply look behind.
		o.logger.Debug("muxing notification: job re-read failed, using the in-memory job",
			"jobID", jobCtx.Job.ID, "err", err)
	}

	fb := notifications.NewFieldBuilder()
	if job.LastVideoSeq != nil {
		fb.AddInline("Video Segments", fmt.Sprintf("%d", *job.LastVideoSeq))
	}
	if job.LastAudioSeq != nil {
		fb.AddInline("Audio Segments", fmt.Sprintf("%d", *job.LastAudioSeq))
	}
	if job.TotalChatMessages != nil {
		fb.AddInline("Chat Messages", fmt.Sprintf("%d", *job.TotalChatMessages))
	}
	if job.DownloadStartedAt != "" {
		if startTime, err := time.Parse(time.RFC3339, job.DownloadStartedAt); err == nil {
			fb.AddInline("Download Time", formatDurationHuman(time.Since(startTime)))
		}
	}
	// The one row→facts mapper (notify_facts.go), off the RE-READ row rather
	// than jobCtx.Job — that re-read is what the rest of this embed is built
	// from, and the author line is exactly the kind of field a long download
	// can have filled in since the context was last refreshed. `muxing` is a
	// lifecycle event and Manager.planLifecycle keys on Opts.JobID: without
	// it this stage could never be folded into the job's edited message, and
	// the dashboard deep link, which needs JobID and Author both, would not
	// apply.
	f := NotifyFacts(job)
	// The operator's Mux of a failed or cancelled job muxes what was
	// captured, which may stop short of the end: "Download complete" was
	// wrong there.
	desc := "Download complete, muxing: %s"
	if jobCtx.CapturedMux {
		desc = "Muxing the captured media: %s"
	}
	o.notifier.Send("Muxing Starting",
		fmt.Sprintf(desc, notifications.EscapeMarkdown(job.Title)),
		notifications.TypeMuxing,
		fb.Build(),
		notifications.SendOptions{
			URL:       f.URL,
			Thumbnail: f.ThumbnailURL,
			Event:     "muxing",
			Author:    notifyAuthor(f),
			Platform:  f.Platform,
			JobID:     f.ID,
		},
	)
}

func (o *DownloadOrchestrator) muxAndFinalize(ctx context.Context, jobCtx *JobContext, result *DownloadResult) error {
	o.logger.Info("muxing", "jobID", jobCtx.Job.ID)

	// A chapter import rewriting this job's archive is let finish first
	// (owner decision PR-M5): its re-mux renames its copy of the archive it
	// read over whatever is at the name, so a finalize that wrote the new
	// recording there meanwhile was replaced by the old, shorter one. The
	// verbs that start a run refuse or wait while an import holds the claim
	// (StagingClaimHolder, afterJobExit); this is for a run that was
	// already going, or started another way.
	if o.waitArchiveRewrite != nil && !o.waitArchiveRewrite(ctx, jobCtx.Job.ID, "the finalize") {
		return ctx.Err()
	}

	// Re-resolve filename template with fresh metadata (matches TS muxFinalize behavior).
	if resolved, freshJob := o.resolveFreshFilename(jobCtx); freshJob != nil {
		jobCtx.Filename = resolved
		// Update local job reference for notifications below
		jobCtx.Job = freshJob
	}
	// The finalize's Muxing write, for both shapes, ahead of everything it
	// muxes and of the announcement. Every caller — the orchestrators,
	// MuxJob — wrote Muxing already, decided on a status read earlier, so
	// this applies only to a row with no outcome: an operator's Cancel that
	// landed since, before the caller's listener heard it, was written over
	// and the mux ran on, announced. A refusal stops the finalize with
	// nothing muxed and staging kept. Ahead of the unrecorded-part recovery
	// too: below it, a refused finalize of split staging still stream-copied
	// every unrecorded part into the output directory and recorded its row
	// — FFmpeg run over a recording after its Cancel, and part rows added
	// to a Cancelled or Finished row.
	if writeUnlessOutcome(o.db, jobCtx.Job.ID, map[string]any{
		"status": database.StatusMuxing,
	}) {
		return ErrCancelled
	}

	// Until the Finished write below names them, the files this writes are
	// on no row: keep the orphan sweep and its deletes off them.
	defer claimOutputStem(jobCtx.Job.ID, filepath.Join(jobCtx.OutputDir, jobCtx.Filename))()

	// Recover parts whose mux never persisted a segment row — a daemon
	// restart killed the background FFmpeg before AddSegment, or an
	// in-process part mux failed and was only logged. This must run BEFORE
	// the finalize shape is decided: without it the multi-segment path sees
	// only the recorded rows, the single-part rename can promote a LATER
	// part to the plain name as if it were the whole recording, and
	// processJob's staging cleanup then deletes the unmuxed media for good.
	// No-op when the job has no seg_N staging dirs.
	o.muxUnrecordedSegments(ctx, jobCtx)

	// A7: announce the mux BEFORE the shape is chosen. The branch below
	// returns into finalizeMultiSegmentJob, which never reached the inline
	// send this replaces.
	o.sendMuxingStarting(jobCtx)

	// A split job whose from-the-start download completed: that recording
	// is the archive, and the parts — every one recorded now, by the
	// recovery above — move aside beside it rather than finalize over it.
	// The multi-segment path below never looks at root media once part 0 is
	// recorded, so without this the complete download was ignored and then
	// deleted with staging.
	if vodRootState(jobCtx.StagingDir) == vodRootComplete {
		if err := o.supersedePartsWithVod(jobCtx); err != nil {
			return fmt.Errorf("supersede the parts with the complete download: %w", err)
		}
	}

	// Multi-segment path: if the job has segments (from part splitting),
	// the individual part .mp4 files are already muxed. We just need to
	// handle assets (chat, thumbnail, description) and set the job as finished.
	if segments, err := o.db.GetSegments(jobCtx.Job.ID); err != nil {
		o.logger.Warn("failed to check segments, falling back to single-file mux", "err", err, "jobID", jobCtx.Job.ID)
	} else if len(segments) > 0 {
		return o.finalizeMultiSegmentJob(ctx, jobCtx, segments, result)
	}

	// Resolve output path — template may contain subdirectory (e.g. "${channel}/...")
	filenameBase := jobCtx.Filename
	outputFile := filepath.Join(jobCtx.OutputDir, filenameBase+".mp4")
	outputDir := filepath.Dir(outputFile)
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return fmt.Errorf("create output dir: %w", err)
	}
	// A file this job did not write is at this name — the archive a
	// Reinitialize could not set aside (owner ruling R2-W1b), another
	// recording's under a reused name: it is set aside with its sidecars,
	// and the finalize goes on to write its own. Only when it cannot be
	// renamed does the finalize stop, before anything is muxed and with the
	// staging kept, so a Mux tries again once the operator has moved it.
	if err := o.setForeignFileAside(jobCtx.Job.ID, outputFile, archiveSidecarExts); err != nil {
		return err
	}
	// relBase preserves the full relative path (including channel subdir) for DB
	// storage, so the web handler can resolve files via Join(outputDir, filename).
	relBase := filenameBase
	// Strip subdirectory from filenameBase so asset writes (chat, description,
	// thumbnail) use just the filename, not the full template path. outputDir
	// already includes any subdirectory from the template.
	filenameBase = filepath.Base(filenameBase)

	// Recover anything the no-truncate guard set aside into its own sibling
	// file. Before the main mux on purpose: the aside is footage this job
	// captured, and a main mux that fails (ENGINE-9's short-output check, a
	// missing FFmpeg) must not be what decides whether it is ever readable.
	// The multi-segment shape reaches its own call in finalizeMultiSegmentJob,
	// which this function has already returned into by here — exactly one call
	// per finalize.
	o.muxStagedAsides(ctx, jobCtx, outputDir, filenameBase)
	// A set-aside copy the shutdown killed: the main mux below is a new
	// FFmpeg that can outlive the signal and finish inside the stop's wait,
	// and the row would read Finished with the aside still in staging, which
	// no later start muxes. Nothing is written yet, so the row stays Muxing
	// and the next start runs the copy and the mux again (owner ruling RV-7).
	if jobCtx.FinalizeMuxFailed && o.stopping() {
		return errFinalizeCutShortByShutdown
	}

	videoPath := result.VideoPath
	audioPath := result.AudioPath

	// Only mux if we have files
	if videoPath != "" {
		if _, err := os.Stat(videoPath); err != nil {
			videoPath = ""
		}
	}
	if audioPath != "" {
		if _, err := os.Stat(audioPath); err != nil {
			audioPath = ""
		}
	}

	if videoPath == "" && audioPath == "" {
		return fmt.Errorf("no media files to mux")
	}

	// ENGINE-9: before anything writes Finished over this row, check that the
	// copy actually carried the recording across. A short output errors out
	// here with staging intact rather than finishing clean over a fraction of
	// the archive — checked under FFmpeg's temporary name (verifiedCopy), so
	// the archive's own name is only ever a copy that passed. The probe it
	// takes is B5's: the row's resolution, frame rate and length.
	//
	// A staged fMP4 with a damaged fragment is muxed from a repaired copy
	// that leaves out only the unreadable bytes, checked track by track
	// against its fragments' own timeline, and finishes with a gap there; the
	// record copyStaged leaves beside it keeps staging (W30-A11).
	// The archive's chapters (owner decision D23): this single-file shape is
	// the one that carries them.
	// A re-finalize of the same recording keeps a chapter import (owner
	// decisions CJ-2, CK-1: the Mux action's, a Resume's, a retry's): read
	// only from beside the archive the row names (the
	// template may now resolve elsewhere; write moves it to the new name).
	// Never from beside the name this finalize writes when the row names
	// none: a row with no output_file never had an archive, so no import of
	// its own can exist (chapterTargetFor needs one), and a list found at
	// that name is another recording's left behind at a reused name (a
	// deleted row's files kept, a template that resolves alike) — dropped
	// below, as before CJ-2.
	var priorArchive string
	if jobCtx.Job != nil {
		priorArchive = ArchiveSidecarPath(jobCtx.Job.OutputFile, utils.ChaptersSidecarSuffix)
	}
	kept := keptImportFor(jobCtx, o.logger, priorArchive)
	chaptersPath := o.prepareArchiveChapters(ctx, jobCtx, videoPath, audioPath, kept)
	// While FFmpeg copies, the row's progress line says how far it has got
	// (muxReadout, owner ruling R-D1 of 2026-11-10); a copy that makes no archive gets the
	// line it had back.
	readout := o.newMuxReadout(jobCtx)
	verdict, err := o.copyStaged(ctx, jobCtx.Job.ID, videoPath, audioPath, outputFile, chaptersPath, readout.callback())
	if err != nil {
		readout.restore()
		if verdict.short != nil {
			return verdict.short
		}
		return fmt.Errorf("mux: %w", err)
	}
	// The archive is written: from here the job ends Finished, and a Cancel
	// is answered "already finishing" (owner ruling R-C1). One that landed
	// while FFmpeg ran, or while the copy was being checked against the
	// staged inputs (verifiedCopy), stopped it, and the copy above returned
	// its error. One that landed since — the copy checked and under the
	// archive's name, the mark not yet taken — was acknowledged, and the
	// mark re-claims its row: the mux completed, so the job finishes with
	// this file (owner ruling R-H2). Only a row something
	// else moved on meanwhile (a reset verb, the row deleted) stops the
	// finalize here, with the staging kept and the file left, named in the
	// log.
	release, reclaimed, ok := o.finishing(jobCtx.Job.ID, true)
	if !ok {
		o.logger.Warn("the job's row moved on as its archive was written; the row is left as it is, staging is kept, the file is left",
			"jobID", jobCtx.Job.ID, "output", outputFile)
		return ErrCancelled
	}
	defer release()
	if reclaimed {
		// The Cancel the mark superseded cancelled this finalize's context
		// (its listener, queue.Cancel). The tail below — the join offset's
		// probe, the assets — runs on the mux root instead, which only a
		// shutdown cuts. So does what the run does after this finalize
		// (trimAfterFinalize).
		ctx = o.muxRoot()
		jobCtx.FinishReclaimed = true
	}
	probeData := verdict.probe
	// The archive at this name is a new file. A re-finalize of the same
	// recording embedded the import it keeps, and saves it beside the new
	// file with its original (owner decision CJ-2); any other finalize's
	// archive is a new recording, which a list beside the one it replaced no
	// longer describes.
	if kept != nil {
		kept.write(ArchiveSidecarPath(outputFile, utils.ChaptersSidecarSuffix), o.logger)
	} else {
		dropImportedArchiveChapters(outputFile, o.logger)
	}

	// Get file info
	info, err := os.Stat(outputFile)
	if err != nil {
		o.logger.Warn("stat output file", "err", err)
	}

	// Update job status (clear progress fields like TS muxFinalize)
	updates := map[string]any{
		"status":      database.StatusFinished,
		"output_file": outputFile,
		"filename":    relBase + ".mp4",
		"progress":    "",
		"percent":     100.0,
		"speed":       "",
		"eta":         "",
	}
	if info != nil {
		updates["file_size"] = info.Size()
	}

	// Prefer ffprobe metadata over format metadata
	if probeData != nil {
		if probeData.Width > 0 {
			updates["video_width"] = probeData.Width
		}
		if probeData.Height > 0 {
			updates["video_height"] = probeData.Height
		}
		if probeData.Fps > 0 {
			updates["video_fps"] = probeData.Fps
		}
		if probeData.DurationSec > 0 {
			updates["length_seconds"] = int(probeData.DurationSec)
		}
	} else if result.VideoFormat != nil {
		// Fallback to format metadata
		if result.VideoFormat.Width != nil {
			updates["video_width"] = *result.VideoFormat.Width
		}
		if result.VideoFormat.Height != nil {
			updates["video_height"] = *result.VideoFormat.Height
		}
		if result.VideoFormat.Fps != nil {
			updates["video_fps"] = *result.VideoFormat.Fps
		}
	}

	// Where in the broadcast a live YouTube capture began (owner decision
	// CJ-3), for the chapter import's offset; NULL when it is not known, so a
	// re-finalize that can no longer tell does not leave an older value.
	if jobCtx.Job != nil && jobCtx.Job.Platform == "youtube" && !jobCtx.Job.IsVod {
		if join, ok := o.joinOffsetSeconds(ctx, result, videoPath, audioPath); ok {
			updates["join_offset_seconds"] = join
		} else {
			updates["join_offset_seconds"] = nil
		}
	}
	// The wall clock of the archive's time zero, which the dashboard player
	// lines chat up with (owner ruling RV-19): a live YouTube capture's, or a
	// post-live one's that recorded from the live edge, read from what its
	// staged recording recorded; NULL when it is not known and for a VOD
	// downloaded whole, whose archive is the video's own timeline.
	if jobCtx.Job != nil && jobCtx.Job.Platform == "youtube" {
		updates["media_start_time"] = nil
		if anchorsMediaStart(jobCtx.Job, result) {
			if start, ok := mediaStartTime(videoPath, audioPath); ok {
				updates["media_start_time"] = start
			}
		}
	}
	// The missing-audio guard: an archive with no audio stream although the
	// stream advertised sound for what was recorded does not finish silently.
	if jobCtx.Job != nil {
		updates["missing_audio"] = o.archiveMissesAdvertisedAudio(jobCtx, result, videoPath, audioPath, outputFile, probeData)
	}

	// Copy assets (chat, description, thumbnail) to output directory
	o.copyAssets(ctx, jobCtx, outputDir, filenameBase, relBase, updates, false)

	o.keepIncompleteTailProgress(jobCtx.Job.ID, updates)

	// Logged BEFORE the Finished write, not after it. The write untracks this
	// job's per-job log routing synchronously — notifyJobUpdate calls the
	// OnJobChange subscribers inline and cmd/moombox untracks on terminal
	// (CORE-12) — so a completion line emitted afterwards reaches the global
	// log only and the job's own log ends mid-finalize. Everything the line
	// reports is known here.
	o.logger.Info("download complete", "jobID", jobCtx.Job.ID, "output", outputFile)

	// A write that did not land ends the finalize here, ahead of the
	// notification: the caller keeps staging (writeFinished).
	finishedJob, err := o.writeFinished(ctx, jobCtx.Job.ID, updates, outputFile)
	if err != nil {
		return err
	}

	// Send "Download Finished" notification
	o.sendFinishedNotification(jobCtx, finishedJob, outputFile, probeData, info)
	return nil
}

// finishedWriteRetries are the waits between writeFinished's attempts: three
// more over three and a half seconds (owner ruling R3-1). A variable so a test
// does not sleep through them.
var finishedWriteRetries = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}

// writeFinished makes a finalize's Finished write and reports whether the row
// holds it, for both finalize shapes. The archive is in place by now, and what
// the callers do on a nil error is irreversible: the staging directory, the
// only other copy of the recording, is deleted (cleanupStagingAfterMux). So
// the write's result is used, not assumed.
//
// UpdateJobFields answers nil for three different things: the statement
// failed (another process holding the database's write lock past
// busy_timeout, an I/O error, a full or read-only volume), the write applied
// but its read-back failed, or the row was deleted. A fresh read tells them
// apart: a Finished row is the write, and the finalize goes on with it; a row
// that is gone is the operator's delete, answered with finishedRowGoneError,
// which is ErrCancelled as writeUnlessOutcome answers it and carries the
// archive's path so the caller can say where it is and reclaim staging; a row
// that holds another outcome (Error, Cancelled) keeps it, answered
// ErrCancelled; anything else is a write that did not land, and it is made
// again after each of finishedWriteRetries, until ctx ends. Still not
// Finished after the last, the error names the file and the way to record
// it: staging is kept by every caller's error path, and the Mux action
// re-finalizes from it at the same name.
//
// Only the first write is unconditional, as it always was. A retry is decided
// on the read before it, so it applies only while the row holds no outcome
// (State machines rule 3): an Error or a Cancel that landed in between stands.
//
// The finishing mark the callers hold covers the retries as it covers the
// first write, so a Cancel in between is still answered "already finishing".
func (o *DownloadOrchestrator) writeFinished(ctx context.Context, jobID string, updates map[string]any, written string) (*database.Job, error) {
	if job := o.db.UpdateJobFields(jobID, updates); job != nil {
		return job, nil
	}
	for attempt := 0; ; attempt++ {
		cur, err := o.db.GetJob(jobID)
		if err == nil && cur == nil {
			return nil, &finishedRowGoneError{written: written}
		}
		if err == nil && cur.Status == database.StatusFinished {
			return cur, nil
		}
		if err == nil && cur.IsTerminal() {
			return nil, fmt.Errorf("%w: the row became %s before it could be marked Finished; the recording was written to %s and staging is kept",
				ErrCancelled, cur.Status, written)
		}
		if attempt >= len(finishedWriteRetries) {
			break
		}
		wait := time.NewTimer(finishedWriteRetries[attempt])
		select {
		case <-ctx.Done():
			wait.Stop()
			// A delete cancels the job's context too (its OnJobDeleted
			// listener), and only after the delete has committed: a row
			// that is gone now is that delete, answered as the read at the
			// top of a pass answers it, so the caller reclaims staging
			// instead of keeping it under no row. A shutdown leaves the row
			// in place and still ends below.
			if cur, err := o.db.GetJob(jobID); err == nil && cur == nil {
				return nil, &finishedRowGoneError{written: written}
			}
			return nil, o.finishedNotWritten(jobID, fmt.Errorf("the recording was written to %s, but the job was stopped before it could be marked Finished; staging is kept, use Mux to record it", written))
		case <-wait.C:
		}
		o.logger.Warn("the Finished write did not land; trying it again",
			"jobID", jobID, "attempt", attempt+2, "of", len(finishedWriteRetries)+1)
		// Applied, the next pass reads the Finished row and returns it.
		o.db.UpdateJobFieldsUnlessTerminal(jobID, updates)
	}
	return nil, o.finishedNotWritten(jobID, fmt.Errorf("the recording was written to %s, but the database refused to mark the job Finished; staging is kept, use Mux to record it", written))
}

// finishedNotWritten logs writeFinished's failure, naming the archive and
// pointing at Mux, and returns it. The log line is the record that cannot be
// lost: a caller whose job context was cancelled (a Cancel the finishing mark
// re-claimed the row from) returns ctx.Err() in its place, and processJob's
// cancellation path then records nothing of it. The row is left Muxing for
// the boot re-mux in that case; this line says where the file is meanwhile.
func (o *DownloadOrchestrator) finishedNotWritten(jobID string, err error) error {
	o.logger.Error("the job could not be marked Finished: "+err.Error(), "jobID", jobID)
	return err
}

// finishedRowGoneError is writeFinished's answer for a row deleted after its
// archive was written. It is ErrCancelled to every caller (the run ends as a
// cancelled one), and it names the archive: the recording is in place under
// no row, so the caller reclaims staging as a finished finalize would
// (cleanupStagingAfterMux supports a row that is gone, and still keeps
// set-aside recordings, unmuxed parts and mux gaps) and logs where the
// archive is.
type finishedRowGoneError struct{ written string }

func (e *finishedRowGoneError) Error() string {
	return "the job was deleted after its recording was written to " + e.written
}

func (e *finishedRowGoneError) Unwrap() error { return ErrCancelled }

// splitArchiveName names a split archive for writeFinished's error: every
// part, not part 1 alone, so an operator reading it does not take the first
// part for the whole recording. fallback is used when there are no parts.
func splitArchiveName(segments []database.Segment, fallback string) string {
	switch {
	case len(segments) == 0:
		return fallback
	case len(segments) == 1:
		return segments[0].FilePath
	case len(segments) == 2:
		return segments[0].FilePath + " and 1 more part beside it"
	default:
		return fmt.Sprintf("%s and %d more parts beside it", segments[0].FilePath, len(segments)-1)
	}
}

// finishedRowGone reports the archive path when err is writeFinished's
// deleted-row answer.
func finishedRowGone(err error) (string, bool) {
	var gone *finishedRowGoneError
	if errors.As(err, &gone) {
		return gone.written, true
	}
	return "", false
}

// keepIncompleteTailProgress strips the progress/percent overwrites from a
// finalize update map when the job's recording is known to be missing tail
// segments, so the honest values written when the download gave up survive
// into the Finished row.
//
// Both finalize paths otherwise hard-code percent=100 (and blank the progress
// string) for every job that muxes successfully — which is right for a clean
// capture but would put a full progress bar under a knowingly-truncated one
// (the Web UI renders percent unconditionally, so the bar would contradict
// the "Incomplete tail" badge sitting beside it). Deleting the keys rather
// than recomputing them keeps the single source of truth in the orchestrator
// where the seq/head numbers actually live.
//
// The flag is re-read rather than threaded through: it is written after the
// download loop returns but before finalize runs, so the in-memory
// jobCtx.Job copy predates it. A read failure leaves the map untouched —
// i.e. falls back to the pre-existing 100% behavior.
func (o *DownloadOrchestrator) keepIncompleteTailProgress(jobID string, updates map[string]any) {
	fresh, err := o.db.GetJob(jobID)
	if err != nil || fresh == nil || !fresh.IncompleteTail {
		return
	}
	delete(updates, "progress")
	delete(updates, "percent")
}

// errFinalizeCutShortByShutdown is what a finalize returns, with nothing
// written, when one of its own FFmpeg runs that never fail the job failed
// while the worker was stopping (JobContext.FinalizeMuxFailed,
// DownloadWorker.shuttingDown): a split finalize before its finishing mark,
// a single-file one after its set-aside copies and before its main mux.
// Every caller leaves the row as it is, Muxing, for the next start's re-mux:
// MuxJob by its shuttingDown branch, processJob beside its cancellation
// (owner rulings RV-1 and RV-7).
var errFinalizeCutShortByShutdown = errors.New("the finalize was cut short by the shutdown")

// finalizeMultiSegmentJob handles the finalization path for jobs with quality-split segments.
// Individual segment .mp4 files are already muxed; this method copies assets and updates the job.
// result is the download result the finalize was handed (muxAndFinalize's;
// nil from the Mux action's staging, which has none): only its advertised
// segment duration is read, for part 1's join point (splitJoinOffsetSeconds).
func (o *DownloadOrchestrator) finalizeMultiSegmentJob(ctx context.Context, jobCtx *JobContext, segments []database.Segment, result *DownloadResult) error {
	// The plain-name rename, the merge temporaries and the assets are on no
	// row until the writes below land (see outputClaims): claim the job's
	// template stem and every part's base for the whole finalize.
	releases := []func(){claimOutputStem(jobCtx.Job.ID, filepath.Join(jobCtx.OutputDir, jobCtx.Filename))}
	for _, seg := range segments {
		if seg.FilePath != "" {
			releases = append(releases, claimOutputStem(jobCtx.Job.ID, filepath.Join(filepath.Dir(seg.FilePath), mergeBaseName(seg.Filename))))
		}
	}
	defer func() {
		for _, release := range releases {
			release()
		}
	}()

	// Tier 4: opportunistically collapse contiguous same-format parts into
	// one file BEFORE anything below decides the finalize shape, so a
	// fully-merged job takes the plain output name (the len==1 check just
	// below) exactly like a never-split job. Runs under the Muxing status
	// both callers (muxAndFinalize, muxFromStaging) write before they
	// announce the mux, rather than the stale pre-finalize status, since a
	// multi-run concat can take a while.
	//
	// YouTube-only gate. Twitch gap-split parts are NOT eligible, for three
	// reasons: (1) when chat is off, Twitch's gap-split parts are
	// deliberately gapless-part semantics -- each part is a distinct
	// continuous span with a real gap between them, and collapsing them
	// back into one file destroys that meaning; (2) when every part's chat
	// happens to be empty, mergeChatFiles has nothing to schema-mismatch
	// on, so the merge "succeeds" and deletes the per-part
	// twitch.TwitchChatData files, replacing them with a YouTube-shaped
	// chat.ChatData husk that doesn't match Twitch's chat schema; (3) when
	// chat IS present and non-empty, the run still pays the full video
	// concat-copy (I/O, disk, time) before mergeChatFiles's schema
	// mismatch (TwitchChatData.message is a string, chat.ChatData.message
	// is []MessagePart) aborts the run -- a throwaway concat on every
	// chat-on Twitch multi-part finalize. Gating here at the call site
	// avoids all three: Twitch simply never attempts a Tier 4 merge.
	if jobCtx.Job.Platform == "youtube" {
		segments = o.mergeSameFormatParts(ctx, jobCtx, segments)
	}

	filenameBase := jobCtx.Filename
	outputDir := filepath.Join(jobCtx.OutputDir, filepath.Dir(filenameBase))
	filenameBase = filepath.Base(filenameBase)
	relBase := jobCtx.Filename
	// Parts that stay parts sit where muxSegment pinned them — the first
	// part's directory and base — so the job's own assets and columns follow
	// them there. Resolved from the fresh template instead, a mid-job channel
	// rename put the chat, thumbnail and description in a different folder
	// from the parts, and chat_filename named a file that was never written.
	// A single part keeps the fresh template: renameSinglePartToPlain moves
	// it there on purpose.
	if len(segments) > 1 {
		if dir, base, rel, ok := pinnedPartLocation(jobCtx.OutputDir, segments[0]); ok {
			outputDir, filenameBase, relBase = dir, base, rel
		}
	}
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		// The final part's readout may still be on the row, which is
		// about to read Error.
		o.dropMuxReadoutLine(jobCtx.Job.ID)
		return fmt.Errorf("create output dir: %w", err)
	}

	// The multi-segment half of the aside recovery (see muxStagedAsides).
	// muxAndFinalize returns into this function before its own call, so a job
	// muxes its asides exactly once whichever shape it finalizes in.
	o.muxStagedAsides(ctx, jobCtx, outputDir, filenameBase)

	// One of this finalize's own FFmpeg runs failed (a recovered part's mux,
	// the merge's probe or concat, a set-aside recording's copy) and Moombox is
	// shutting down: the failure is read as the shutdown's, as MuxJob reads
	// a failed single-file mux (owner rulings R3-8 and RV-1). Something that
	// signals the whole process tree kills FFmpeg while this context is
	// still live, each of those runs swallows its failure, and the job was
	// then written Finished without the part, or with its parts unmerged and
	// staging reclaimed. Returned before the finishing mark, so no status is
	// written: the row stays Muxing with its staging and the next start's
	// re-mux runs the work again. A finalize whose work all succeeded inside
	// the stop's wait finishes as before.
	if jobCtx.FinalizeMuxFailed && o.stopping() {
		return errFinalizeCutShortByShutdown
	}

	// The parts are muxed (and merged): from here the job ends Finished, and
	// a Cancel is answered "already finishing" (owner ruling R-C1), as in
	// muxAndFinalize. This shape's mux work — the merge, the set-aside
	// recovery — swallows its failures, so what says a Cancel stopped it is
	// the context it ran on, read as it returns: alive, the work completed,
	// and a Cancel acknowledged since is re-claimed by the mark (owner ruling
	// R-H2); cancelled, it may have been cut short, and the Cancel stands,
	// the parts on their rows.
	muxed := ctx.Err() == nil
	release, reclaimed, ok := o.finishing(jobCtx.Job.ID, muxed)
	if reclaimed {
		ctx = o.muxRoot() // as muxAndFinalize's tail
		jobCtx.FinishReclaimed = true
	}
	if !ok {
		parts := make([]string, 0, len(segments))
		for _, s := range segments {
			parts = append(parts, s.FilePath)
		}
		o.logger.Warn("the job was cancelled, or its row moved on, as its parts were muxed; the row is left as it is, the parts are left on their rows",
			"jobID", jobCtx.Job.ID, "parts", parts)
		return ErrCancelled
	}
	defer release()

	// A job that ends with exactly one part (e.g. an outage muxed part 1 and
	// the stream never came back) shouldn't keep a " - part1" suffix — single
	// outputs use the plain template name, exactly like jobs that never split.
	// A file this job did not write at that name is set aside first
	// (setForeignFileAside); when it cannot be, the part keeps its suffixed
	// name, as it does when the rename itself fails. The part's chat takes
	// the plain chat's name in the same move, so a chat there is asked about
	// too: with an archive it went aside as its sidecar, without one (a reset
	// moved the archive and the chat could not follow, the operator deleted
	// the video and kept the chat) nothing else looks at it. Each name is
	// asked about only while the part's own file is still at its part name:
	// with that gone there is nothing to rename onto it, and the file at the
	// plain name is the part itself, moved by a run that died before its row
	// write (renameSinglePartToPlain adopts it).
	if len(segments) == 1 {
		plain := filepath.Join(outputDir, filenameBase)
		var err error
		if fileExists(segments[0].FilePath) {
			err = o.setForeignFileAside(jobCtx.Job.ID, plain+".mp4", archiveSidecarExts)
		}
		if err == nil && fileExists(segments[0].ChatFile) {
			err = o.setForeignFileAside(jobCtx.Job.ID, plain+".chat.json", []string{ChatRawSidecarSuffix})
		}
		if err != nil {
			o.logger.Warn("the job's only part keeps its part name", "err", err, "jobID", jobCtx.Job.ID)
		} else {
			segments[0] = o.renameSinglePartToPlain(segments[0], outputDir, filenameBase)
		}
	}

	// Calculate total file size and duration from segments
	var totalSize int64
	var totalDuration float64
	for _, seg := range segments {
		if seg.FileSize != nil {
			totalSize += *seg.FileSize
		}
		totalDuration += seg.DurationSeconds
	}

	// Use first segment's resolution for the job metadata
	updates := map[string]any{
		"status":   database.StatusFinished,
		"filename": relBase,
		"progress": "",
		"percent":  100.0,
		"speed":    "",
		"eta":      "",
	}

	if totalSize > 0 {
		updates["file_size"] = totalSize
	}
	if totalDuration > 0 {
		updates["length_seconds"] = int(totalDuration)
	}

	// Use the first segment's quality for job-level metadata
	if len(segments) > 0 {
		if segments[0].VideoWidth != nil {
			updates["video_width"] = *segments[0].VideoWidth
		}
		if segments[0].VideoHeight != nil {
			updates["video_height"] = *segments[0].VideoHeight
		}
		if segments[0].VideoFps != nil {
			updates["video_fps"] = *segments[0].VideoFps
		}
		// Set output_file to the first segment (for backward compat with video route)
		updates["output_file"] = segments[0].FilePath
	}

	// Per-part chat: when parts carry their own chat files, the staging
	// chat.json belongs to part 1 (already enriched + copied at its mux) —
	// the legacy whole-job copy in copyAssets would duplicate it under the
	// plain name. The job-level chat fields follow the FIRST part only; the
	// dashboard player stitches every part and fetches each part's chat
	// through its segment row, merging them onto the global timeline.
	anyPartChat := false
	for _, seg := range segments {
		if seg.ChatFile != "" {
			anyPartChat = true
			break
		}
	}
	// A gap-fill's recovered part is never the job's chat (as it is never
	// its output_file in the gap-fill commit): the job chat follows the
	// first recorded part, which after a late-start fill is not segments[0].
	chatPart := firstRecordedPart(segments)
	if anyPartChat && chatPart.ChatFile != "" {
		updates["chat_file"] = chatPart.ChatFile
		updates["chat_filename"] = filepath.Join(filepath.Dir(relBase), filepath.Base(chatPart.ChatFile))
		updates["chat_status"] = chatFileStatus(jobCtx)
	}

	// Where in the broadcast part 1 — the split archive's timeline, which
	// the chapter import lays the parts end to end on — began (owner
	// decision CK-3), by the single-file finalize's rules; NULL when it is
	// not known, as there.
	if jobCtx.Job.Platform == "youtube" && !jobCtx.Job.IsVod {
		if join, ok := o.splitJoinOffsetSeconds(ctx, jobCtx, segments, result); ok {
			updates["join_offset_seconds"] = join
		} else {
			updates["join_offset_seconds"] = nil
		}
	}
	// Part 1's time-zero wall clock, by the single-file finalize's rules: the
	// split archive's chat runs on one timeline from part 1 (owner ruling
	// RV-19).
	if jobCtx.Job.Platform == "youtube" {
		updates["media_start_time"] = nil
		if anchorsMediaStart(jobCtx.Job, result) {
			if start, ok := splitMediaStartTime(jobCtx, segments); ok {
				updates["media_start_time"] = start
			}
		}
	}
	// The missing-audio guard, part by part: a split archive any of whose
	// parts has no audio stream although the stream advertised sound for it
	// does not finish silently either.
	updates["missing_audio"] = o.splitArchiveMissesAdvertisedAudio(ctx, jobCtx, segments)

	// Copy assets
	o.copyAssets(ctx, jobCtx, outputDir, filenameBase, relBase, updates, anyPartChat)
	// The chapter list a single file embeds, beside the parts instead (owner
	// decision FE-15): they are already muxed, and are never muxed again.
	o.writeSplitArchiveChapters(ctx, jobCtx, segments)

	o.keepIncompleteTailProgress(jobCtx.Job.ID, updates)

	// Ahead of the Finished write for the same reason the single-part path
	// logs its completion line early: the write untracks this job's per-job
	// log routing synchronously (CORE-12), so anything logged after it is in
	// the global log only.
	o.logger.Info("multi-segment download complete",
		"jobID", jobCtx.Job.ID, "segments", len(segments))

	// As the single-file finalize: a write that did not land ends it here,
	// ahead of the notification, and the caller keeps staging.
	finishedJob, err := o.writeFinished(ctx, jobCtx.Job.ID, updates, splitArchiveName(segments, filepath.Join(outputDir, filenameBase)))
	if err != nil {
		return err
	}

	// Send notification
	if o.notifier != nil {
		parts := make([]notifications.Part, 0, len(segments))
		for _, seg := range segments {
			p := notifications.Part{
				File:     seg.Filename,
				Quality:  seg.Quality,
				Duration: time.Duration(seg.DurationSeconds * float64(time.Second)),
			}
			if seg.FileSize != nil {
				p.Size = *seg.FileSize
			}
			if seg.VideoWidth != nil {
				p.Width = *seg.VideoWidth
			}
			if seg.VideoHeight != nil {
				p.Height = *seg.VideoHeight
			}
			if seg.VideoFps != nil {
				p.Fps = *seg.VideoFps
			}
			parts = append(parts, p)
		}
		o.sendDownloadFinished(jobCtx, finishedJob, parts)
	}

	return nil
}

// renameSinglePartToPlain drops the " - part1" suffix from a job's only part
// — the file, its chat sibling, and the segment row all move to the plain
// template name so a one-part outcome looks identical to a job that never
// split. Best-effort: on any rename failure the part keeps its suffixed name
// and the row is returned unchanged.
//
// outputDir/filenameBase are the FRESH template-resolved values, so on a
// mid-job retitle/rechannel this can move the single part into a different
// directory than where muxSegment originally wrote it (under the first part's
// pinned name). That relocation is intentional: it places the one-part output
// exactly where a never-split job's single output lands (muxAndFinalize uses
// the same fresh template dir), keeping the two outcomes indistinguishable.
func (o *DownloadOrchestrator) renameSinglePartToPlain(seg database.Segment, outputDir, filenameBase string) database.Segment {
	plainVideo := filepath.Join(outputDir, filenameBase+".mp4")
	if seg.FilePath == "" || seg.FilePath == plainVideo {
		return seg
	}
	if err := utils.ReplaceFile(seg.FilePath, plainVideo); err != nil {
		// Recovery re-entry: a crash between a prior run's successful rename
		// and its DB commit leaves the file already at plainVideo while the row
		// still points at the suffixed name. Here the rename fails (source gone)
		// but the destination exists and holds the real media — treat that as
		// success and fall through to repair the row, so output_file doesn't
		// resolve to the missing suffixed path (which the orphan scanner would
		// then offer for deletion). Any other failure keeps the suffixed name.
		if _, dstErr := os.Stat(plainVideo); os.IsNotExist(dstErr) {
			o.logger.Warn("failed to rename single part to plain name", "err", err, "from", seg.FilePath)
			return seg
		}
		o.logger.Info("single-part rename source already relocated; repairing segment row to plain name",
			"plain", plainVideo, "jobID", seg.JobID)
	}
	renamed := seg
	renamed.FilePath = plainVideo
	renamed.Filename = filenameBase + ".mp4"

	if seg.ChatFile != "" {
		plainChat := filepath.Join(outputDir, filenameBase+".chat.json")
		if err := utils.ReplaceFile(seg.ChatFile, plainChat); err != nil {
			// Same recovery re-entry as the video above: if the chat is already
			// at the plain path (a prior run renamed it pre-crash), adopt it.
			if _, dstErr := os.Stat(plainChat); dstErr == nil {
				renamed.ChatFile = plainChat
			} else {
				o.logger.Warn("failed to rename single part chat to plain name", "err", err, "from", seg.ChatFile)
			}
		} else {
			renamed.ChatFile = plainChat
		}
	}

	if err := o.db.UpdateSegmentFile(renamed.ID, renamed.Filename, renamed.FilePath, renamed.ChatFile); err != nil {
		o.logger.Warn("failed to update renamed segment row", "err", err, "segmentID", renamed.ID)
	}
	o.logger.Info("single-part job renamed to plain output name",
		"jobID", seg.JobID, "file", renamed.Filename)
	return renamed
}

// copyAssets copies chat, description, and thumbnail files to the output directory.
// Updates the provided map with file paths for DB storage. skipChat suppresses
// the whole-job chat copy for jobs whose parts carry per-part chat files (the
// staging chat.json is the last part's chat, already handled at part-mux time).
func (o *DownloadOrchestrator) copyAssets(ctx context.Context, jobCtx *JobContext, outputDir, filenameBase, relBase string, updates map[string]any, skipChat bool) {
	// Copy chat file to output directory
	chatSrc := filepath.Join(jobCtx.StagingDir, "chat.json")
	if _, err := os.Stat(chatSrc); err == nil && !skipChat {
		chatBaseName := filenameBase + ".chat.json"
		chatDst := filepath.Join(outputDir, chatBaseName)
		// Not over a chat this job did not write (foreignFileAt): the one a
		// Reinitialize could not set aside. It is set aside under the
		// archive's set-aside name, with its raw sidecar; when it cannot be
		// renamed the copy is refused like a failed one, so the capture is
		// kept in staging.
		foreign := o.setForeignFileAside(jobCtx.Job.ID, chatDst, []string{ChatRawSidecarSuffix})
		// A chat still at the name is the job's own, and the raw sidecar
		// beside it is that chat's: both are replaced.
		ownChat := foreign == nil && fileExists(chatDst)
		err := foreign
		if err == nil {
			err = copyFile(chatSrc, chatDst)
		}
		if err != nil {
			// The archive has no chat, and the capture in staging is the
			// only copy: "incomplete" is what keeps it. With no chat_status
			// written the row read as it was, the staging cleanup saw no
			// reason to keep anything, and hours of chat went with one Warn
			// (a full output volume right after a multi-GB mux, an AV lock
			// outlasting the copy's retries). cleanupStagingAfterMux now
			// prunes staging down to the capture instead of deleting it.
			updates["chat_status"] = database.ChatIncomplete
			o.logger.Error("could not copy the chat capture beside the archive; it is kept in staging",
				"err", err, "chat", chatSrc, "jobID", jobCtx.Job.ID)
		} else {
			updates["chat_file"] = chatDst
			updates["chat_filename"] = relBase + ".chat.json"
			updates["chat_status"] = chatFileStatus(jobCtx)
		}
		// The chat's raw sidecar (owner decision D16): every action of the
		// capture that is not a message, verbatim. Beside the archive as
		// <name>.chat.raw.jsonl. The chat file stands without it, but it is
		// the only record of the banners, polls and markers (and of every
		// action past the message cap), and the staged one is the only copy:
		// a failed copy keeps the capture exactly as a failed chat.json copy
		// does above, logged at Error (owner decision PR-M6). It used to be a
		// Warn, and the staging cleanup then deleted the only copy.
		rawSrc := filepath.Join(jobCtx.StagingDir, "chat.raw.jsonl")
		// Not over a raw sidecar this job did not write either, one with no
		// chat of the job's beside it (a reset moved the chat and the raw
		// could not follow): it is set aside first, and when it cannot be the
		// copy is refused like a failed one.
		if _, err := os.Stat(rawSrc); err == nil && foreign == nil {
			rawDst := filepath.Join(outputDir, filenameBase+ChatRawSidecarSuffix)
			var err error
			if !ownChat {
				err = o.setForeignFileAside(jobCtx.Job.ID, rawDst, nil)
			}
			if err == nil {
				err = copyFile(rawSrc, rawDst)
			}
			if err != nil {
				updates["chat_status"] = database.ChatIncomplete
				o.logger.Error("could not copy the chat's raw sidecar beside the archive; the chat capture is kept in staging",
					"err", err, "raw", rawSrc, "jobID", jobCtx.Job.ID)
			}
		}
	}

	// Save video description as .description (matching TypeScript assetDownloader).
	// Atomic write via tmp+rename: a crash mid-write would otherwise leave a
	// truncated .description file with the DB row pointing at it.
	if jobCtx.Job.Description != "" {
		descPath := filepath.Join(outputDir, filenameBase+DescriptionSidecarSuffix)
		if err := writeDescriptionAtomic(descPath, jobCtx.Job.Description); err != nil {
			o.logger.Warn("failed to save description", "err", err)
		} else {
			updates["description_file"] = descPath
		}
	}

	// Download thumbnail — check staging first (Twitch pre-downloads while
	// live, as "thumbnail.*"; a YouTube capture's early copy has its own name,
	// startThumbnailFile, and is only the fallback further down).
	thumbnailSaved := false
	for _, ext := range ThumbnailExts {
		stagingThumb := filepath.Join(jobCtx.StagingDir, "thumbnail"+ext)
		if _, err := os.Stat(stagingThumb); err == nil {
			thumbDst := filepath.Join(outputDir, filenameBase+ext)
			if err := copyFile(stagingThumb, thumbDst); err == nil {
				thumbnailSaved = true
				updates["thumbnail_file"] = thumbDst
			}
			break
		}
	}
	if !thumbnailSaved && jobCtx.Job.VideoID != "" {
		// The YouTube sizes, best framing first (ytThumbnailQualities).
		thumbDst := filepath.Join(outputDir, filenameBase+".jpg")
		if fetchYouTubeThumbnail(ctx, jobCtx.Job.VideoID, thumbDst, o.logger) {
			thumbnailSaved = true
			updates["thumbnail_file"] = thumbDst
		}
	}
	// Fallback: the row's explicit thumbnail URL.
	if !thumbnailSaved && jobCtx.Job.ThumbnailURL != "" {
		thumbnailSaved = o.fetchThumbnailURL(ctx, jobCtx, jobCtx.Job.ThumbnailURL, outputDir, filenameBase, updates)
	}
	// Then the copy a YouTube capture staged as it started (owner ruling
	// R2-X2): the fresh thumbnail wins, and the staged one is used only when
	// every fetch above failed — the video is gone, or the connection is.
	if staged := filepath.Join(jobCtx.StagingDir, startThumbnailFile); !thumbnailSaved && fileExists(staged) {
		thumbDst := filepath.Join(outputDir, filenameBase+".jpg")
		if err := copyFile(staged, thumbDst); err != nil {
			o.logger.Warn("could not copy the thumbnail staged at capture start beside the archive",
				"err", err, "jobID", jobCtx.Job.ID)
		} else {
			thumbnailSaved = true
			updates["thumbnail_file"] = thumbDst
			o.logger.Info("the thumbnail could not be fetched at finalize; the archive keeps the one staged as the capture started",
				"jobID", jobCtx.Job.ID)
		}
	}
	// Last, the channel avatar, for a row that has no thumbnail URL at all.
	if !thumbnailSaved && jobCtx.Job.ThumbnailURL == "" && jobCtx.Job.ChannelAvatarURL != "" {
		o.fetchThumbnailURL(ctx, jobCtx, jobCtx.Job.ChannelAvatarURL, outputDir, filenameBase, updates)
	}
}

// fetchThumbnailURL saves thumbURL beside the archive as the job's thumbnail
// and records it in updates; it reports whether it was saved. copyAssets'
// fallback for the row's own thumbnail URL and for the channel avatar.
func (o *DownloadOrchestrator) fetchThumbnailURL(ctx context.Context, jobCtx *JobContext, thumbURL, outputDir, filenameBase string, updates map[string]any) bool {
	ext := ".jpg"
	if strings.Contains(thumbURL, ".webp") {
		ext = ".webp"
	}
	thumbDst := filepath.Join(outputDir, filenameBase+ext)
	var fetch error
	if jobCtx.Job.Platform == "twitch" && thumbURL == jobCtx.Job.ThumbnailURL {
		// The original size first, the sized URL as the fallback (G45).
		fetch = downloadTwitchThumbnail(ctx, thumbURL, thumbDst, o.logger)
	} else {
		fetch = DownloadFileMinSize(ctx, thumbURL, thumbDst, 1000, o.logger)
	}
	if fetch != nil {
		return false
	}
	updates["thumbnail_file"] = thumbDst
	return true
}

// sendDownloadFinished is the ONE "Download Finished" send. Both finalize
// paths reach it: the single-part path with one Part, the multi-segment path
// with one per part. Before this there were two builders for the same moment
// with different field sets, and the split job's embed silently dropped the
// format selection, the trimmed range and the description for no recorded
// reason (audit C1).
//
// It is called BEFORE cleanupStagingAfterMux runs (processJob), which is what
// makes the set-aside count answerable at all.
func (o *DownloadOrchestrator) sendDownloadFinished(jobCtx *JobContext, finishedJob *database.Job, parts []notifications.Part) {
	if o.notifier == nil {
		return
	}
	if finishedJob == nil {
		finishedJob = jobCtx.Job
	}
	o.notifier.Send(notifications.DownloadFinished(o.finishedFacts(jobCtx, finishedJob), parts))
}

// finishedFacts describes a finished job to the embed builder, including the
// three outcome truths the embed never carried:
//
//   - incomplete_tail: the recording is knowingly short and Resume appends the
//     rest. finalizeIncompleteTail writes the flag and logs it; the embed said
//     "Successfully archived" in green (audit A5).
//   - chat_status == incomplete: the capture STOPPED, which is not the same as
//     running out of chat. Read off the row rather than off the message count,
//     which is the ranking chatStatusForOutcome exists to reject.
//   - set-aside recordings still in staging: Arc A built the Recover verb and
//     nothing ever said there was something to recover (audit A6).
//
// The row is the fresh one UpdateJobFields returned, so all three are current.
func (o *DownloadOrchestrator) finishedFacts(jobCtx *JobContext, j *database.Job) notifications.JobFacts {
	f := NotifyFacts(j)
	if j.DownloadStartedAt != "" {
		if startedAt, err := time.Parse(time.RFC3339, j.DownloadStartedAt); err == nil {
			f.TotalTime = time.Since(startedAt)
		}
	}
	if j.LastVideoSeq != nil {
		f.SegmentCounter = fmt.Sprintf("V: %d", *j.LastVideoSeq)
		if j.LastAudioSeq != nil {
			f.SegmentCounter += fmt.Sprintf(" A: %d", *j.LastAudioSeq)
		}
	}
	f.ChatMessages = j.TotalChatMessages
	f.FormatSelection = formatSelectionLabel(j)
	f.TrimmedRange = trimmedRangeLabel(j)
	f.Description = j.Description
	f.IncompleteTail = j.IncompleteTail
	f.ChatIncomplete = j.ChatStatus == database.ChatIncomplete
	if jobCtx != nil && jobCtx.StagingDir != "" {
		f.AsideCount = len(asideReport(jobCtx.StagingDir).Groups)
		f.MuxGaps, f.MuxGapDropped = muxGapSummary(jobCtx.StagingDir, jobArchiveOutputs(o.db, j))
	}
	return f
}

// formatSelectionLabel renders the itags the operator chose, or "" when they
// took the defaults. -1 is the sentinel for "none of this stream".
func formatSelectionLabel(j *database.Job) string {
	if j.SelectedVideoItag == nil && j.SelectedAudioItag == nil {
		return ""
	}
	var out string
	if j.SelectedVideoItag != nil {
		out = fmt.Sprintf("Video: itag %d", *j.SelectedVideoItag)
		if *j.SelectedVideoItag == -1 {
			out = "Video: None"
		}
	}
	if j.SelectedAudioItag != nil {
		if out != "" {
			out += ", "
		}
		if *j.SelectedAudioItag == -1 {
			out += "Audio: None"
		} else {
			out += fmt.Sprintf("Audio: itag %d", *j.SelectedAudioItag)
		}
	}
	return out
}

// trimmedRangeLabel renders the post-download trim bounds, or "" when the job
// had none. An absent start is 0:00 and an absent end is the end of the file.
func trimmedRangeLabel(j *database.Job) string {
	if j.StartTime == nil && j.EndTime == nil {
		return ""
	}
	startStr, endStr := "0:00", "end"
	if j.StartTime != nil {
		startStr = FormatSecondsToTimestamp(*j.StartTime)
	}
	if j.EndTime != nil {
		endStr = FormatSecondsToTimestamp(*j.EndTime)
	}
	return fmt.Sprintf("%s - %s", startStr, endStr)
}

// sendFinishedNotification is the single-part finalize path's call into the
// shared finished send. It exists as its own function only because its caller
// (:870) holds the probe result and the FileInfo, which nothing else does.
func (o *DownloadOrchestrator) sendFinishedNotification(jobCtx *JobContext, finishedJob *database.Job, outputFile string, probeData *ffprobeData, info os.FileInfo) {
	if finishedJob == nil {
		finishedJob = jobCtx.Job
	}
	p := notifications.Part{File: filepath.Base(outputFile)}
	if probeData != nil {
		p.Width, p.Height, p.Fps = probeData.Width, probeData.Height, probeData.Fps
	}
	if info != nil {
		p.Size = info.Size()
	}
	if finishedJob.LengthSeconds != nil && *finishedJob.LengthSeconds > 0 {
		p.Duration = time.Duration(*finishedJob.LengthSeconds) * time.Second
	}
	o.sendDownloadFinished(jobCtx, finishedJob, []notifications.Part{p})
}

// muxSegment muxes a single part and persists it to the database. Called at
// part boundaries (quality split, gap split) to finalize the current capture
// before starting a new one, and by recovery for parts that never muxed.
//
// unixStart == 0 is a sentinel meaning "the caller can't know the part's
// true start": a restart resumed into staged data that pre-dates the session,
// so the session-local segmentStartTime would mis-stamp hours of pre-restart
// footage as starting at daemon restart. The start is then derived from the
// muxed output's probed duration (unixEnd - duration, clamped to the job's
// download start) — the same approximation segment recovery uses.
func (o *DownloadOrchestrator) muxSegment(
	ctx context.Context,
	jobCtx *JobContext,
	segIdx int,
	unixStart, unixEnd int64,
	quality QualityInfo,
	result *DownloadResult,
) (*database.Segment, error) {
	return o.muxSegmentWith(ctx, jobCtx, segIdx, unixStart, unixEnd, quality, result, nil)
}

// muxFinalPart is muxSegment for the last part of a split recording, muxed
// once the capture is over and the row reads Muxing: the row's progress line
// follows this copy (muxReadout, owner ruling R-D1 of 2026-11-10), as it
// follows a single-file archive's. The parts muxed in the background while
// the capture runs get no readout; the row is Downloading then and its line
// is the download's.
func (o *DownloadOrchestrator) muxFinalPart(
	ctx context.Context,
	jobCtx *JobContext,
	segIdx int,
	unixStart, unixEnd int64,
	quality QualityInfo,
	result *DownloadResult,
) (*database.Segment, error) {
	return o.muxSegmentWith(ctx, jobCtx, segIdx, unixStart, unixEnd, quality, result, o.newMuxReadout(jobCtx))
}

// muxSegmentWith is muxSegment with the readout its copy reports to, nil for
// none.
func (o *DownloadOrchestrator) muxSegmentWith(
	ctx context.Context,
	jobCtx *JobContext,
	segIdx int,
	unixStart, unixEnd int64,
	quality QualityInfo,
	result *DownloadResult,
	readout *muxReadout,
) (*database.Segment, error) {
	// Part files carry the job's resolved name plus a 1-based part number —
	// "{name} - partN.mp4" — so they group and sort beside the job's other
	// assets. segIdx is stable across restarts and recovery (derived from
	// staging dir indices), which makes the name idempotent; short-skipped
	// segments can leave cosmetic holes in the numbering.
	filenameBase, _ := o.resolveFreshFilename(jobCtx)
	outputDir := filepath.Join(jobCtx.OutputDir, filepath.Dir(filenameBase))
	// Pin the base — and the directory — to the first recorded part: the
	// template resolves against live metadata, and a mid-job retitle or
	// channel rename (a restart re-processes stream info) would otherwise
	// scatter one recording's parts across different names or folders. The
	// directory comes from the first part's actual location rather than
	// re-resolving the template, so all parts of one recording stay
	// siblings. (finalizeMultiSegmentJob's single-part rename still
	// relocates a one-part outcome to the fresh template dir — see the
	// relocation note on renameSinglePartToPlain.)
	if segs, err := o.db.GetSegments(jobCtx.Job.ID); err == nil && len(segs) > 0 {
		if m := partBaseRe.FindStringSubmatch(segs[0].Filename); m != nil {
			filenameBase = filepath.Join(filepath.Dir(filenameBase), m[1])
			if segs[0].FilePath != "" {
				outputDir = filepath.Dir(segs[0].FilePath)
			}
		}
	}
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return nil, fmt.Errorf("create segment output dir: %w", err)
	}
	partBase := fmt.Sprintf("%s - part%d", filepath.Base(filenameBase), segIdx+1)
	segFilename := partBase + ".mp4"
	// The part is on no row until AddSegment below (see outputClaims).
	defer claimOutputStem(jobCtx.Job.ID, filepath.Join(outputDir, partBase))()

	outputPath := filepath.Join(outputDir, segFilename)

	videoPath := result.VideoPath
	audioPath := result.AudioPath

	// Verify files exist
	if videoPath != "" {
		if _, err := os.Stat(videoPath); err != nil {
			videoPath = ""
		}
	}
	if audioPath != "" {
		if _, err := os.Stat(audioPath); err != nil {
			audioPath = ""
		}
	}

	if videoPath == "" && audioPath == "" {
		return nil, fmt.Errorf("no media files to mux for segment %d", segIdx)
	}

	// The part's chat is checked before the mux, not after it: a chat file
	// that cannot be read fails the part (see the copy below), and finding
	// that out once ffmpeg had run threw the whole part's mux away — again on
	// the finalize's retry while the file stayed locked. A directory in the
	// file's place is no chat at all, as muxUnrecordedSegments' fileExists
	// reads it; the part used to fail here and then be recorded without chat
	// by that retry anyway, one wasted mux later.
	chatPath := result.ChatPath
	if chatPath != "" {
		if !fileExists(chatPath) {
			chatPath = ""
		} else if f, err := os.Open(chatPath); err != nil {
			return nil, fmt.Errorf("read part %d's chat: %w", segIdx, err)
		} else {
			f.Close()
		}
	}

	// MuxCopy (no re-encoding), probed for the segment's metadata.
	//
	// ENGINE-9, part edition: a part whose copy stopped early must not be
	// persisted as a finished segment. Returning the error before AddSegment
	// leaves the index unrecorded, which is what keeps its staging dir alive
	// (hasUnmuxedPartsForJob) for a re-mux — and the short copy never takes
	// the part's name (verifiedCopy checks it under FFmpeg's temporary one),
	// so the re-mux writes the real part at that name rather than beside an
	// unreferenced truncated twin of it.
	//
	// A damaged part is repaired and recorded like the archive (copyStaged);
	// its seg_N dir keeps the record that shields it, which the part merge
	// and the staging cleanup both read.
	verdict, err := o.copyStaged(ctx, jobCtx.Job.ID, videoPath, audioPath, outputPath, "", readout.callback())
	if err != nil {
		readout.restore()
		return nil, fmt.Errorf("mux segment %d: %w", segIdx, err)
	}
	probeData := verdict.probe

	// Resolve the unixStart sentinel (see the doc comment): derive the start
	// from the probed duration, clamped so it never precedes the job's
	// download start — mirroring muxUnrecordedSegments' recovery heuristic.
	if unixStart == 0 {
		unixStart = unixEnd
		if probeData != nil && probeData.DurationSec > 0 {
			unixStart = unixEnd - int64(probeData.DurationSec)
		}
		if ds := jobCtx.Job.DownloadStartedAt; ds != "" {
			if t, perr := time.Parse(time.RFC3339, ds); perr == nil && unixStart < t.Unix() {
				unixStart = t.Unix()
			}
		}
	}

	// Get file info
	info, _ := os.Stat(outputPath)

	// Build segment record
	seg := &database.Segment{
		JobID:        jobCtx.Job.ID,
		SegmentIndex: segIdx,
		UnixStart:    unixStart,
		UnixEnd:      unixEnd,
		Quality:      quality.Label,
		Filename:     segFilename,
		FilePath:     outputPath,
	}

	if info != nil {
		size := info.Size()
		seg.FileSize = &size
	}
	if probeData != nil {
		if probeData.Width > 0 {
			seg.VideoWidth = &probeData.Width
		}
		if probeData.Height > 0 {
			seg.VideoHeight = &probeData.Height
		}
		if probeData.Fps > 0 {
			seg.VideoFps = &probeData.Fps
		}
		seg.DurationSeconds = probeData.DurationSec
	}

	// Per-part chat (Twitch): the rolled chat file for this capture span is
	// copied beside the part video and recorded on the segment row.
	if chatPath != "" {
		if _, statErr := os.Stat(chatPath); statErr == nil {
			chatDst := filepath.Join(outputDir, partBase+".chat.json")
			if copyErr := copyFile(chatPath, chatDst); copyErr != nil {
				// Fail the part rather than record it without its chat: a
				// recorded part's seg_N dir is swept with the rest of staging,
				// and it held the only copy of this span's chat. Unrecorded,
				// the part stays unmuxed — shielded, and re-muxed (chat
				// included) by the finalize's muxUnrecordedSegments or the
				// Mux action — and the part file goes with it, as a short
				// part's does, so the retry writes it fresh.
				o.discardRejectedMuxOutput(jobCtx.Job.ID, outputPath)
				return nil, fmt.Errorf("copy part %d's chat: %w", segIdx, copyErr)
			}
			seg.ChatFile = chatDst
		}
	}

	// Persist to database
	if err := o.db.AddSegment(seg); err != nil {
		o.logger.Error("failed to persist segment", "err", err, "segment", segIdx)
		return seg, fmt.Errorf("persist segment: %w", err)
	}

	return seg, nil
}

// muxFromStaging discovers segment files in the staging directory and runs
// the full mux pipeline. Used for the "Mux" action on cancelled/errored jobs
// where no DownloadResult exists from the download pipeline.
func (o *DownloadOrchestrator) muxFromStaging(ctx context.Context, jobCtx *JobContext) error {
	stagingDir := jobCtx.StagingDir

	// The Muxing write muxAndFinalize makes, made here first for the
	// recovery below, which muxes before either arm is reached: on a row
	// with no outcome only, as muxAndFinalize's, and a refusal muxes
	// nothing. Below the recovery, a refused finalize of split staging still
	// muxed and recorded every unrecorded part. It also covers the direct
	// arm for a post-split job with no root media, which reaches
	// finalizeMultiSegmentJob without passing through muxAndFinalize.
	if writeUnlessOutcome(o.db, jobCtx.Job.ID, map[string]any{
		"status": database.StatusMuxing,
	}) {
		return ErrCancelled
	}

	// Recover quality-split segment dirs (seg_N) that were never muxed —
	// e.g. the job errored or was cancelled after a split. Without this,
	// muxAndFinalize would see the existing DB segments and finalize while
	// silently dropping the newest segment's data.
	o.muxUnrecordedSegments(ctx, jobCtx)

	// Discover segment files in priority order (DASH > HLS > VOD)
	result := discoverStagingMedia(stagingDir)
	if result == nil {
		// No root media. A post-split job keeps its newest data in seg_N —
		// if the recovery above (or earlier background muxes) produced DB
		// segments, finalize from those.
		if segments, err := o.db.GetSegments(jobCtx.Job.ID); err == nil && len(segments) > 0 {
			// The off-queue mux verb on a post-split job: it reaches
			// finalizeMultiSegmentJob without passing through muxAndFinalize,
			// so it needs its own announcement, after the Muxing write
			// above. A manual mux is a mux.
			o.sendMuxingStarting(jobCtx)
			return o.finalizeMultiSegmentJob(ctx, jobCtx, segments, nil)
		}
		return fmt.Errorf("no segment files found in staging directory")
	}

	return o.muxAndFinalize(ctx, jobCtx, result)
}

// discoverStagingMedia returns a DownloadResult pointing at the recognized
// media files inside dir (DASH > HLS > VOD priority), or nil when dir holds
// no media.
func discoverStagingMedia(dir string) *DownloadResult {
	result := &DownloadResult{}

	// DASH segments
	if fileExists(filepath.Join(dir, "video_stream")) {
		result.VideoPath = filepath.Join(dir, "video_stream")
		result.HasVideo = true
	}
	if fileExists(filepath.Join(dir, "audio_stream")) {
		result.AudioPath = filepath.Join(dir, "audio_stream")
		result.HasAudio = true
	}

	// HLS: video.ts, the picked variant, and beside it audio.ts when the
	// master was demuxed (its variants video-only, the sound in a rendition
	// of its own: DownloadHls); audio.ts alone for an audio-only recording
	// of such a master. A muxed master's capture is video.ts alone, with its
	// audio inside.
	if !result.HasVideo && fileExists(filepath.Join(dir, "video.ts")) {
		result.VideoPath = filepath.Join(dir, "video.ts")
		result.HasVideo = true
		result.IsHls = true
	}
	if !result.HasAudio && (result.IsHls || !result.HasVideo) && fileExists(filepath.Join(dir, hlsAudioFile)) {
		result.AudioPath = filepath.Join(dir, hlsAudioFile)
		result.HasAudio = true
		result.IsHls = true
	}

	// VOD
	if !result.HasVideo && fileExists(filepath.Join(dir, "video.mp4")) {
		result.VideoPath = filepath.Join(dir, "video.mp4")
		result.HasVideo = true
	}
	if !result.HasAudio && fileExists(filepath.Join(dir, "audio.m4a")) {
		result.AudioPath = filepath.Join(dir, "audio.m4a")
		result.HasAudio = true
	}

	if !result.HasVideo && !result.HasAudio {
		return nil
	}
	return result
}

// stagedSeg is one seg_N staging dir mapped to its part index.
type stagedSeg struct {
	idx int
	dir string
}

// mergeTombstoneFile marks a superseded part's pre-mux staging dir as
// already consumed by a Tier 4 same-format merge (part_merge.go's merge
// method writes it, BEFORE attempting RemoveAll on that dir, once
// db.ReplaceJobSegments has committed the merged row). A crash before the
// RemoveAll completes, or a locked-dir failure (Windows antivirus/indexer
// holding a handle), then leaves the raw pre-mux media behind — without
// this marker, stagedSegDirs would report that dir as a normal unmuxed
// part, and a later finalize re-entry could resurrect + re-persist +
// re-merge content that's already inside the merged output (duplication),
// or discoverResumeSegment could capture a live resume INTO a dir whose
// content the merge has already superseded. The marker file's own content
// is diagnostic only (a timestamp) — its mere presence is what matters.
//
// The merge is not its only writer: supersedePartsWithVod (vod_supersede.go)
// tombstones every recorded part's dir when a complete from-the-start
// download replaces the parts, for the same reason — the part rows are gone
// once it commits, and an untombstoned dir would read as an unmuxed part.
const mergeTombstoneFile = ".merged-tombstone"

// isMergeTombstoned reports whether dir carries mergeTombstoneFile.
func isMergeTombstoned(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, mergeTombstoneFile))
	return err == nil
}

// stagedSegDirs scans stagingDir for seg_N part dirs and returns them sorted
// by index. This is THE mapping between the staging layout and part indices
// — startup resume (discoverResumeSegment) and finalize recovery
// (muxUnrecordedSegments, hasUnmuxedPartsForJob) all build on it; if they
// ever disagreed, a resumed job could append into a dir that recovery
// attributes to an already-muxed part. The staging ROOT is part index 0
// unless seg_0 exists (a short-skipped root span, or the dir a VOD run
// claimed the root from); that rule is rootIsPartZero's, which the call
// sites ask — never this list, which can leave a seg_0 out.
//
// A tombstoned dir (isMergeTombstoned) is skipped entirely — it never
// appears in the returned slice at all, for any of the three consumers
// (I7 fix): its content has already been folded into a Tier 4 merge and
// the dir is pending (or has already failed) removal, so treating it as
// live staging would resurrect superseded content.
func stagedSegDirs(stagingDir string) []stagedSeg {
	return segDirsOf(stagingDir, false)
}

// rootIsPartZero reports whether a split job's staging ROOT is part index 0:
// it is unless a seg_0 dir exists. Asked of the dir itself, because
// stagedSegDirs skips a tombstoned seg_0 — and supersedePartsWithVod
// tombstones it (part 0 is a recorded part) at exactly the moment the root
// comes to hold the complete from-the-start download that
// claimStagingRootForVod created seg_0 to keep from ever being read as part
// 0. Read through the filtered list, any untombstoned part dir left beside it
// (an empty seg_N a split created before its first segment, or one whose
// media FFmpeg cannot read) made that download an unmuxed part 0 again: the
// staging was kept, the Mux action offered, and each Mux wrote the whole VOD
// as a part that the supersede then moved beside the archive as one more
// full-length sibling. A merge never tombstones seg_0: it folds a run's LATER
// parts into its first.
func rootIsPartZero(stagingDir string) bool {
	info, err := os.Stat(filepath.Join(stagingDir, "seg_0"))
	return err != nil || !info.IsDir()
}

// segDirsOf lists stagingDir's seg_N dirs by index; includeTombstoned also
// returns the ones a merge has tombstoned (for scans that are not about the
// parts' media — see stagedAsideRecordings).
func segDirsOf(stagingDir string, includeTombstoned bool) []stagedSeg {
	entries, err := os.ReadDir(stagingDir)
	if err != nil {
		return nil
	}
	var segDirs []stagedSeg
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "seg_") {
			continue
		}
		n, convErr := strconv.Atoi(strings.TrimPrefix(e.Name(), "seg_"))
		if convErr != nil || n < 0 {
			continue
		}
		dir := filepath.Join(stagingDir, e.Name())
		if !includeTombstoned && isMergeTombstoned(dir) {
			continue
		}
		segDirs = append(segDirs, stagedSeg{idx: n, dir: dir})
	}
	sort.Slice(segDirs, func(i, j int) bool { return segDirs[i].idx < segDirs[j].idx })
	return segDirs
}

// muxUnrecordedSegments muxes any part staging dir whose index has no row in
// the segments table. Times and quality are derived post-hoc: the media
// file's mtime approximates the segment end, and an ffprobe of the raw
// stream supplies dimensions and duration. Best-effort — individual
// failures are logged and skipped so the rest of the recovery proceeds.
//
// It is where a finalize's mux work starts, so it sets
// JobContext.FinalizeMuxFailed to whether THIS pass left a part unmuxed:
// muxFromStaging runs it and then muxAndFinalize runs it again, and a part
// the second pass muxed is no longer a failure.
func (o *DownloadOrchestrator) muxUnrecordedSegments(ctx context.Context, jobCtx *JobContext) {
	jobCtx.FinalizeMuxFailed = false
	segDirs := stagedSegDirs(jobCtx.StagingDir)
	if len(segDirs) == 0 {
		return // no part splits — nothing to recover
	}

	recorded := map[int]bool{}
	segments, err := o.db.GetSegments(jobCtx.Job.ID)
	if err != nil {
		// Can't tell what's already muxed — bail rather than risk duplicate
		// segment rows; muxAndFinalize degrades the same way on this error.
		o.logger.Warn("segment recovery: failed to read segments", "err", err, "jobID", jobCtx.Job.ID)
		return
	}
	for _, s := range segments {
		recorded[s.SegmentIndex] = true
	}

	// Root staging files are segment 0 — unless seg_0 exists, in which case
	// the root data was a short span a quality split set aside (PR-R9; any
	// left here predates that, or its set-aside failed), or
	// the from-the-start download a VOD run claimed the root for.
	if rootIsPartZero(jobCtx.StagingDir) && !recorded[0] && discoverStagingMedia(jobCtx.StagingDir) != nil {
		segDirs = append([]stagedSeg{{idx: 0, dir: jobCtx.StagingDir}}, segDirs...)
	}

	// Per-part chat detection: when ANY seg_N dir carries its own chat.json,
	// the per-part rolling scheme was active for this job, and the root
	// chat.json (if present) is part 0's closed chat rather than a legacy
	// whole-job file. Without any seg-dir chat the root file stays the
	// whole-job chat handled by finalize's copyAssets.
	perPartChat := false
	for _, sd := range segDirs {
		if sd.dir != jobCtx.StagingDir && fileExists(filepath.Join(sd.dir, "chat.json")) {
			perPartChat = true
			break
		}
	}

	for _, sd := range segDirs {
		if recorded[sd.idx] {
			continue
		}
		media := discoverStagingMedia(sd.dir)
		if media == nil {
			continue
		}
		if chatPath := filepath.Join(sd.dir, "chat.json"); perPartChat && fileExists(chatPath) {
			media.ChatPath = chatPath
		}
		mediaPath := media.VideoPath
		if mediaPath == "" {
			mediaPath = media.AudioPath
		}
		unixEnd := time.Now().Unix()
		if info, statErr := os.Stat(mediaPath); statErr == nil {
			unixEnd = info.ModTime().Unix()
		}
		quality := o.probedQuality(ctx, mediaPath)
		// unixStart 0 = muxSegment's derive-from-duration sentinel: it
		// computes end - probed duration (from the MUXED output — at least as
		// accurate as this raw stream's container metadata), clamped so the
		// span never precedes the job's download start.
		if seg, muxErr := o.muxSegment(ctx, jobCtx, sd.idx, 0, unixEnd, quality, media); muxErr != nil {
			jobCtx.FinalizeMuxFailed = true
			o.partMuxFailed("failed to mux recovered segment", "segment", sd.idx, "err", muxErr, "jobID", jobCtx.Job.ID)
		} else if seg != nil {
			o.logger.Info("recovered unmuxed quality segment", "segment", sd.idx, "file", seg.Filename, "jobID", jobCtx.Job.ID)
		}
	}
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// probedQuality is the quality a staged file holds, read with ffprobe:
// "unknown" (zero size) when ffprobe cannot tell, or the file has no video.
// For a part whose quality nothing recorded — a part the finalize recovers,
// and the staged part a restart closes because it holds another rendition
// than the one chosen now (stagedPartQuality).
func (o *DownloadOrchestrator) probedQuality(ctx context.Context, path string) QualityInfo {
	if probe := o.runFFprobe(ctx, path); probe != nil && probe.Height > 0 {
		return QualityInfo{
			Width:  probe.Width,
			Height: probe.Height,
			FPS:    probe.Fps,
			Label:  FormatQualityLabel(probe.Height, probe.Fps),
		}
	}
	return QualityInfo{Label: "unknown"}
}

// stagedPartQuality is probedQuality of the part res records into: its video
// file, or its audio file when it has no video.
func (o *DownloadOrchestrator) stagedPartQuality(ctx context.Context, res *DownloadResult) QualityInfo {
	path := res.VideoPath
	if path == "" {
		path = res.AudioPath
	}
	if path == "" {
		return QualityInfo{Label: "unknown"}
	}
	return o.probedQuality(ctx, path)
}
