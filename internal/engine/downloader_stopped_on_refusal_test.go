package engine

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
)

// A run that ends knows whether YouTube refused its link: a rebuild has to report that,
// and must not take the token that is in the refused link once more. A 403 says so, and
// for HLS a 410, too. With a 410 to a DASH segment it is the segment that is gone. What
// counts is the last answer, whichever way the run ended: handed back while the stream
// is live, given up while nobody can say whether it is, or waited out to the end. A
// quality that was lost for another reason is no refusal, nor is one that has passed, and
// a second run that asks for nothing has nothing to say.
//
// Mutants: the 410 left out, or taken for a refusal of DASH as well; every error taken for
// one; the answer noted for the playlist alone (the DASH rows and the init segment); a
// refusal kept when other answers follow it, or from one run to the next.
func TestStoppedOnRefusal(t *testing.T) {
	live := func(context.Context) (bool, error) { return false, nil }
	nobodyKnows := func(context.Context) (bool, error) { return false, errors.New("the probe was refused") }

	// The playlist of a live stream. Its one segment needs an init segment first.
	const playlist = "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-MAP:URI=\"/init\"\n#EXTINF:1.0,\n/seg0\n"
	hls := func(playlistStatus int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/index.m3u8":
				w.WriteHeader(playlistStatus)
				_, _ = w.Write([]byte(body))
			case "/init":
				w.WriteHeader(http.StatusForbidden)
			default:
				_, _ = w.Write([]byte("[segment]"))
			}
		}
	}
	// Refused once, and then taken away.
	asked := 0
	refusedOnce := func(w http.ResponseWriter, _ *http.Request) {
		if asked++; asked == 1 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}
	// A stream that is served up to refusedHole, whose answer is always the same.
	dash := func(hole gvsAnswer) http.Handler {
		return &memGVS{head: constHead(refusedHead), answer: refusedAnswers(hole, gvsServe, refusedHead), attempts: map[int]int{}}
	}

	for _, tc := range []struct {
		name  string
		serve http.Handler
		check func(context.Context) (bool, error)
		lost  bool // the run ends with ErrQualityLost
		want  bool
	}{
		{"HLS: a refused playlist", hls(http.StatusForbidden, ""), live, true, true},
		{"HLS: a refused playlist, and nobody knows whether the stream is live", hls(http.StatusForbidden, ""), nobodyKnows, false, true},
		{"HLS: a playlist that is gone", hls(http.StatusGone, ""), live, true, true},
		{"HLS: a refused init segment", hls(http.StatusOK, playlist), live, true, true},
		{"HLS: a quality that was taken away", hls(http.StatusNotFound, ""), live, true, false},
		{"HLS: a refusal that has passed", http.HandlerFunc(refusedOnce), live, true, false},
		{"HLS: a server in trouble", hls(http.StatusServiceUnavailable, ""), live, true, false},
		{"HLS: a page instead of a playlist", hls(http.StatusOK, "<html>"), live, true, false},
		{"DASH: a refused segment", dash(gvsForbidden), live, true, true},
		{"DASH: a refused segment, and nobody knows whether the stream is live", dash(gvsForbidden), nobodyKnows, false, true},
		{"DASH: a segment that is gone", dash(gvsGone), live, true, false},
		{"DASH: a server in trouble", dash(gvsUnavailable), live, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serveEngineInMemory(t, tc.serve)
			synctest.Test(t, func(t *testing.T) {
				opts := DownloaderOptions{
					BaseURL:           gvsBase("refusal"),
					OutputFile:        filepath.Join(t.TempDir(), "video_stream"),
					InitInlineAtStart: true,
					CheckStreamStatus: tc.check,
				}
				if strings.HasPrefix(tc.name, "HLS") {
					opts.BaseURL, opts.InitInlineAtStart = inMemoryOrigin+"/index.m3u8", false
					opts.IsHls, opts.StartSeq = true, -1
				}
				d := NewSegmentDownloader(opts)
				if err := d.Start(t.Context()); errors.Is(err, ErrQualityLost) != tc.lost {
					t.Fatalf("Start = %v; want ErrQualityLost: %v", err, tc.lost)
				}
				if got := d.StoppedOnRefusal(); got != tc.want {
					t.Errorf("StoppedOnRefusal = %v, want %v", got, tc.want)
				}
				d.Cancel()
				if err := d.Start(t.Context()); err == nil {
					t.Fatal("a cancelled downloader ran again")
				}
				if d.StoppedOnRefusal() {
					t.Error("StoppedOnRefusal = true after a run that asked for nothing")
				}
			})
		})
	}
}
