package database

import (
	"path/filepath"
	"testing"
)

// TestGapFillRows is the v25 table's accessors: a save replaces the job's
// row, DueGapFills returns only the rows due by then (soonest first), and a
// delete removes it.
//
// Mutants: the upsert a plain INSERT (the second save fails); the due filter
// dropped (the later row returned early).
func TestGapFillRows(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.SaveGapFill(GapFill{JobID: "a", Plan: "{}", NextCheckAt: "2026-10-01T12:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveGapFill(GapFill{JobID: "a", Plan: `{"x":1}`, NextCheckAt: "2026-10-01T11:00:00Z"}); err != nil {
		t.Fatalf("second save: %v", err)
	}
	if err := db.SaveGapFill(GapFill{JobID: "b", Plan: "{}", NextCheckAt: "2026-10-02T00:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	due, err := db.DueGapFills("2026-10-01T12:00:00Z")
	if err != nil || len(due) != 1 || due[0].JobID != "a" || due[0].Plan != `{"x":1}` {
		t.Fatalf("due = %+v, %v; want only a, as last saved", due, err)
	}
	if err := db.DeleteGapFill("a"); err != nil {
		t.Fatal(err)
	}
	if g, _ := db.GetGapFill("a"); g != nil {
		t.Errorf("a = %+v after delete", g)
	}
	if g, _ := db.GetGapFill("b"); g == nil {
		t.Error("b is gone")
	}
}

// TestReplaceJobSegmentsIf: the gap-fill commit's guarded replace writes the
// rows only while the job's status is still the one expected, and writes
// nothing for a row that moved on or is gone.
//
// Mutant: the status check dropped (the Downloading row's parts replaced).
func TestReplaceJobSegmentsIf(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.AddJob(&Job{ID: "j", VideoID: "j", Platform: "twitch", Status: StatusFinished}); err != nil {
		t.Fatal(err)
	}
	segs := []Segment{{SegmentIndex: 0, Filename: "a.mp4", FilePath: "/x/a.mp4"}, {SegmentIndex: 1, Filename: "b.mp4", FilePath: "/x/b.mp4"}}
	if ok, err := db.ReplaceJobSegmentsIf("j", StatusFinished, segs); err != nil || !ok {
		t.Fatalf("Finished row: applied %v, err %v", ok, err)
	}
	if got, _ := db.GetSegments("j"); len(got) != 2 {
		t.Fatalf("segments %+v, want two", got)
	}
	db.UpdateJobFields("j", map[string]any{"status": StatusDownloading})
	if ok, err := db.ReplaceJobSegmentsIf("j", StatusFinished, segs[:1]); err != nil || ok {
		t.Errorf("moved row: applied %v, err %v; want not applied", ok, err)
	}
	if got, _ := db.GetSegments("j"); len(got) != 2 {
		t.Errorf("the moved row's segments were replaced: %+v", got)
	}
	if ok, err := db.ReplaceJobSegmentsIf("gone", StatusFinished, segs); err != nil || ok {
		t.Errorf("missing row: applied %v, err %v; want not applied", ok, err)
	}
}

// TestReplaceJobSegmentsWithGapFillIf: the plan is written with the parts, in
// the one transaction: an applied replace writes it over the row's plan (its
// next look untouched), a refused one writes neither, and a job with no row
// gets none.
//
// Mutants: the plan written outside the status check (the refused replace
// changes it); an upsert in place of the update (a row is made for k).
func TestReplaceJobSegmentsWithGapFillIf(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, id := range []string{"j", "k"} {
		if _, err := db.AddJob(&Job{ID: id, VideoID: id, Platform: "twitch", Status: StatusFinished}); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.SaveGapFill(GapFill{JobID: "j", Plan: "{}", NextCheckAt: "2026-10-01T12:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	segs := []Segment{{SegmentIndex: 0, Filename: "a.mp4", FilePath: "/x/a.mp4"}}
	if ok, err := db.ReplaceJobSegmentsWithGapFillIf("j", StatusFinished, segs, `{"commit":1}`); err != nil || !ok {
		t.Fatalf("applied %v, err %v", ok, err)
	}
	if g, _ := db.GetGapFill("j"); g == nil || g.Plan != `{"commit":1}` || g.NextCheckAt != "2026-10-01T12:00:00Z" {
		t.Errorf("row %+v, want the plan written and the next look kept", g)
	}
	db.UpdateJobFields("j", map[string]any{"status": StatusDownloading})
	if ok, _ := db.ReplaceJobSegmentsWithGapFillIf("j", StatusFinished, segs, `{"commit":2}`); ok {
		t.Error("a moved row's replace applied")
	}
	if g, _ := db.GetGapFill("j"); g == nil || g.Plan != `{"commit":1}` {
		t.Errorf("row %+v after a refused replace, want it unchanged", g)
	}
	if ok, err := db.ReplaceJobSegmentsWithGapFillIf("k", StatusFinished, segs, `{"commit":1}`); err != nil || !ok {
		t.Fatalf("k: applied %v, err %v", ok, err)
	}
	if g, _ := db.GetGapFill("k"); g != nil {
		t.Errorf("a row was made for k: %+v", g)
	}
}
