//go:build forced403

package engine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A capture has two downloaders, for video and audio, and only one of them meets the
// 403. A playlist is no segment, and one that was refused anyway is not served: neither
// counts.
//
// What a capture does after a 403 is no different here from what it always does.
func TestForced403IsThe300thServedSegment(t *testing.T) {
	forced = forcedCount{} // as when a program starts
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
