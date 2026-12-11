package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/config"
	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/engine"
)

// lockedLogger records every line, safe for the goroutines Start spawns.
type lockedLogger struct {
	mu    sync.Mutex
	lines [][]any
}

func (l *lockedLogger) log(msg string, args []any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, append([]any{msg}, args...))
}
func (l *lockedLogger) Debug(msg string, args ...any) { l.log(msg, args) }
func (l *lockedLogger) Info(msg string, args ...any)  { l.log(msg, args) }
func (l *lockedLogger) Warn(msg string, args ...any)  { l.log(msg, args) }
func (l *lockedLogger) Error(msg string, args ...any) { l.log(msg, args) }

// deletionLogged reports whether an Info line names path under "path" and
// carries a non-empty "reason".
func (l *lockedLogger) deletionLogged(path string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range l.lines {
		var gotPath, reason string
		for i := 1; i+1 < len(line); i += 2 {
			switch line[i] {
			case "path":
				gotPath, _ = line[i+1].(string)
			case "reason":
				reason, _ = line[i+1].(string)
			}
		}
		if gotPath == path && reason != "" {
			return true
		}
	}
	return false
}

// bootSweepWorker is testWorkerSetup with a logger the test can read.
func bootSweepWorker(t *testing.T) (*DownloadWorker, *database.Database, *lockedLogger, string) {
	t.Helper()
	dir := t.TempDir()
	db, err := database.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("database.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	cfg := &config.MoomboxConfig{}
	cfg.Paths.StagingDirectory = filepath.Join(dir, "staging")
	log := &lockedLogger{}
	return NewDownloadWorker(db, nil, cfg, log, nil), db, log, cfg.Paths.StagingDirectory
}

// downloadStarted is the download_started_at a fixture row carries when it
// stands for a job whose own run downloaded into its staging — what the boot
// sweep asks of a Finished row before it applies the post-mux rule.
const downloadStarted = "2026-01-01T00:00:00Z"

func writeFixtureFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestBootSweepRemovesOnlyStagingTheCleanupWouldHave pins the boot sweep's
// staging rule: a Finished job's staging goes only when its archive is on
// disk and cleanupStagingAfterMux's own decision (decideStagingCleanup) says
// remove. Every shield that function has keeps the dir — and keeps ALL of it:
// a chat-incomplete dir is not even pruned, that is the orphan sweep's to
// offer; only Twitch gap footage has the raw media beside it pruned, as the
// cleanup does — as do a missing archive, a non-Finished row, an active row, a dir
// with no row at all and a row that never downloaded anything (an import: its
// archive says nothing about this dir). A removal is logged with its path and
// a reason.
//
// Mutants: drop the boot prune (the raw media stays beside the gap footage), or
// ignore the tail or chat in it; drop the missingArchiveFile check (the
// missing-archive cases are deleted); drop the Finished check (the Error row's staging is deleted);
// act on every verdict but the chat prune (the tail, aside, unmuxed-part and
// unused-root cases are deleted); drop the download_started_at check (the
// row that never downloaded has its staging deleted); drop decideStagingCleanup's tail, chat,
// unmuxed-part, unused-root or gap-footage arm (that case is deleted — its aside arm is
// backed by hasUnmuxedPartsForJob's own aside term, so dropping it alone
// changes nothing); drop the reason from the Info line (the redundant cases
// fail their log assertion).
func TestBootSweepRemovesOnlyStagingTheCleanupWouldHave(t *testing.T) {
	type fixture struct {
		status       database.JobStatus
		noRow        bool
		tail         bool
		chat         database.ChatStatus
		outputExists bool
		part         string // "" none, "present" or "missing": a recorded part 0's file
		root         []string
		seg1         bool   // an unrecorded part 1 with media
		imported     bool   // the row records no download of its own
		gap          string // gapfill/: "" none, "staged", "torn" (its record unreadable) or "added"
		pruned       bool   // the root media goes although the dir stays
	}
	for _, tc := range []struct {
		name     string
		f        fixture
		wantGone bool
	}{
		{"redundant: finished, archive on disk, nothing shielded",
			fixture{status: database.StatusFinished, outputExists: true, root: []string{"video.mp4", "audio.m4a"}}, true},
		{"redundant: finished as parts, part 0's own capture left in the root",
			fixture{status: database.StatusFinished, outputExists: true, part: "present", root: []string{"video_stream"}}, true},
		{"incomplete tail", fixture{status: database.StatusFinished, outputExists: true, tail: true, root: []string{"video.mp4"}}, false},
		{"chat incomplete", fixture{status: database.StatusFinished, outputExists: true, chat: database.ChatIncomplete, root: []string{"video.mp4"}}, false},
		{"a set-aside recording", fixture{status: database.StatusFinished, outputExists: true, root: []string{"video.mp4", "video.mp4.restart-1700000000"}}, false},
		{"an unmuxed part", fixture{status: database.StatusFinished, outputExists: true, root: []string{"video_stream"}, seg1: true}, false},
		{"an unused root recording", fixture{status: database.StatusFinished, outputExists: true, part: "present", root: []string{"video.mp4"}}, false},
		{"gap footage waiting to be added", fixture{status: database.StatusFinished, outputExists: true, root: []string{"video.ts"}, gap: "staged", pruned: true}, false},
		{"gap footage, chat incomplete", fixture{status: database.StatusFinished, outputExists: true, chat: database.ChatIncomplete, root: []string{"video.ts"}, gap: "staged", pruned: true}, false},
		{"gap footage, incomplete tail", fixture{status: database.StatusFinished, outputExists: true, tail: true, root: []string{"video.ts"}, gap: "staged"}, false},
		{"gap footage beside an unmuxed part", fixture{status: database.StatusFinished, outputExists: true, root: []string{"video.ts"}, seg1: true, gap: "staged"}, false},
		{"gap footage, the archive is missing", fixture{status: database.StatusFinished, root: []string{"video.ts"}, gap: "staged"}, false},
		{"gap footage under an unreadable record", fixture{status: database.StatusFinished, outputExists: true, root: []string{"video.ts"}, gap: "torn", pruned: true}, false},
		{"redundant: the gap footage was added", fixture{status: database.StatusFinished, outputExists: true, root: []string{"video.ts"}, gap: "added"}, true},
		{"the archive is missing", fixture{status: database.StatusFinished, root: []string{"video.mp4"}}, false},
		{"a part file is missing", fixture{status: database.StatusFinished, outputExists: true, part: "missing", root: []string{"video_stream"}}, false},
		{"not finished", fixture{status: database.StatusError, outputExists: true, root: []string{"video.mp4"}}, false},
		{"active", fixture{status: database.StatusDownloading, outputExists: true, root: []string{"video.mp4"}}, false},
		{"no row", fixture{noRow: true, root: []string{"video.mp4"}}, false},
		{"the row never downloaded", fixture{status: database.StatusFinished, outputExists: true, imported: true, root: []string{"video.mp4"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, db, log, stagingBase := bootSweepWorker(t)
			outputDir := t.TempDir()
			archive := filepath.Join(outputDir, "x.mp4")
			if tc.f.outputExists {
				writeFixtureFile(t, archive, "archive")
			}
			staging := filepath.Join(stagingBase, "j-boot")
			for _, n := range tc.f.root {
				writeFixtureFile(t, filepath.Join(staging, n), "\x00\x00\x00\x18ftypdash")
			}
			if tc.f.seg1 {
				writeFixtureFile(t, filepath.Join(staging, "seg_1", "video_stream"), "\x00\x00\x00\x18ftypdash")
			}
			if tc.f.gap != "" {
				writeFixtureFile(t, filepath.Join(staging, "chat.json"), "[]")
				sp := stageSpan(t, staging, stagedSpan{Span: lostSpan(1_000, 9_000)}, "gap footage")
				switch tc.f.gap {
				case "torn":
					writeFixtureFile(t, filepath.Join(sp.dir, gapSpanFile), "{")
				case "added":
					writeFixtureFile(t, filepath.Join(staging, gapFillDir, gapDoneFile), "")
				}
			}
			if !tc.f.noRow {
				started := downloadStarted
				if tc.f.imported {
					started = ""
				}
				if _, err := db.AddJob(&database.Job{ID: "j-boot", VideoID: "j-boot", Status: tc.f.status,
					ChatStatus: tc.f.chat, OutputFile: archive, DownloadStartedAt: started}); err != nil {
					t.Fatal(err)
				}
				// incomplete_tail is not an INSERT column (AddJob's doc).
				if tc.f.tail {
					db.UpdateJobFields("j-boot", map[string]any{"incomplete_tail": true})
				}
			}
			if tc.f.part != "" {
				partFile := filepath.Join(outputDir, "x - part1.mp4")
				if tc.f.part == "present" {
					writeFixtureFile(t, partFile, "part")
				}
				if err := db.AddSegment(&database.Segment{JobID: "j-boot", SegmentIndex: 0, Filename: filepath.Base(partFile), FilePath: partFile}); err != nil {
					t.Fatal(err)
				}
			}

			w.reclaimBootLeftovers()

			_, err := os.Stat(staging)
			if gone := os.IsNotExist(err); gone != tc.wantGone {
				t.Fatalf("staging removed = %v, want %v", gone, tc.wantGone)
			}
			if tc.wantGone {
				if !log.deletionLogged(staging) {
					t.Errorf("the removal of %s was not logged with its path and a reason: %v", staging, log.lines)
				}
				return
			}
			if tc.f.gap != "" {
				if !fileExists(filepath.Join(staging, gapFillDir, "1", gapMediaFile)) {
					t.Error("the gap footage was deleted")
				}
				wantChat := !tc.f.pruned || tc.f.chat == database.ChatIncomplete
				if got := fileExists(filepath.Join(staging, "chat.json")); got != wantChat {
					t.Errorf("chat.json kept = %v, want %v", got, wantChat)
				}
			}
			if tc.f.pruned {
				for _, n := range tc.f.root {
					if fileExists(filepath.Join(staging, n)) {
						t.Errorf("%s was kept beside the gap footage", n)
					}
				}
				if !log.deletionLogged(staging) {
					t.Errorf("the prune was not logged with its path and a reason: %v", log.lines)
				}
				return
			}
			for _, n := range tc.f.root {
				if !fileExists(filepath.Join(staging, n)) {
					t.Errorf("%s was deleted from a staging dir the sweep had to leave alone", n)
				}
			}
		})
	}
}

// TestBootSweepRemovesRecoveredAsidesWhoseSiblingExists pins the second
// leftover: a set-aside recording carrying a recovered marker goes — with its
// resume twin and the marker — only when the sibling the marker names is on
// disk, in the root and in a seg_N dir alike, and whatever the job's row (a
// Cancelled job keeps the rest of its staging; a dir whose row is gone is still
// cleared of the redundant aside). An unmarked aside, a marker naming a missing
// sibling, and an active job's staging are left alone. Each removal is logged
// with its path and a reason.
//
// Mutants: drop the sibling check (the missing-sibling aside is deleted); scan
// the root only (the seg_1 aside survives); move the call below the row
// check (the row-less dir keeps its aside); drop both active-row checks (the
// Downloading job's aside is deleted); drop the reason from the Info line.
func TestBootSweepRemovesRecoveredAsidesWhoseSiblingExists(t *testing.T) {
	w, db, log, stagingBase := bootSweepWorker(t)
	outputDir := t.TempDir()
	sibling := filepath.Join(outputDir, "x.restart-1700000000.mp4")
	writeFixtureFile(t, sibling, "recovered")

	// marked writes an aside, its resume twin and a marker naming target.
	marked := func(dir, name, target string) string {
		aside := filepath.Join(dir, name)
		writeFixtureFile(t, aside, "set aside")
		writeFixtureFile(t, engine.StagedRestartSidecar(aside), `{"lastSeq":1}`)
		writeFixtureFile(t, aside+asideRecoveredMarker, target)
		return aside
	}

	cancelled := filepath.Join(stagingBase, "j-cancelled")
	if _, err := db.AddJob(&database.Job{ID: "j-cancelled", VideoID: "j-cancelled", Status: database.StatusCancelled}); err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, filepath.Join(cancelled, "video.mp4"), "the main recording")
	rootAside := marked(cancelled, "video_stream.restart-1700000000", sibling)
	segAside := marked(filepath.Join(cancelled, "seg_1"), "audio_stream.restart-1700000001", sibling)
	noSibling := marked(cancelled, "video_stream.restart-1700000002", filepath.Join(outputDir, "gone.mp4"))
	unmarked := filepath.Join(cancelled, "video_stream.restart-1700000003")
	writeFixtureFile(t, unmarked, "never recovered")

	rowless := filepath.Join(stagingBase, "j-gone")
	rowlessAside := marked(rowless, "video_stream.restart-1700000004", sibling)

	active := filepath.Join(stagingBase, "j-active")
	if _, err := db.AddJob(&database.Job{ID: "j-active", VideoID: "j-active", Status: database.StatusDownloading}); err != nil {
		t.Fatal(err)
	}
	activeAside := marked(active, "video_stream.restart-1700000005", sibling)

	w.reclaimBootLeftovers()

	for _, aside := range []string{rootAside, segAside, rowlessAside} {
		for _, p := range []string{aside, engine.StagedRestartSidecar(aside), aside + asideRecoveredMarker} {
			if fileExists(p) {
				t.Errorf("%s survived: its aside was recovered to a sibling that is on disk", p)
			}
		}
		if !log.deletionLogged(aside) {
			t.Errorf("the removal of %s was not logged with its path and a reason", aside)
		}
	}
	for _, p := range []string{noSibling, noSibling + asideRecoveredMarker, unmarked, activeAside, activeAside + asideRecoveredMarker,
		filepath.Join(cancelled, "video.mp4")} {
		if !fileExists(p) {
			t.Errorf("%s was deleted; nothing proves it redundant", p)
		}
	}
	if !fileExists(sibling) {
		t.Error("the recovered sibling itself was deleted")
	}
	if strings.TrimSpace(readFileOr(t, noSibling+asideRecoveredMarker)) == "" {
		t.Error("the kept marker lost its content")
	}
}

// TestBootSweepKeepsAFinishedStagingWithAnUnprovenMarkedAside: a Finished
// job's staging that is otherwise redundant still holds a set-aside recording
// marked recovered, which decideStagingCleanup does not count (it skips marked
// asides as already muxed). When the sweep cannot prove that aside redundant —
// the sibling its marker names was moved or deleted, in the root or in a seg_N
// dir — or cannot remove it, the aside may be the only copy of that footage,
// and the whole dir stays for the orphan sweep. A marker whose aside is already
// gone holds nothing back.
//
// Mutants: drop the keptAside return (the missing-sibling and held asides are
// deleted with their dirs); set kept for every marker without asking whether
// its aside is still on disk (the marker-only dir survives); remove the aside
// with os.Remove instead of removeAsideFile (the held aside is deleted, and its
// dir with it).
func TestBootSweepKeepsAFinishedStagingWithAnUnprovenMarkedAside(t *testing.T) {
	for _, tc := range []struct {
		name     string
		asideDir string // "" for the root, else a part dir under it
		sibling  bool   // the sibling the marker names is on disk
		noAside  bool   // only the marker and the resume twin are left
		held     bool   // the aside's removal fails
		wantGone bool
	}{
		{name: "the sibling is missing", wantGone: false},
		{name: "a part's sibling is missing", asideDir: "seg_1", wantGone: false},
		{name: "the aside cannot be removed", sibling: true, held: true, wantGone: false},
		{name: "only the marker is left", noAside: true, wantGone: true},
		{name: "the sibling is on disk", sibling: true, wantGone: true},
		{name: "a part's sibling is on disk", asideDir: "seg_1", sibling: true, wantGone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, db, log, stagingBase := bootSweepWorker(t)
			outputDir := t.TempDir()
			archive := filepath.Join(outputDir, "x.mp4")
			writeFixtureFile(t, archive, "archive")
			sibling := filepath.Join(outputDir, "x.restart-1700000000.mp4")
			if tc.sibling {
				writeFixtureFile(t, sibling, "recovered")
			}
			if _, err := db.AddJob(&database.Job{ID: "j-fin", VideoID: "j-fin", Status: database.StatusFinished, OutputFile: archive,
				DownloadStartedAt: downloadStarted}); err != nil {
				t.Fatal(err)
			}
			staging := filepath.Join(stagingBase, "j-fin")
			if tc.asideDir == "" {
				writeFixtureFile(t, filepath.Join(staging, "video.mp4"), "\x00\x00\x00\x18ftypdash")
			} else {
				// Finished as two parts, each muxed to its own file: the
				// rest of this dir is as redundant as the root case's.
				for i, dir := range []string{staging, filepath.Join(staging, tc.asideDir)} {
					writeFixtureFile(t, filepath.Join(dir, "video_stream"), "\x00\x00\x00\x18ftypdash")
					partFile := filepath.Join(outputDir, fmt.Sprintf("x - part%d.mp4", i+1))
					writeFixtureFile(t, partFile, "part")
					if err := db.AddSegment(&database.Segment{JobID: "j-fin", SegmentIndex: i, Filename: filepath.Base(partFile), FilePath: partFile}); err != nil {
						t.Fatal(err)
					}
				}
			}
			aside := filepath.Join(staging, tc.asideDir, "video_stream.restart-1700000000")
			if !tc.noAside {
				writeFixtureFile(t, aside, "set aside footage")
			}
			writeFixtureFile(t, engine.StagedRestartSidecar(aside), `{"lastSeq":1}`)
			writeFixtureFile(t, aside+asideRecoveredMarker, sibling)
			if tc.held {
				removeAsideFile = func(p string) error {
					if p == aside {
						return errors.New("the process cannot access the file because it is being used by another process")
					}
					return os.Remove(p)
				}
				t.Cleanup(func() { removeAsideFile = os.Remove })
			}

			w.reclaimBootLeftovers()

			_, err := os.Stat(staging)
			if gone := os.IsNotExist(err); gone != tc.wantGone {
				t.Fatalf("staging removed = %v, want %v; log: %v", gone, tc.wantGone, log.lines)
			}
			if !tc.wantGone && !fileExists(aside) {
				t.Errorf("%s was deleted — nothing proved it redundant, and it may be the only copy", aside)
			}
		})
	}
}

