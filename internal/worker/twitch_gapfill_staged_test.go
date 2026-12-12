package worker

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/vampiricwulf/Moombox/internal/config"
	"github.com/vampiricwulf/Moombox/internal/database"
)

const stagedStart = "2026-12-10T12:00:00Z"

// stageSpan creates one staged span and gives it media, its record vouching
// for all of it.
func stageSpan(t *testing.T, stagingDir string, s stagedSpan, media string) *stagedSpan {
	t.Helper()
	if s.StreamStart == "" {
		s.StreamStart = stagedStart
	}
	sp, err := createStagedSpan(stagingDir, s)
	if err != nil {
		t.Fatal(err)
	}
	if media != "" {
		if err := sp.appendMedia([]byte(media)); err != nil {
			t.Fatal(err)
		}
		if err := sp.save(); err != nil {
			t.Fatal(err)
		}
	}
	return sp
}

func lostSpan(fromMs, toMs int64) gapSpan {
	return gapSpan{FromMs: fromMs, ToMs: toMs, Kind: gapKindLost, AfterPart: 0}
}

// TestRemainingSpans: what is left to fetch is each wanted span minus what
// staging holds of it.
//
// Mutants: subtract a partial span without resuming it (the partial cases
// lose their work); resume a complete one; drop the piece before, or after,
// the staged span (the grown cases); drop the 2 s floor, or apply it to a
// whole wanted span (the short cases); read an open end (ToMs 0) as a time
// (the tail cases); resume a partial span nothing wants any more.
func TestRemainingSpans(t *testing.T) {
	complete := &stagedSpan{Span: lostSpan(20_000, 60_000), Complete: true}
	partial := &stagedSpan{Span: lostSpan(20_000, 60_000)}
	later := &stagedSpan{Span: lostSpan(70_000, 80_000), Complete: true}
	for _, tc := range []struct {
		name   string
		wanted []gapSpan
		staged []*stagedSpan
		want   []spanWork
	}{
		{"nothing staged", []gapSpan{lostSpan(20_000, 60_000), lostSpan(90_000, 95_000)}, nil,
			[]spanWork{{Span: lostSpan(20_000, 60_000)}, {Span: lostSpan(90_000, 95_000)}}},
		{"complete", []gapSpan{lostSpan(20_000, 60_000)}, []*stagedSpan{complete}, nil},
		{"partial, end unchanged", []gapSpan{lostSpan(20_000, 60_000)}, []*stagedSpan{partial},
			[]spanWork{{Span: partial.Span, Resume: partial}}},
		{"complete, grew at its end", []gapSpan{lostSpan(20_000, 90_000)}, []*stagedSpan{complete},
			[]spanWork{{Span: lostSpan(60_000, 90_000)}}},
		{"complete, grew at its start", []gapSpan{lostSpan(5_000, 60_000)}, []*stagedSpan{complete},
			[]spanWork{{Span: lostSpan(5_000, 20_000)}}},
		{"partial, grew at both ends", []gapSpan{lostSpan(5_000, 90_000)}, []*stagedSpan{partial},
			[]spanWork{{Span: lostSpan(5_000, 20_000)}, {Span: partial.Span, Resume: partial}, {Span: lostSpan(60_000, 90_000)}}},
		{"two staged in one hole, given out of order", []gapSpan{lostSpan(20_000, 90_000)}, []*stagedSpan{later, complete},
			[]spanWork{{Span: lostSpan(60_000, 70_000)}, {Span: lostSpan(80_000, 90_000)}}},
		{"a remainder just under 2 s", []gapSpan{lostSpan(18_001, 61_999)}, []*stagedSpan{complete}, nil},
		{"a remainder of 2 s", []gapSpan{lostSpan(18_000, 60_000)}, []*stagedSpan{complete},
			[]spanWork{{Span: lostSpan(18_000, 20_000)}}},
		{"a short hole nothing holds is no remainder", []gapSpan{lostSpan(20_000, 21_000)}, nil,
			[]spanWork{{Span: lostSpan(20_000, 21_000)}}},
		{"an open tail after a staged span", []gapSpan{{FromMs: 20_000, Kind: gapKindTail}}, []*stagedSpan{complete},
			[]spanWork{{Span: gapSpan{FromMs: 60_000, Kind: gapKindTail}}}},
		{"a staged open tail holds the rest", []gapSpan{{FromMs: 20_000, Kind: gapKindTail}},
			[]*stagedSpan{{Span: gapSpan{FromMs: 20_000, Kind: gapKindTail}, Complete: true}}, nil},
		{"no longer wanted", []gapSpan{lostSpan(90_000, 95_000)}, []*stagedSpan{complete, partial},
			[]spanWork{{Span: lostSpan(90_000, 95_000)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := remainingSpans(tc.wanted, tc.staged); !slices.Equal(got, tc.want) {
				t.Errorf("remainingSpans = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestReadStagedSpans: the records come back whole, by FromMs, and only this
// broadcast's that are usable. What is left out stays on disk: a staged span no
// longer wanted is still listed, and a damaged record's media is untouched.
//
// Mutants: sort by directory; drop the broadcast check, or compare its two
// spellings as text; report nothing of what was left out, or mix another
// broadcast's into it; take the media's length on trust (the record that vouches
// for more than is there is listed); number a new directory by counting (it
// collides with one already there).
func TestReadStagedSpans(t *testing.T) {
	dir := t.TempDir()
	if got := readStagedSpans(dir, stagedStart); len(got.Spans)+len(got.Unread)+len(got.Foreign) != 0 || got.Err != nil {
		t.Fatalf("spans read from an empty staging: %v", got)
	}
	late := stageSpan(t, dir, stagedSpan{Span: lostSpan(50_000, 60_000), VodID: "v1", Variant: "1080p60", Width: 1920, Height: 1080,
		FPS: 60, VodFromSec: 48, VodToSec: 60, NextSec: 50, MapURI: "init.mp4", Duration: 2, RefusedSec: 1, Muted: 1, MuxFails: 2, Checked: "ok"}, "late")
	early := stageSpan(t, dir, stagedSpan{Span: lostSpan(10_000, 20_000), Complete: true}, "early")
	other := stageSpan(t, dir, stagedSpan{Span: lostSpan(1_000, 2_000), StreamStart: "2026-12-09T12:00:00Z"}, "other")
	short := stageSpan(t, dir, stagedSpan{Span: lostSpan(30_000, 31_000)}, "short")
	if err := os.Truncate(filepath.Join(short.dir, gapMediaFile), 2); err != nil {
		t.Fatal(err)
	}
	torn := stageSpan(t, dir, stagedSpan{Span: lostSpan(32_000, 33_000)}, "torn")
	if err := os.WriteFile(filepath.Join(torn.dir, gapSpanFile), []byte(`{"span":{"fro`), 0o644); err != nil {
		t.Fatal(err)
	}

	unrecorded := filepath.Join(dir, gapFillDir, "9")
	writeFixtureFile(t, filepath.Join(unrecorded, gapMediaFile), "footage")
	locked := stageSpan(t, dir, stagedSpan{Span: lostSpan(34_000, 35_000)}, "locked")
	denyMediaStat(t, locked.dir)
	// Killed before its record: nothing is lost with it, so it is not reported.
	if err := os.Mkdir(filepath.Join(dir, gapFillDir, "8"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, start := range []string{stagedStart, "2026-12-10T12:00:00+00:00"} {
		read := readStagedSpans(dir, start)
		got := read.Spans
		if len(got) != 2 || !reflect.DeepEqual(got[0], early) || !reflect.DeepEqual(got[1], late) {
			t.Fatalf("readStagedSpans(%s) = %+v, want the early then the late span", start, got)
		}
		wantUnread := []string{short.dir, torn.dir, unrecorded, locked.dir}
		slices.Sort(wantUnread)
		slices.Sort(read.Unread)
		if !slices.Equal(read.Unread, wantUnread) || !slices.Equal(read.Foreign, []string{other.dir}) || read.Err != nil {
			t.Errorf("left out: unread %v, foreign %v, err %v; want unread %v, foreign %s", read.Unread, read.Foreign, read.Err, wantUnread, other.dir)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(torn.dir, gapMediaFile)); string(b) != "torn" {
		t.Errorf("the damaged record's media reads %q", b)
	}
	// A gap in the numbering must not send a new span into a used directory.
	if err := os.RemoveAll(early.dir); err != nil {
		t.Fatal(err)
	}
	next := stageSpan(t, dir, stagedSpan{Span: lostSpan(70_000, 80_000)}, "next")
	for _, used := range []*stagedSpan{late, short, torn} {
		if next.dir == used.dir {
			t.Fatalf("a new span was given the used directory %s", used.dir)
		}
	}
	denyListing(t)
	if got := readStagedSpans(dir, stagedStart); got.Err == nil {
		t.Error("a failed listing was not reported")
	}
}

// TestStagedSpanSurvivesAKillMidWrite: bytes past the recorded length are cut
// before the next write, and consecutive writes follow each other.
//
// Mutants: append without truncating ("abcdzzzXY"); not advancing Bytes (the
// second append overwrites the first); extending a file shorter than its
// record (zeros would stand where footage was).
func TestStagedSpanSurvivesAKillMidWrite(t *testing.T) {
	dir := t.TempDir()
	sp := stageSpan(t, dir, stagedSpan{Span: lostSpan(1_000, 9_000)}, "abcd")
	media := filepath.Join(sp.dir, gapMediaFile)
	f, err := os.OpenFile(media, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("zzz"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	got := readStagedSpans(dir, stagedStart).Spans
	if len(got) != 1 || got[0].Bytes != 4 {
		t.Fatalf("reopened spans = %+v, want one of 4 bytes", got)
	}
	if err := got[0].appendMedia([]byte("XY")); err != nil {
		t.Fatal(err)
	}
	if err := got[0].appendMedia([]byte("Z")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(media); string(b) != "abcdXYZ" || got[0].Bytes != 7 {
		t.Errorf("media = %q, Bytes = %d; want abcdXYZ and 7", b, got[0].Bytes)
	}

	if err := os.Truncate(media, 3); err != nil {
		t.Fatal(err)
	}
	if err := got[0].appendMedia([]byte("Q")); err == nil {
		t.Error("appended to media shorter than its record")
	}
	if b, _ := os.ReadFile(media); string(b) != "abc" || got[0].Bytes != 7 {
		t.Errorf("after the refused append: media = %q, Bytes = %d; want abc and 7", b, got[0].Bytes)
	}
}

// TestStagedSpanCoveredTo: a partial span is placed from its end, which is the
// next part's exact start; its cut begins 2 s early, so measuring from the
// start would claim 2 s more than is there.
//
// Mutants: measure from FromMs and VodFromSec (112_000); drop either clamp;
// ignore Complete.
func TestStagedSpanCoveredTo(t *testing.T) {
	s := stagedSpan{Span: lostSpan(100_000, 120_000), VodFromSec: 98, VodToSec: 120}
	for _, tc := range []struct {
		next     float64
		complete bool
		want     int64
	}{
		{98, false, 100_000}, {110, false, 110_000}, {125, false, 120_000}, {110, true, 120_000},
	} {
		s.NextSec, s.Complete = tc.next, tc.complete
		if got := s.coveredToMs(); got != tc.want {
			t.Errorf("NextSec %v, complete %v: coveredToMs = %d, want %d", tc.next, tc.complete, got, tc.want)
		}
	}
	open := stagedSpan{Span: gapSpan{FromMs: 100_000, Kind: gapKindTail}, VodFromSec: 100, VodToSec: 150, NextSec: 130}
	if got := open.coveredToMs(); got != 130_000 {
		t.Errorf("open tail: coveredToMs = %d, want 130000", got)
	}
}

// TestGapFillDirIsInvisibleToStagingReaders: staged gap footage is no part and
// no root recording, so nothing offers to mux or resume it.
//
// Mutants: HasStagingFiles counting gapfill/ (Resume would be offered on it);
// a gapFillDir spelled seg_N (it becomes a part).
func TestGapFillDirIsInvisibleToStagingReaders(t *testing.T) {
	_, db := testWorkerSetup(t)
	base := t.TempDir()
	dir := filepath.Join(base, "j-gap")
	stageSpan(t, dir, stagedSpan{Span: lostSpan(1_000, 9_000)}, "gap footage")
	if HasSegmentFiles(base, "j-gap") {
		t.Error("HasSegmentFiles sees gapfill/")
	}
	if HasStagingFiles(base, "j-gap") {
		t.Error("HasStagingFiles sees gapfill/")
	}
	if m := discoverStagingMedia(dir); m != nil {
		t.Errorf("discoverStagingMedia = %+v", m)
	}
	if s := stagedSegDirs(dir); len(s) != 0 {
		t.Errorf("stagedSegDirs = %v", s)
	}
	if a := stagedAsideRecordings(dir); len(a) != 0 {
		t.Errorf("stagedAsideRecordings = %v", a)
	}
	if g := stagedMuxGaps(dir); len(g) != 0 {
		t.Errorf("stagedMuxGaps = %v", g)
	}
	if hasUnmuxedPartsForJob(db, "j-gap", dir) {
		t.Error("hasUnmuxedPartsForJob sees gapfill/")
	}
	writeFixtureFile(t, filepath.Join(dir, "video.ts"), "media")
	if !HasStagingFiles(base, "j-gap") {
		t.Error("gapfill/ hides the recording beside it")
	}
}

// TestStagedGapFootage: what counts as footage waiting to be added. Anything
// that cannot be read counts, since a wrong no deletes it.
//
// Mutants: read a record that does not decode, is missing or is empty as no
// footage; ignore Bytes (a span with nothing fetched is kept for good); ignore
// the done marker.
func TestStagedGapFootage(t *testing.T) {
	record := func(body string) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			sp := stageSpan(t, dir, stagedSpan{Span: lostSpan(1_000, 9_000)}, "footage")
			writeFixtureFile(t, filepath.Join(sp.dir, gapSpanFile), body)
		}
	}
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, dir string)
		want  bool
	}{
		{"no gapfill", func(*testing.T, string) {}, false},
		{"footage", func(t *testing.T, dir string) { stageSpan(t, dir, stagedSpan{Span: lostSpan(1, 9)}, "x") }, true},
		{"another broadcast's footage", func(t *testing.T, dir string) {
			stageSpan(t, dir, stagedSpan{Span: lostSpan(1, 9), StreamStart: "2020-01-01T00:00:00Z"}, "x")
		}, true},
		{"nothing fetched yet", func(t *testing.T, dir string) { stageSpan(t, dir, stagedSpan{Span: lostSpan(1, 9)}, "") }, false},
		{"half-written record", record(`{"span":{"fromMs":10`), true},
		{"zeroed record", record("\x00\x00\x00\x00"), true},
		{"empty record", record(""), true},
		{"record naming no span", record("{}"), true},
		{"no record beside the media", func(t *testing.T, dir string) {
			writeFixtureFile(t, filepath.Join(dir, gapFillDir, "1", gapMediaFile), "footage")
		}, true},
		{"a directory killed before its record", func(t *testing.T, dir string) {
			if err := os.MkdirAll(filepath.Join(dir, gapFillDir, "1"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"only the plan files", func(t *testing.T, dir string) {
			writeFixtureFile(t, filepath.Join(dir, gapFillDir, "plan.json"), "{}")
		}, false},
		{"a span marked added", func(t *testing.T, dir string) {
			stageSpan(t, dir, stagedSpan{Span: lostSpan(1, 9), Added: true}, "x")
		}, false},
		{"gapfill cannot be listed", func(t *testing.T, dir string) {
			stageSpan(t, dir, stagedSpan{Span: lostSpan(1, 9)}, "x")
			denyListing(t)
		}, true},
		{"media whose state cannot be read", func(t *testing.T, dir string) {
			sp := stageSpan(t, dir, stagedSpan{Span: lostSpan(1, 9)}, "x")
			writeFixtureFile(t, filepath.Join(sp.dir, gapSpanFile), "{")
			denyMediaStat(t, sp.dir)
		}, true},
		{"added", func(t *testing.T, dir string) {
			stageSpan(t, dir, stagedSpan{Span: lostSpan(1, 9)}, "x")
			writeFixtureFile(t, filepath.Join(dir, gapFillDir, gapDoneFile), "")
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.build(t, dir)
			if got := stagedGapFootage(dir); got != tc.want {
				t.Errorf("stagedGapFootage = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestRemoveAddedSpans: only the stretches that were added go, each marked in
// its own record before anything of it is deleted; gapfill/ goes once nothing
// unadded is left in it.
//
// Mutants: delete before the mark; delete the record with or ahead of the media
// (the interrupted case reads as footage again); return a marked span as
// pending, or count it as footage; finish the removal while footage is left
// (the some-added and unread cases lose it); never finish it; go on to delete a
// span whose mark failed.
func TestRemoveAddedSpans(t *testing.T) {
	setup := func(t *testing.T) (dir string, one, two *stagedSpan) {
		dir = t.TempDir()
		one = stageSpan(t, dir, stagedSpan{Span: lostSpan(1_000, 9_000)}, "one")
		two = stageSpan(t, dir, stagedSpan{Span: lostSpan(11_000, 19_000)}, "two")
		writeFixtureFile(t, filepath.Join(dir, gapFillDir, "plan.json"), "{}")
		writeFixtureFile(t, filepath.Join(dir, gapFillDir, "wanted.json"), "[]")
		return dir, one, two
	}
	exists := func(path string) bool { _, err := os.Stat(path); return err == nil }
	// kept checks that s and the plan files are whole and still count.
	kept := func(t *testing.T, dir string, s *stagedSpan, media string) {
		t.Helper()
		if b, _ := os.ReadFile(filepath.Join(s.dir, gapMediaFile)); string(b) != media {
			t.Errorf("the unadded media reads %q, want %q", b, media)
		}
		if !stagedGapFootage(dir) || gapFillDone(dir) {
			t.Error("the unadded footage no longer counts")
		}
		if !exists(filepath.Join(dir, gapFillDir, "plan.json")) || !exists(filepath.Join(dir, gapFillDir, "wanted.json")) {
			t.Error("the plan files went while footage was left")
		}
	}

	t.Run("no gapfill", func(t *testing.T) {
		dir := t.TempDir()
		if err := removeAddedSpans(dir, nil); err != nil || exists(filepath.Join(dir, gapFillDir)) {
			t.Errorf("err %v, gapfill/ made: %v", err, exists(filepath.Join(dir, gapFillDir)))
		}
	})
	t.Run("all added", func(t *testing.T) {
		dir, one, two := setup(t)
		if err := removeAddedSpans(dir, []*stagedSpan{one, two}); err != nil || exists(filepath.Join(dir, gapFillDir)) {
			t.Errorf("err %v, gapfill/ left: %v", err, exists(filepath.Join(dir, gapFillDir)))
		}
	})
	t.Run("some added", func(t *testing.T) {
		dir, one, two := setup(t)
		if err := removeAddedSpans(dir, []*stagedSpan{one}); err != nil || exists(one.dir) {
			t.Errorf("err %v, the added span left: %v", err, exists(one.dir))
		}
		kept(t, dir, two, "two")
		if got := readStagedSpans(dir, stagedStart); len(got.Spans) != 1 || got.Spans[0].dir != two.dir {
			t.Errorf("pending = %+v, want the other span", got)
		}
	})
	t.Run("a torn record beside it", func(t *testing.T) {
		dir, one, two := setup(t)
		writeFixtureFile(t, filepath.Join(two.dir, gapSpanFile), `{"span":`)
		if err := removeAddedSpans(dir, readStagedSpans(dir, stagedStart).Spans); err != nil || exists(one.dir) {
			t.Errorf("err %v, the added span left: %v", err, exists(one.dir))
		}
		kept(t, dir, two, "two")
	})
	t.Run("media that cannot be read beside it", func(t *testing.T) {
		dir, one, two := setup(t)
		denyMediaStat(t, two.dir)
		if err := removeAddedSpans(dir, readStagedSpans(dir, stagedStart).Spans); err != nil || exists(one.dir) {
			t.Errorf("err %v, the added span left: %v", err, exists(one.dir))
		}
		kept(t, dir, two, "two")
	})
	t.Run("gapfill cannot be listed", func(t *testing.T) {
		dir, one, two := setup(t)
		denyListing(t)
		_ = removeAddedSpans(dir, []*stagedSpan{one})
		kept(t, dir, two, "two")
	})
	t.Run("another broadcast's footage beside it", func(t *testing.T) {
		dir, one, two := setup(t)
		two.StreamStart = "2020-01-01T00:00:00Z"
		if err := two.save(); err != nil {
			t.Fatal(err)
		}
		if err := removeAddedSpans(dir, []*stagedSpan{one}); err != nil {
			t.Fatal(err)
		}
		kept(t, dir, two, "two")
	})
	t.Run("interrupted after the mark", func(t *testing.T) {
		dir, one, two := setup(t)
		orig := removeGapEntry
		t.Cleanup(func() { removeGapEntry = orig })
		removeGapEntry = func(path string) error {
			if s, err := readSpanRecord(one.dir); err != nil || !s.Added {
				t.Errorf("%s was removed before its span was marked (%v)", path, err)
			}
			return errors.New("held open")
		}
		if err := removeAddedSpans(dir, []*stagedSpan{one}); err == nil {
			t.Error("a failed removal reported no error")
		}
		removeGapEntry = orig
		if !exists(filepath.Join(one.dir, gapMediaFile)) {
			t.Fatal("the fixture did not interrupt the removal")
		}
		if got := readStagedSpans(dir, stagedStart); len(got.Spans) != 1 || got.Spans[0].dir != two.dir || len(got.Unread) != 0 {
			t.Errorf("pending = %+v, want the other span alone", got)
		}
		kept(t, dir, two, "two")
		// With the other span added too, the marked leftover keeps nothing.
		if err := removeAddedSpans(dir, []*stagedSpan{two}); err != nil || exists(filepath.Join(dir, gapFillDir)) {
			t.Errorf("err %v, gapfill/ left: %v", err, exists(filepath.Join(dir, gapFillDir)))
		}
	})
	t.Run("the mark cannot be written", func(t *testing.T) {
		dir, one, two := setup(t)
		one.Duration = math.NaN() // JSON has no NaN, so the record cannot be saved
		if err := removeAddedSpans(dir, []*stagedSpan{one, two}); err == nil {
			t.Error("a failed mark reported no error")
		}
		kept(t, dir, one, "one")
		if one.Added || exists(two.dir) {
			t.Errorf("failed span marked: %v; the other span left: %v", one.Added, exists(two.dir))
		}
	})
}

// TestGapRemovalCutShort: the done marker is on disk before the directory is
// emptied and goes last, and a span staged after such a removal starts clean,
// since the old marker would leave it unprotected.
//
// Mutants: empty gapfill/ before the marker is written; remove the marker with
// the rest; createStagedSpan leaving an old marker (the new span is not
// footage).
func TestGapRemovalCutShort(t *testing.T) {
	dir := t.TempDir()
	one := stageSpan(t, dir, stagedSpan{Span: lostSpan(1_000, 9_000)}, "one")
	plan := filepath.Join(dir, gapFillDir, "plan.json")
	writeFixtureFile(t, plan, "{}")
	orig := removeGapEntry
	t.Cleanup(func() { removeGapEntry = orig })
	removeGapEntry = func(path string) error {
		if path != plan {
			return orig(path)
		}
		if !gapFillDone(dir) {
			t.Error("the plan was removed before the marker was written")
		}
		return errors.New("held open")
	}
	if err := removeAddedSpans(dir, []*stagedSpan{one}); err == nil {
		t.Fatal("a failed removal reported no error")
	}
	removeGapEntry = orig
	if !gapFillDone(dir) || stagedGapFootage(dir) {
		t.Error("a removal cut short reads as footage still to add")
	}
	fresh := stageSpan(t, dir, stagedSpan{Span: lostSpan(21_000, 29_000)}, "three")
	if got := readStagedSpans(dir, stagedStart).Spans; !stagedGapFootage(dir) || len(got) != 1 || got[0].Span != fresh.Span {
		t.Errorf("after an old marker: footage %v, spans %+v; want the new span alone", stagedGapFootage(dir), got)
	}
}

// denyListing makes every listing of gapfill/ fail, as a sharing violation does.
func denyListing(t *testing.T) {
	t.Helper()
	orig := readGapDir
	t.Cleanup(func() { readGapDir = orig })
	readGapDir = func(string) ([]os.DirEntry, error) { return nil, os.ErrPermission }
}

// denyMediaStat makes reading the state of the media in dir fail.
func denyMediaStat(t *testing.T, dir string) {
	t.Helper()
	orig := statGapMedia
	t.Cleanup(func() { statGapMedia = orig })
	statGapMedia = func(path string) (os.FileInfo, error) {
		if filepath.Dir(path) == dir {
			return nil, os.ErrPermission
		}
		return orig(path)
	}
}

// TestCleanupKeepsOnlyTheGapFootage: a Finished job's staging is cut down to
// the footage still to be added, and nothing another keep holds is touched.
//
// Mutants: drop the keep (gapfill/ is deleted); skip the prune (raw media
// stays); prune inside gapfill/; keep chat always or never; move the keep
// ahead of a media keep, or prune with an incomplete tail (that case's media
// is deleted); drop the Finished test (the failed job's staging is kept);
// treat an unreadable record as no footage.
func TestCleanupKeepsOnlyTheGapFootage(t *testing.T) {
	const raw = "\x00\x00\x00\x18ftypdash"
	for _, tc := range []struct {
		name   string
		status database.JobStatus
		chat   database.ChatStatus
		tail   bool
		torn   bool
		done   bool
		extra  []string // files beside the raw media
		split  bool     // part 0 is recorded
		muxGap bool     // a mux could not carry video.ts whole
		kept   []string // what must be left, gapfill/ aside
		gone   []string
		noDir  bool
	}{
		{name: "finished", gone: []string{"video.ts", "chat.json", "seg_0"}, extra: []string{"seg_0/video.ts"}, split: true},
		{name: "unreadable record", torn: true, gone: []string{"video.ts", "chat.json"}},
		{name: "chat incomplete", chat: database.ChatIncomplete, kept: []string{"chat.json", "seg_0/chat.json"},
			extra: []string{"seg_0/video.ts", "seg_0/chat.json"}, split: true, gone: []string{"video.ts", "seg_0/video.ts"}},
		{name: "tail incomplete", tail: true, kept: []string{"video.ts", "chat.json"}},
		{name: "an unmuxed part", extra: []string{"seg_1/video.ts"}, split: true, kept: []string{"video.ts", "seg_1/video.ts", "chat.json"}},
		{name: "a set-aside recording", extra: []string{"video.ts.restart-1700000000"}, kept: []string{"video.ts", "video.ts.restart-1700000000"}},
		{name: "an unused root recording", extra: []string{"video.mp4"}, split: true, kept: []string{"video.ts", "video.mp4"}},
		{name: "a recording a mux could not carry whole", muxGap: true, kept: []string{"video.ts", "chat.json"}},
		{name: "already added", done: true, noDir: true},
		{name: "failed job", status: database.StatusError, noDir: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, db := testWorkerSetup(t)
			const id = "j-gapkeep"
			staging, _ := muxFixtureJob(t, w, db, id)
			if tc.status == "" {
				tc.status = database.StatusFinished
			}
			db.UpdateJobFields(id, map[string]any{"status": tc.status, "chat_status": tc.chat, "incomplete_tail": tc.tail})
			writeFixtureFile(t, filepath.Join(staging, "video.ts"), raw)
			writeFixtureFile(t, filepath.Join(staging, "chat.json"), "[]")
			for _, n := range tc.extra {
				writeFixtureFile(t, filepath.Join(staging, filepath.FromSlash(n)), raw)
			}
			if tc.split {
				if err := db.AddSegment(&database.Segment{JobID: id, SegmentIndex: 0, Filename: "x - part1.mp4"}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.muxGap {
				if err := writeMuxGapRecord(filepath.Join(staging, "video.ts"), muxGapRecord{Size: int64(len(raw)), Dropped: []string{"bytes 1-2"}}); err != nil {
					t.Fatal(err)
				}
			}
			sp := stageSpan(t, staging, stagedSpan{Span: lostSpan(1_000, 9_000)}, "gap footage")
			writeFixtureFile(t, filepath.Join(staging, gapFillDir, "plan.json"), "{}")
			if tc.torn {
				writeFixtureFile(t, filepath.Join(sp.dir, gapSpanFile), `{"span":`)
			}
			if tc.done {
				writeFixtureFile(t, filepath.Join(staging, gapFillDir, gapDoneFile), "")
			}

			w.cleanupStagingAfterMux(id, staging)

			if tc.noDir {
				if _, err := os.Stat(staging); !os.IsNotExist(err) {
					t.Fatalf("staging is still there (%v)", err)
				}
				return
			}
			if b, err := os.ReadFile(filepath.Join(sp.dir, gapMediaFile)); err != nil || string(b) != "gap footage" {
				t.Errorf("the gap footage reads %q (%v)", b, err)
			}
			for _, n := range []string{"plan.json", "1/" + gapSpanFile} {
				if !fileExists(filepath.Join(staging, gapFillDir, filepath.FromSlash(n))) {
					t.Errorf("gapfill/%s was deleted", n)
				}
			}
			for _, n := range tc.kept {
				if !fileExists(filepath.Join(staging, filepath.FromSlash(n))) {
					t.Errorf("%s was deleted", n)
				}
			}
			for _, n := range tc.gone {
				if _, err := os.Stat(filepath.Join(staging, filepath.FromSlash(n))); !os.IsNotExist(err) {
					t.Errorf("%s is still there", n)
				}
			}
		})
	}
}

// TestCleanupNamesTheGapFootageFolder: the line the cleanup leaves in the log
// names the folder, the only account of it until the footage is added. With an
// incomplete tail the operator is told of that too, since Resume needs it.
//
// Mutants: name the staging directory instead; drop the tail's Warn, or log it
// for every gap keep.
func TestCleanupNamesTheGapFootageFolder(t *testing.T) {
	for _, tail := range []bool{false, true} {
		w, db, log, base := bootSweepWorker(t)
		if _, err := db.AddJob(&database.Job{ID: "j-gaplog", VideoID: "j-gaplog", Status: database.StatusFinished}); err != nil {
			t.Fatal(err)
		}
		db.UpdateJobFields("j-gaplog", map[string]any{"incomplete_tail": tail})
		staging := filepath.Join(base, "j-gaplog")
		stageSpan(t, staging, stagedSpan{Span: lostSpan(1_000, 9_000)}, "gap footage")
		w.cleanupStagingAfterMux("j-gaplog", staging)
		logged := func(text, path string) bool {
			return slices.ContainsFunc(log.lines, func(line []any) bool {
				msg, _ := line[0].(string)
				return strings.Contains(msg, text) && slices.Contains(line, any(path))
			})
		}
		if !logged("waiting to be added", filepath.Join(staging, gapFillDir)) {
			t.Errorf("tail %v: no line names the folder: %v", tail, log.lines)
		}
		if got := logged("recording tail incomplete", staging); got != tail {
			t.Errorf("tail %v: incomplete-tail line logged = %v", tail, got)
		}
	}
}

// TestClearedTailStagingSaysGapFootagePruned: the end-of-stream tail pass says
// the directory was pruned, as it does for an incomplete chat.
//
// Mutant: drop the case ("kept" is logged for a directory just emptied of its
// recording).
func TestClearedTailStagingSaysGapFootagePruned(t *testing.T) {
	w, db, _, base := bootSweepWorker(t)
	if _, err := db.AddJob(&database.Job{ID: "j-gaptail", VideoID: "j-gaptail", Status: database.StatusFinished}); err != nil {
		t.Fatal(err)
	}
	staging := filepath.Join(base, "j-gaptail")
	stageSpan(t, staging, stagedSpan{Span: lostSpan(1_000, 9_000)}, "gap footage")
	writeFixtureFile(t, filepath.Join(staging, "video.ts"), "raw")
	got := w.cleanClearedTailStaging("j-gaptail", staging)
	if !strings.HasPrefix(got, "pruned to the Twitch gap footage") || fileExists(filepath.Join(staging, "video.ts")) {
		t.Errorf("cleanClearedTailStaging = %q", got)
	}
}

// TestOrphanSweepKeepsGapFootage: the orphan list leaves out a Finished job's
// staging while it holds gap footage, however old, and a delete of it is
// refused. Once the footage is added the directory is listed again.
//
// Mutants: expires() true for the keep (the aged row is listed); drop the
// keep.
func TestOrphanSweepKeepsGapFootage(t *testing.T) {
	_, db, _, base := bootSweepWorker(t)
	cfg := &config.MoomboxConfig{Downloader: config.DownloaderConfig{
		IncompleteStagingExpiryDays: config.FlexDuration{Value: 1e-9},
	}}
	cfg.Paths.StagingDirectory, cfg.Paths.OutputDirectory = base, t.TempDir()
	if _, err := db.AddJob(&database.Job{ID: "j-gaporphan", VideoID: "j-gaporphan", Status: database.StatusFinished,
		ChatStatus: database.ChatIncomplete}); err != nil {
		t.Fatal(err)
	}
	staging := filepath.Join(base, "j-gaporphan")
	stageSpan(t, staging, stagedSpan{Span: lostSpan(1_000, 9_000)}, "gap footage")
	listed := func() bool {
		t.Helper()
		entries, err := ScanOrphanedFiles(db, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(entries, func(e OrphanedEntry) bool { return e.JobID == "j-gaporphan" })
	}
	if listed() {
		t.Error("staging with gap footage is listed as an orphan")
	}
	var refused *NotOrphanError
	if err := DeleteOrphanedFile(staging, db, cfg); !errors.As(err, &refused) || !stagedGapFootage(staging) {
		t.Errorf("deleting it was not refused: %v", err)
	}
	writeFixtureFile(t, filepath.Join(staging, gapFillDir, gapDoneFile), "")
	if !listed() {
		t.Error("staging whose footage was added is not listed")
	}
}
