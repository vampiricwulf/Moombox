//go:build forced403

package engine

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// rearmForced403 puts forced403 back to where it is when a program starts. The tests
// here share it, so none of them runs beside another.
func rearmForced403() { forced = forcedCount{} }

// A capture has two downloaders, for video and audio, and only one of them meets the
// 403. A playlist is no segment, and one that was refused anyway is not served: neither
// counts.
func TestForced403IsThe300thServedSegment(t *testing.T) {
	rearmForced403()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/unavailable" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if head := r.URL.Query().Get("head"); head != "" {
			w.Header().Set("X-Head-Seqnum", head)
		}
		fmt.Fprint(w, "media")
	}))
	defer srv.Close()
	opts := DownloaderOptions{BaseURL: srv.URL + "/playlist", IsHls: true, PoToken: "token", OutputFile: "x"}
	video, audio := NewSegmentDownloader(opts), NewSegmentDownloader(opts)
	for i := 1; i <= 301; i++ {
		for _, d := range []*SegmentDownloader{video, audio} {
			if data, status, err := d.fetchSegment(t.Context(), srv.URL+"/playlist"); status != 200 || err != nil {
				t.Fatalf("a playlist before segment %d gives %q, %d, %v", i, data, status, err)
			}
			if _, status, _ := d.fetchSegment(t.Context(), srv.URL+"/unavailable"); status != 503 {
				t.Fatalf("an unavailable segment before segment %d gives %d", i, status)
			}
			data, status, err := d.fetchSegment(t.Context(), fmt.Sprint(srv.URL, "/segment?head=", i))
			if d == audio || i != 300 {
				if string(data) != "media" || status != 200 || err != nil {
					t.Fatalf("segment %d gives %q, %d, %v (audio: %v)", i, data, status, err, d == audio)
				}
				continue
			}
			// The media must not be the server's reason: there are reasons after which
			// the downloader does something else (is403LikelyCipher).
			if data != nil || status != 403 || err == nil || err.Error() != "HTTP 403" {
				t.Errorf("segment 300 gives %q, %d, %v, want only HTTP 403", data, status, err)
			}
			if known, served := d.headSeq.Load(), d.servedHeadSeq.Load(); known != 300 || served != 299 {
				t.Errorf("after that the head is known to be %d and served up to %d, want 300 and 299", known, served)
			}
		}
	}
}

// closeNoted is a body that knows whether it was closed.
type closeNoted struct {
	io.Reader
	closed bool
}

func (b *closeNoted) Close() error { b.closed = true; return nil }

func TestForced403ClosesWhatWasServed(t *testing.T) {
	rearmForced403()
	d := NewSegmentDownloader(DownloaderOptions{BaseURL: "http://host/v?x=1", OutputFile: "x"})
	for i := 1; i <= 900; i++ {
		body := &closeNoted{Reader: strings.NewReader("media")}
		resp := &http.Response{StatusCode: http.StatusOK, Body: body}
		d.forced403("http://host/v?x=1&sq=1", resp)
		left, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if i != 300 && (body.closed || string(left) != "media") {
			t.Fatalf("answer %d is closed: %v, and holds %q, want it untouched", i, body.closed, left)
		}
		if i == 300 && (!body.closed || len(left) != 0) {
			t.Errorf("the refused answer is closed: %v, and still holds %q", body.closed, left)
		}
	}
}

// capture records a stream of count segments, whose head is ahead segments in front of
// the one that is asked for. The server serves whatever segment it is asked for. capture
// returns the path of each request, by segment.
func capture(t *testing.T, count, ahead int, refresh func(base string) (string, string)) [][]string {
	t.Helper()
	rearmForced403()
	var mu sync.Mutex
	head := ahead
	requests := make([][]string, count)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seq, err := strconv.Atoi(r.URL.Query().Get("sq"))
		mu.Lock()
		defer mu.Unlock()
		if err != nil || seq >= count { // that is how a downloader asks for the head
			w.Header().Set("X-Head-Seqnum", strconv.Itoa(head))
			w.WriteHeader(http.StatusNotFound)
			return
		}
		head = min(max(head, seq+ahead), count-1)
		w.Header().Set("X-Head-Seqnum", strconv.Itoa(head))
		requests[seq] = append(requests[seq], r.URL.Path)
		fmt.Fprintf(w, "seg-%05d;", seq)
	}))
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "v")
	d := NewSegmentDownloader(DownloaderOptions{
		BaseURL:             srv.URL + "/first?id=forced.1&itag=140",
		OutputFile:          out,
		EndSeq:              count - 1,
		OnCredentialRefresh: func() (string, string) { return refresh(srv.URL) },
	})
	d.delays = fastDelays()
	if err := d.Start(t.Context()); err != nil {
		t.Fatalf("Start = %v, want the whole recording", err)
	}
	wantSegments(t, out, 0, count-1)
	return requests
}

// At the live edge a single refusal is no reason for a new link: the segment may just
// not be there yet. The downloader asks again.
func TestACaptureAtTheEdgeGoesOnAfterForced403(t *testing.T) {
	requests := capture(t, 320, 2, func(string) (string, string) {
		t.Error("the downloader wants a new link")
		return "", ""
	})
	for seq, got := range requests {
		want := 1
		if seq == 299 {
			want = 2
		}
		if len(got) != want {
			t.Errorf("segment %d was asked for %d times, want %d", seq, len(got), want)
		}
	}
}

// Behind the edge the segment is known to be there. So a refusal means that the link is
// good no more.
func TestACaptureThatCatchesUpGetsANewLinkAfterForced403(t *testing.T) {
	links := 0
	requests := capture(t, 500, 100, func(base string) (string, string) {
		links++
		return base + "/second?id=forced.1&itag=140", ""
	})
	if links != 1 {
		t.Errorf("the downloader wanted a new link %d times, want once", links)
	}
	var again []int
	for seq, got := range requests {
		if slices.Equal(got, []string{"/first", "/second"}) {
			again = append(again, seq)
		} else if len(got) != 1 {
			t.Errorf("segment %d was asked for at %q", seq, got)
		}
	}
	if len(again) != 1 {
		t.Errorf("the segments %v were asked for again with the new link, want one", again)
	}
}
