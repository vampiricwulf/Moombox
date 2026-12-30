package engine

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
)

// An answer that names the token says that the player is not at fault: nobody has to learn it
// anew. The hook for a refused DASH segment is asked all the same, because the token has to go,
// and it can tell the two apart by then.
func TestRefusalNamesToken(t *testing.T) {
	for body, want := range map[string]bool{"missing_pot": true, "": false} {
		serveEngineInMemory(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(body))
		}))
		synctest.Test(t, func(t *testing.T) {
			d := NewSegmentDownloader(DownloaderOptions{BaseURL: inMemoryOrigin + "/index.m3u8", OutputFile: filepath.Join(t.TempDir(), "video.ts"), IsHls: true, StartSeq: -1})
			if err := d.Start(t.Context()); err == nil || !d.StoppedOnRefusal() {
				t.Fatalf("Start = %v, StoppedOnRefusal = %v, want a run that is refused", err, d.StoppedOnRefusal())
			}
			if got := d.RefusalNamesToken(); got != want {
				t.Errorf("after %q RefusalNamesToken = %v, want %v", body, got, want)
			}

			dash := NewSegmentDownloader(DownloaderOptions{BaseURL: inMemoryOrigin + "/videoplayback/sq/1", OutputFile: filepath.Join(t.TempDir(), "video_stream")})
			var asked []bool
			dash.OnCipherFailure = func() string {
				asked = append(asked, dash.RefusalNamesToken())
				return ""
			}
			if err := dash.Start(t.Context()); !dash.StoppedOnRefusal() {
				t.Fatalf("DASH: Start = %v, want a run that is refused", err)
			}
			if !slices.Equal(asked, []bool{want}) {
				t.Errorf("after %q the hook was asked %d times, and heard %v, want once and %v", body, len(asked), asked, want)
			}
		})
	}
}

// A run that ends knows whether YouTube refused its link: somebody has to report that,
// and nobody may take the token that is in the refused link once more. A 403 says so, and
// for HLS and a whole file a 410, too. With a 410 to a DASH segment it is the segment that
// is gone. What counts is the last answer, whichever way the run ended: handed back while
// the stream is live, given up while nobody can say whether it is, or waited out to the
// end. A quality that was lost for another reason is no refusal, nor is one that has
// passed, and a second run that asks for nothing has nothing to say.
//
// A whole file asks for another link when it is refused, twice for each piece, and whoever
// is asked has heard of the refusal. What is left to report is the one after that, or any
// if there is nobody to ask.
//
// Mutants: the 410 left out, or taken for a refusal of DASH as well; every error taken for
// one; the answer noted for the playlist alone (the DASH rows and the init segment); a
// refusal kept when other answers follow it, or from one run to the next; the answers to a
// whole file's size probe, to its chunks or to the request for all of it not noted, or each
// refusal reported twice (the row in which the refresh brings nothing).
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

	// A whole file of ten bytes, of which every answer has four at most. status is the answer
	// to a request for the piece at from by the link number n, 0 for the piece itself.
	file := func(status func(from, n int) int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			from, to := 0, 9
			ranged, _ := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to)
			n, _ := strconv.Atoi(r.URL.Query().Get("link"))
			if s := status(from, n); s != 0 {
				w.WriteHeader(s)
				return
			}
			if ranged > 0 {
				to = min(to, from+3)
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/10", from, to))
				w.WriteHeader(http.StatusPartialContent)
			}
			_, _ = w.Write([]byte("0123456789")[from : to+1])
		}
	}
	always := func(s int) http.HandlerFunc { return file(func(int, int) int { return s }) }
	inTheMiddle := file(func(from, _ int) int {
		if from < 4 {
			return 0
		}
		return http.StatusForbidden
	})
	// It does not know of pieces, so nobody learns the size, and the file is asked for whole.
	whole := func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "" {
			w.WriteHeader(http.StatusForbidden)
		}
	}
	links := func() func() (string, string) {
		n := 0
		return func() (string, string) {
			n++
			return fmt.Sprintf("%s/file?itag=137&clen=10&link=%d", inMemoryOrigin, n), ""
		}
	}
	nothing := func() func() (string, string) { return func() (string, string) { return "", "" } }

	for _, tc := range []struct {
		name  string
		serve http.Handler
		check func(context.Context) (bool, error)
		lost  bool // the run ends with ErrQualityLost
		want  bool
		renew func() func() (string, string) // makes a whole file's refresh
	}{
		{"HLS: a refused playlist", hls(http.StatusForbidden, ""), live, true, true, nil},
		{"HLS: a refused playlist, and nobody knows whether the stream is live", hls(http.StatusForbidden, ""), nobodyKnows, false, true, nil},
		{"HLS: a playlist that is gone", hls(http.StatusGone, ""), live, true, true, nil},
		{"HLS: a refused init segment", hls(http.StatusOK, playlist), live, true, true, nil},
		{"HLS: a quality that was taken away", hls(http.StatusNotFound, ""), live, true, false, nil},
		{"HLS: a refusal that has passed", http.HandlerFunc(refusedOnce), live, true, false, nil},
		{"HLS: a server in trouble", hls(http.StatusServiceUnavailable, ""), live, true, false, nil},
		{"HLS: a page instead of a playlist", hls(http.StatusOK, "<html>"), live, true, false, nil},
		{"DASH: a refused segment", dash(gvsForbidden), live, true, true, nil},
		{"DASH: a refused segment, and nobody knows whether the stream is live", dash(gvsForbidden), nobodyKnows, false, true, nil},
		{"DASH: a segment that is gone", dash(gvsGone), live, true, false, nil},
		{"DASH: a server in trouble", dash(gvsUnavailable), live, true, false, nil},
		{"file: refused with every link", always(http.StatusForbidden), nil, false, true, links},
		{"file: gone with every link", always(http.StatusGone), nil, false, true, links},
		{"file: refused, and there is no other link", always(http.StatusForbidden), nil, false, false, nothing},
		{"file: refused in the middle", inTheMiddle, nil, false, true, links},
		{"file: refused as a whole", http.HandlerFunc(whole), nil, false, true, links},
		{"file: refused once", file(func(from, n int) int {
			if from == 4 && n == 0 {
				return http.StatusForbidden
			}
			return 0
		}), nil, false, false, links},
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
				switch {
				case strings.HasPrefix(tc.name, "HLS"):
					opts.BaseURL, opts.InitInlineAtStart = inMemoryOrigin+"/index.m3u8", false
					opts.IsHls, opts.StartSeq = true, -1
				case strings.HasPrefix(tc.name, "file"):
					opts.BaseURL, opts.InitInlineAtStart, opts.IsDirectURL = inMemoryOrigin+"/file?itag=137&clen=10", false, true
					if tc.renew != nil {
						opts.OnCredentialRefresh = tc.renew()
					}
				}
				d := NewSegmentDownloader(opts)
				if err := d.Start(t.Context()); errors.Is(err, ErrQualityLost) != tc.lost {
					t.Fatalf("Start = %v; want ErrQualityLost: %v", err, tc.lost)
				}
				if got := d.StoppedOnRefusal(); got != tc.want {
					t.Errorf("StoppedOnRefusal = %v, want %v", got, tc.want)
				}
				if opts.IsDirectURL {
					return // a second run would ask for the size first, cancelled or not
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
