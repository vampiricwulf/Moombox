package worker

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/engine"
)

const fetchPlaylistURL = "https://vod.example/chunked/index-dvr.m3u8"

// fetchRig is a staged span over the fixture's six 10 s segments (the third
// muted), VOD range 0 to toSec.
func fetchRig(t *testing.T, toSec float64) (*gapFillFixture, *stagedSpan, *vodPlaylist) {
	t.Helper()
	f := newGapFillFixture(t)
	s, err := createStagedSpan(t.TempDir(), stagedSpan{Span: lostSpan(0, int64(toSec*1000)), StreamStart: stagedStart,
		VodID: "555", Variant: "chunked", VodFromSec: 0, VodToSec: toSec})
	if err != nil {
		t.Fatal(err)
	}
	pl, err := f.filler.loadVodPlaylist(context.Background(), fetchPlaylistURL)
	if err != nil {
		t.Fatal(err)
	}
	return f, s, pl
}

func stagedMedia(t *testing.T, s *stagedSpan) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(s.dir, gapMediaFile))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

func savedSpan(t *testing.T, s *stagedSpan) *stagedSpan {
	t.Helper()
	r, err := readSpanRecord(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestFetchSpanResumesWhereItStopped: a stop between segments leaves a record
// the next call continues from.
//
// Mutants: continue from the span's start (segment 0 fetched again, media
// doubled); continue from NextSec rounded up (segment 2 skipped); Muted not
// kept in the record; Complete not set after the last segment.
func TestFetchSpanResumesWhereItStopped(t *testing.T) {
	f, s, pl := fetchRig(t, 30)
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	err := f.filler.fetchSpan(ctx, s, pl, spanFetchOpts{Wait: func(context.Context) bool {
		if calls++; calls == 3 {
			cancel()
			return false
		}
		return true
	}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want canceled", err)
	}
	if r := savedSpan(t, s); r.NextSec != 20 || r.Complete || stagedMedia(t, s) != "[v0][v1]" {
		t.Fatalf("after the stop: %+v, media %q", r, stagedMedia(t, s))
	}

	// A new look at the record, as after a restart.
	s = savedSpan(t, s)
	before := f.fetched
	if err := f.filler.fetchSpan(context.Background(), s, pl, spanFetchOpts{}); err != nil {
		t.Fatal(err)
	}
	if got := f.fetched - before; got != 1 {
		t.Errorf("fetched %d URLs on resume, want 1", got)
	}
	r := savedSpan(t, s)
	if got := stagedMedia(t, s); got != "[v0][v1][v2]" || !r.Complete || r.Muted != 1 || r.Duration != 30 || r.NextSec != 30 {
		t.Errorf("media %q, record %+v", got, r)
	}
}

// TestEarlyFetchStopsAtARefusedSegment: an early fetch skips nothing.
//
// Mutants: skip the refused segment as the after-stream fill does (media
// gains [v2], NextSec passes it); no refresh before the refusal counts, or
// more than one; mark the span complete when stopped.
func TestEarlyFetchStopsAtARefusedSegment(t *testing.T) {
	f, s, pl := fetchRig(t, 30)
	f.refuse = map[string]bool{"https://vod.example/chunked/1.ts": true}
	refreshes := 0
	err := f.filler.fetchSpan(context.Background(), s, pl, spanFetchOpts{Early: true,
		Refresh: func(ctx context.Context) (*vodPlaylist, error) {
			refreshes++
			return f.filler.loadVodPlaylist(ctx, fetchPlaylistURL)
		}})
	if !errors.Is(err, errSpanStopped) {
		t.Fatalf("err = %v, want errSpanStopped", err)
	}
	r := savedSpan(t, s)
	if refreshes != 1 || stagedMedia(t, s) != "[v0]" || r.NextSec != 10 || r.Complete || r.RefusedSec != 0 {
		t.Errorf("refreshes %d, media %q, record %+v", refreshes, stagedMedia(t, s), r)
	}
}

// TestRefusalIsAnsweredByTheFreshPlaylist: the segment is tried again from
// the refreshed playlist, and the refusal does not count when that serves it.
//
// Mutants: retry the old URL after the refresh; ignore the refreshed
// playlist's segments.
func TestRefusalIsAnsweredByTheFreshPlaylist(t *testing.T) {
	f, s, pl := fetchRig(t, 20)
	f.refuse = map[string]bool{"https://vod.example/chunked/1.ts": true}
	f.served["https://vod.example/fresh/1.ts"] = []byte("[fresh1]")
	err := f.filler.fetchSpan(context.Background(), s, pl, spanFetchOpts{Early: true,
		Refresh: func(context.Context) (*vodPlaylist, error) {
			segs := []engine.HlsSegment{{Duration: 10, URL: "https://vod.example/chunked/0.ts"}, {Duration: 10, URL: "https://vod.example/fresh/1.ts"}}
			return &vodPlaylist{Segs: segs, Offsets: vodSegmentOffsets(segs), EndList: true}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	if got := stagedMedia(t, s); got != "[v0][fresh1]" || !savedSpan(t, s).Complete {
		t.Errorf("media %q", got)
	}
}

// TestAfterStreamFetchSkipsARefusedSegment: reading a final VOD, a refused
// segment is left out and counted.
//
// Mutants: stop at the refusal; RefusedSec not recorded; the skipped segment
// not passed (NextSec stays, the span never completes); a span whose every
// segment was refused marked complete.
func TestAfterStreamFetchSkipsARefusedSegment(t *testing.T) {
	f, s, pl := fetchRig(t, 30)
	f.refuse = map[string]bool{"https://vod.example/chunked/1.ts": true}
	if err := f.filler.fetchSpan(context.Background(), s, pl, spanFetchOpts{}); err != nil {
		t.Fatal(err)
	}
	r := savedSpan(t, s)
	if stagedMedia(t, s) != "[v0][v2]" || r.RefusedSec != 10 || !r.Complete || r.Duration != 20 {
		t.Errorf("media %q, record %+v", stagedMedia(t, s), r)
	}

	f, s, pl = fetchRig(t, 10)
	f.refuse = map[string]bool{"https://vod.example/chunked/0.ts": true}
	if err := f.filler.fetchSpan(context.Background(), s, pl, spanFetchOpts{}); !errors.Is(err, errSpanRefused) || savedSpan(t, s).Complete {
		t.Errorf("all refused: err %v, complete %v", err, savedSpan(t, s).Complete)
	}
}

// TestFetchSpanKeepsWhatItHadOnAnOrdinaryError: a transport error is no
// refusal, in either mode.
//
// Mutants: treat a non-refusal error as a refusal (errSpanStopped, or a skip);
// call Refresh for it.
func TestFetchSpanKeepsWhatItHadOnAnOrdinaryError(t *testing.T) {
	for _, early := range []bool{true, false} {
		f, s, pl := fetchRig(t, 30)
		f.failURL = "https://vod.example/chunked/1.ts"
		refreshed := false
		err := f.filler.fetchSpan(context.Background(), s, pl, spanFetchOpts{Early: early,
			Refresh: func(context.Context) (*vodPlaylist, error) { refreshed = true; return nil, nil }})
		if err == nil || errors.Is(err, errSpanStopped) || refreshed {
			t.Errorf("early=%v: err %v, refreshed %v", early, err, refreshed)
		}
		if r := savedSpan(t, s); stagedMedia(t, s) != "[v0]" || r.NextSec != 10 || r.RefusedSec != 0 {
			t.Errorf("early=%v: media %q, record %+v", early, stagedMedia(t, s), r)
		}
	}
}

// TestFetchSpanWriteFailureKeepsWhatItHad: a failed write leaves the record
// vouching for the media it had.
//
// Mutants: bump the record before the write; save the record after a failed
// append.
func TestFetchSpanWriteFailureKeepsWhatItHad(t *testing.T) {
	f, s, pl := fetchRig(t, 30)
	calls := 0
	err := f.filler.fetchSpan(context.Background(), s, pl, spanFetchOpts{Wait: func(context.Context) bool {
		if calls++; calls == 2 {
			media := filepath.Join(s.dir, gapMediaFile)
			if err := os.Remove(media); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(media, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		return true
	}})
	if err == nil {
		t.Fatal("no error")
	}
	r := savedSpan(t, s)
	if r.Bytes != int64(len("[v0]")) || r.NextSec != 10 || r.Muted != 0 || r.Duration != 10 || s.Bytes != r.Bytes {
		t.Errorf("record %+v, in memory bytes %d", r, s.Bytes)
	}
}

// TestFetchSpanWritesTheInitOnceAndAgainWhenItChanges: an fMP4 init leads the
// first segment and each change of init; a resume does not repeat it.
//
// Mutants: init before every segment; init never written; init not written
// after MapURI changes; MapURI not kept (the resume writes it again).
func TestFetchSpanWritesTheInitOnceAndAgainWhenItChanges(t *testing.T) {
	f, s, _ := fetchRig(t, 40)
	f.served["https://vod.example/i1.mp4"] = []byte("<i1>")
	f.served["https://vod.example/i2.mp4"] = []byte("<i2>")
	f.served["https://vod.example/c/a.ts"] = []byte("[a]")
	f.served["https://vod.example/c/b.ts"] = []byte("[b]")
	f.served["https://vod.example/c/c.ts"] = []byte("[c]")
	f.served["https://vod.example/c/d.ts"] = []byte("[d]")
	i1, i2 := "https://vod.example/i1.mp4", "https://vod.example/i2.mp4"
	segs := []engine.HlsSegment{
		{Duration: 10, URL: "https://vod.example/c/a.ts", MapURI: i1},
		{Duration: 10, URL: "https://vod.example/c/b.ts", MapURI: i1},
		{Duration: 10, URL: "https://vod.example/c/c.ts", MapURI: i2},
		{Duration: 10, URL: "https://vod.example/c/d.ts", MapURI: i2},
	}
	pl := &vodPlaylist{Segs: segs, Offsets: vodSegmentOffsets(segs), EndList: true}
	calls := 0
	_ = f.filler.fetchSpan(context.Background(), s, pl, spanFetchOpts{Wait: func(context.Context) bool { calls++; return calls != 2 }})
	s = savedSpan(t, s)
	if err := f.filler.fetchSpan(context.Background(), s, pl, spanFetchOpts{}); err != nil {
		t.Fatal(err)
	}
	if got, want := stagedMedia(t, s), "<i1>[a][b]<i2>[c][d]"; got != want {
		t.Errorf("media %q, want %q", got, want)
	}
}

// TestFetchSpanOnAGrowingPlaylist: a playlist that stops short of the span's
// end is taken as far as it goes, without completing the span; a final one
// completes it at its last segment.
//
// Mutants: complete on a playlist without ENDLIST; no ENDLIST treated as an
// error; a final playlist short of the range never completes.
func TestFetchSpanOnAGrowingPlaylist(t *testing.T) {
	f, s, _ := fetchRig(t, 100)
	f.endList = false
	pl, err := f.filler.loadVodPlaylist(context.Background(), fetchPlaylistURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.filler.fetchSpan(context.Background(), s, pl, spanFetchOpts{}); err != nil {
		t.Fatal(err)
	}
	if r := savedSpan(t, s); r.Complete || r.NextSec != 60 {
		t.Errorf("growing: %+v", r)
	}
	f.endList = true
	if pl, err = f.filler.loadVodPlaylist(context.Background(), fetchPlaylistURL); err != nil {
		t.Fatal(err)
	}
	if err := f.filler.fetchSpan(context.Background(), s, pl, spanFetchOpts{}); err != nil {
		t.Fatal(err)
	}
	if r := savedSpan(t, s); !r.Complete {
		t.Errorf("final: %+v", r)
	}
}

// TestLoadVodPlaylistErrors: an empty playlist and a failed read are errors
// that name no URL.
//
// Mutants: an empty playlist returned as a playlist; the URL left in the text.
func TestLoadVodPlaylistErrors(t *testing.T) {
	f := newGapFillFixture(t)
	f.filler.fetch = func(context.Context, string) ([]byte, error) { return []byte("#EXTM3U\n"), nil }
	if _, err := f.filler.loadVodPlaylist(context.Background(), fetchPlaylistURL); err == nil || !strings.Contains(err.Error(), "is empty") {
		t.Errorf("empty: %v", err)
	}
	f.filler.fetch = func(context.Context, string) ([]byte, error) {
		return nil, &httpError{StatusCode: http.StatusInternalServerError}
	}
	f.filler.pause = func(context.Context, time.Duration) bool { return false }
	if _, err := f.filler.loadVodPlaylist(context.Background(), fetchPlaylistURL); err == nil || strings.Contains(err.Error(), "https://") {
		t.Errorf("read: %v", err)
	}
}

// TestFetchSpanSaveFailureLeavesMemoryAsTheDiskIs: when the record cannot be
// saved after a segment was appended, the span in memory still matches the
// record on disk, so the next try cuts the stray bytes off.
//
// Mutant: leave Bytes (or NextSec) advanced after a failed save.
func TestFetchSpanSaveFailureLeavesMemoryAsTheDiskIs(t *testing.T) {
	f, s, pl := fetchRig(t, 30)
	calls := 0
	err := f.filler.fetchSpan(context.Background(), s, pl, spanFetchOpts{Wait: func(context.Context) bool {
		if calls++; calls == 2 {
			rec := filepath.Join(s.dir, gapSpanFile)
			if err := os.Remove(rec); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(rec, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		return true
	}})
	if err == nil {
		t.Fatal("no error")
	}
	if s.Bytes != int64(len("[v0]")) || s.NextSec != 10 || s.Duration != 10 {
		t.Errorf("in memory: bytes %d, next %v, duration %v", s.Bytes, s.NextSec, s.Duration)
	}
}