// TestBootSweepLeavesAnImportedRowsInheritedStagingAlone: job IDs are video
// IDs, DELETE /api/jobs/{id} removes only the row, and POST /api/import inserts
// a Finished row under the video ID with no download and no mux behind it. A
// staging dir the deleted job left — an unmuxed capture kept for the Mux
// action, offered by the orphan sweep — then sits under a Finished row whose
// archive is on disk and whose shape the post-mux rule calls redundant. Nothing
// in it is in that archive, so it stays for the orphan sweep.
//
// Mutant: drop the download_started_at check (the capture is deleted).
func TestBootSweepLeavesAnImportedRowsInheritedStagingAlone(t *testing.T) {
	w, db, _, stagingBase := bootSweepWorker(t)
	staging := filepath.Join(stagingBase, "dQw4w9WgXcQ")
	capture := []string{filepath.Join(staging, "video_stream"), filepath.Join(staging, "audio_stream")}
	old := time.Now().Add(-72 * time.Hour)
	for _, p := range capture {
		writeFixtureFile(t, p, "\x00\x00\x00\x18ftypdash-unmuxed")
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	imported := filepath.Join(t.TempDir(), "imports", "x.mp4")
	writeFixtureFile(t, imported, "an archive from elsewhere")
	// The row import_routes.go writes.
	if _, err := db.AddJob(&database.Job{ID: "dQw4w9WgXcQ", VideoID: "dQw4w9WgXcQ", Status: database.StatusFinished,
		Progress: "Imported", ManuallyAdded: true, OutputFile: imported}); err != nil {
		t.Fatal(err)
	}

	w.reclaimBootLeftovers()

	for _, p := range capture {
		if !fileExists(p) {
			t.Errorf("%s was deleted: an unmuxed capture no archive holds, taken because an imported row shares its job ID", p)
		}
	}
}

// TestBootSweepNeverClaimsAnActiveJob: the sweep runs beside
// enqueueExistingJobs, whose restart mux of a Muxing row takes the same
// per-job claim — and a refused restart mux falls back to resetting the row to
// Downloading, the re-download that truncated a complete recording. So an
// active row is skipped before the claim is taken, never under it; a row that
// is not active is claimed.
//
// Mutant: take the claim before the active check (the Muxing row is claimed).
func TestBootSweepNeverClaimsAnActiveJob(t *testing.T) {
	w, db, _, stagingBase := bootSweepWorker(t)
	for id, status := range map[string]database.JobStatus{
		"j-muxing":   database.StatusMuxing,
		"j-finished": database.StatusFinished,
	} {
		if _, err := db.AddJob(&database.Job{ID: id, VideoID: id, Status: status}); err != nil {
			t.Fatal(err)
		}
		writeFixtureFile(t, filepath.Join(stagingBase, id, "video_stream"), "\x00\x00\x00\x18ftypdash")
	}
	var claimed []string
	bootSweepClaimed = func(id string) { claimed = append(claimed, id) }
	t.Cleanup(func() { bootSweepClaimed = nil })

	w.reclaimBootLeftovers()

	if slices.Contains(claimed, "j-muxing") {
		t.Error("the sweep took the staging claim of a Muxing row — a restart mux asking for it then falls back to a re-download")
	}
	if !slices.Contains(claimed, "j-finished") {
		t.Errorf("claimed = %v; the Finished row was never considered", claimed)
	}
}

// TestBootSweepRereadsTheRowUnderTheClaim: a row revived between the sweep's
// first look and its claim (a Reinitialize, a Resume) is active by the time
// anything is deleted, and its staging — now the new run's — is left alone.
//
// Mutant: drop the active check from the read under the claim (the revived
// job's staging, and the recovered aside in it, are deleted).
func TestBootSweepRereadsTheRowUnderTheClaim(t *testing.T) {
	w, db, _, stagingBase := bootSweepWorker(t)
	archive := filepath.Join(t.TempDir(), "x.mp4")
	writeFixtureFile(t, archive, "archive")
	sibling := filepath.Join(t.TempDir(), "x.restart-1700000000.mp4")
	writeFixtureFile(t, sibling, "recovered")
	staging := filepath.Join(stagingBase, "j-revived")
	writeFixtureFile(t, filepath.Join(staging, "video.mp4"), "\x00\x00\x00\x18ftypdash")
	aside := filepath.Join(staging, "video_stream.restart-1700000000")
	writeFixtureFile(t, aside, "set aside")
	writeFixtureFile(t, aside+asideRecoveredMarker, sibling)
	if _, err := db.AddJob(&database.Job{ID: "j-revived", VideoID: "j-revived", Status: database.StatusFinished, OutputFile: archive,
		DownloadStartedAt: downloadStarted}); err != nil {
		t.Fatal(err)
	}
	bootSweepClaimed = func(id string) {
		db.UpdateJobFields(id, map[string]any{"status": database.StatusDownloading})
	}
	t.Cleanup(func() { bootSweepClaimed = nil })

	w.reclaimBootLeftovers()

	if !fileExists(filepath.Join(staging, "video.mp4")) || !fileExists(aside) {
		t.Error("the sweep deleted from a staging dir whose row was revived before it acted")
	}
}

func readFileOr(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

// TestStartRunsTheBootSweep pins the wiring: Start reclaims a redundant
// finished job's staging without anything else asking it to.
//
// Mutant: drop the reclaimBootLeftovers goroutine from Start — the staging
// survives.
func TestStartRunsTheBootSweep(t *testing.T) {
	w, db, _, stagingBase := bootSweepWorker(t)
	archive := filepath.Join(t.TempDir(), "x.mp4")
	writeFixtureFile(t, archive, "archive")
	staging := filepath.Join(stagingBase, "j-start")
	writeFixtureFile(t, filepath.Join(staging, "video.mp4"), "\x00\x00\x00\x18ftypdash")
	if _, err := db.AddJob(&database.Job{ID: "j-start", VideoID: "j-start", Status: database.StatusFinished, OutputFile: archive,
		DownloadStartedAt: downloadStarted}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	w.Start(ctx)
	w.wg.Wait()

	if _, err := os.Stat(staging); !os.IsNotExist(err) {
		t.Errorf("staging survived Start (%v); the boot sweep did not run", err)
	}
}

// TestBootSweepRemovesLeftoverRepairedCopies: a mux killed mid-copy (a
// restart, a self-update) leaves the repaired copy it read — the size of the
// recording — beside a staged recording whose mux-gap record keeps the dir
// for good. The sweep removes it, in the root and in a part's dir, and logs
// it with a reason; the damaged original and its record stay. A Muxing row's
// is left alone: its restart mux may be reading it.
//
// Mutant: reclaimJobLeftovers without the removeStaleRepairedCopies call
// (both copies stay, shielded with the dir).
func TestBootSweepRemovesLeftoverRepairedCopies(t *testing.T) {
	w, db, log, stagingBase := bootSweepWorker(t)
	archive := filepath.Join(t.TempDir(), "a.mp4")
	writeFixtureFile(t, archive, "the archive")
	for _, j := range []struct {
		id     string
		status database.JobStatus
	}{{"j-finished", database.StatusFinished}, {"j-muxing", database.StatusMuxing}} {
		if _, err := db.AddJob(&database.Job{ID: j.id, VideoID: j.id, Status: j.status, OutputFile: archive, DownloadStartedAt: downloadStarted}); err != nil {
			t.Fatal(err)
		}
	}
	var leftovers, kept []string
	for _, id := range []string{"j-finished", "j-muxing"} {
		for _, dir := range []string{filepath.Join(stagingBase, id), filepath.Join(stagingBase, id, "seg_1")} {
			media := filepath.Join(dir, "video_stream")
			writeFixtureFile(t, media, "damaged capture")
			if err := writeMuxGapRecord(media, muxGapRecord{Size: int64(len("damaged capture")), Dropped: []string{"bytes 1-2"}}); err != nil {
				t.Fatal(err)
			}
			writeFixtureFile(t, media+stagedRepairSuffix, "repaired copy")
			if id == "j-finished" {
				leftovers = append(leftovers, media+stagedRepairSuffix)
			} else {
				kept = append(kept, media+stagedRepairSuffix)
			}
			kept = append(kept, media, media+muxGapRecordSuffix)
		}
	}

	w.reclaimBootLeftovers()

	for _, p := range leftovers {
		if fileExists(p) {
			t.Errorf("%s survived the boot sweep", p)
		}
		if !log.deletionLogged(p) {
			t.Errorf("the removal of %s was not logged with a reason", p)
		}
	}
	for _, p := range kept {
		if !fileExists(p) {
			t.Errorf("%s was removed", p)
		}
	}
}
