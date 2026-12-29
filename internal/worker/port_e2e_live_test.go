package worker

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/bgutils"
	bgembed "github.com/vampiricwulf/Moombox/internal/bgutils/embed"
	"github.com/vampiricwulf/Moombox/internal/bgutils/sidecar"
	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/config"
	"github.com/vampiricwulf/Moombox/internal/cookies"
	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/youtube"
)

// e2eLogger keeps every line a run logs, with URL queries and long opaque
// runs (tokens, signatures, visitor ids) cut, for the lines the test prints.
type e2eLogger struct {
	mu    sync.Mutex
	lines []string
}

var (
	e2eQueryRe  = regexp.MustCompile(`\?[^\s"']+`)
	e2eOpaqueRe = regexp.MustCompile(`[A-Za-z0-9_\-%=.~]{48,}`)
)

func e2eScrub(s string) string {
	s = e2eQueryRe.ReplaceAllString(s, "?<query>")
	s = e2eOpaqueRe.ReplaceAllString(s, "<opaque>")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

func (l *e2eLogger) add(level, msg string, args []any) {
	var b strings.Builder
	b.WriteString(level + " " + msg)
	for i := 0; i+1 < len(args); i += 2 {
		fmt.Fprintf(&b, " %v=%v", args[i], args[i+1])
	}
	l.mu.Lock()
	l.lines = append(l.lines, e2eScrub(b.String()))
	l.mu.Unlock()
}
func (l *e2eLogger) Debug(msg string, args ...any) { l.add("DEBUG", msg, args) }
func (l *e2eLogger) Info(msg string, args ...any)  { l.add("INFO", msg, args) }
func (l *e2eLogger) Warn(msg string, args ...any)  { l.add("WARN", msg, args) }
func (l *e2eLogger) Error(msg string, args ...any) { l.add("ERROR", msg, args) }

// matching returns the kept lines that contain any of the given fragments.
func (l *e2eLogger) matching(frags ...string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, line := range l.lines {
		for _, f := range frags {
			if strings.Contains(line, f) {
				out = append(out, line)
				break
			}
		}
	}
	return out
}

// sidecarMaker makes this test's tokens with the sidecar that the test starts for the
// signatures.
type sidecarMaker struct{ sc *sidecar.Sidecar }

func (m sidecarMaker) Mint(ctx context.Context, binding string, fresh bool) (string, error) {
	if fresh {
		res, err := m.sc.GenerateGvsPoToken(ctx, binding, "")
		return res.PoToken, err
	}
	return m.sc.GeneratePlayerPoToken(ctx, binding, "")
}
func (m sidecarMaker) LinkRefused(string, time.Time, time.Time) { m.Drop() }
func (m sidecarMaker) Drop()                                    { _ = m.sc.InvalidateIT(context.Background()) }
func (m sidecarMaker) HoldsMinter() bool                        { return false }
func (m sidecarMaker) CanStart() bool                           { return m.sc.IsHealthy() }

// TestLivePortEndToEnd runs real jobs through a download worker wired as
// cmd/moombox wires it (sidecar, PO tokens, the composite solver), in a temp
// directory of its own: a signed-in VOD, a signed-out age-restricted VOD
// (web_embedded's answer: itag 18 and an HLS master, so the HLS strategy),
// and a signed-in live capture cancelled after a while and muxed by the Mux
// action. Each must end Finished with a file ffprobe reads.
//
// Enable with MOOMBOX_LIVE_YT_PORT=1 and MOOMBOX_LIVE_YT_COOKIES (the
// runner's `port-verify` group sets both). Needs ffmpeg and ffprobe on PATH.
func TestLivePortEndToEnd(t *testing.T) {
	if os.Getenv("MOOMBOX_LIVE_YT_PORT") != "1" {
		t.Skip("set MOOMBOX_LIVE_YT_PORT=1 (the runner's port-verify group) to run real captures end to end")
	}
	cookiePath := os.Getenv("MOOMBOX_LIVE_YT_COOKIES")
	if cookiePath == "" || os.Getenv("MOOMBOX_LIVE_COOKIES_PRIVATE") != "1" {
		t.Skip("needs the runner's private cookie copy (MOOMBOX_LIVE_YT_COOKIES)")
	}
	if len(bgembed.EmbeddedNode) == 0 || len(bgembed.SidecarTarGz) == 0 {
		t.Skip("sidecar embed blobs missing")
	}
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s is not on PATH", bin)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()

	sc := sidecar.New(sidecar.Config{CacheDir: t.TempDir(), StartupTimeout: 60 * time.Second, Logger: discardLogger{}})
	if err := sc.Start(ctx); err != nil {
		t.Fatalf("sidecar Start: %v", err)
	}
	t.Cleanup(func() { _ = sc.Stop() })

	// build wires one worker the way initServices does, on jar.
	build := func(t *testing.T, jar *cookies.CookieJar) (*DownloadWorker, *database.Database, *e2eLogger, *config.MoomboxConfig) {
		t.Helper()
		log := &e2eLogger{}
		dir := t.TempDir()
		db, err := database.Open(filepath.Join(dir, "e2e.db"))
		if err != nil {
			t.Fatalf("database.Open: %v", err)
		}
		t.Cleanup(func() { db.Close() })
		cfg := config.Defaults()
		cfg.Paths.OutputDirectory = filepath.Join(dir, "output")
		cfg.Paths.StagingDirectory = filepath.Join(dir, "staging")
		cfg.Downloader.KeepAwake = false

		goja, err := cipher.NewGojaResolver(t.TempDir(), log)
		if err != nil {
			t.Fatalf("goja resolver: %v", err)
		}
		routed := cipher.NewCompositeSolver(cipher.NewSidecarSolver(sc, goja), goja)
		pot := bgutils.NewPotProvider(sidecarMaker{sc}, log)
		yt := youtube.NewService(jar, log)
		yt.PlayerAPI.SetPlayers(goja)
		yt.PlayerAPI.SetJSChallengeSolvable(routed.ChallengesSolvable)
		yt.PlayerAPI.SetPotProvider(pot)

		w := NewDownloadWorker(db, yt, cfg, log, &DownloadWorkerDeps{Solver: routed, Players: goja, PotProvider: pot})
		w.SetArchiveSlotsResolver(func(string) int { return cfg.Monitors.ArchiveSlots })
		wctx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("worker loop panicked: %v", r)
				}
			}()
			w.Start(wctx)
		}()
		t.Cleanup(func() { stop(); w.Stop(); <-done })
		return w, db, log, cfg
	}

	add := func(t *testing.T, w *DownloadWorker, db *database.Database, id string) {
		t.Helper()
		now := time.Now().UTC().Format(time.RFC3339)
		if _, err := db.AddJob(&database.Job{ID: id, VideoID: id, URL: "https://www.youtube.com/watch?v=" + id,
			Status: database.StatusUpcoming, Platform: "youtube", ManuallyAdded: true, AllowNonStream: true,
			CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatalf("AddJob: %v", err)
		}
		w.EnqueueJob(id)
	}

	// until polls the row until ok says stop or the wait runs out.
	until := func(t *testing.T, db *database.Database, id string, wait time.Duration, ok func(*database.Job) bool) *database.Job {
		t.Helper()
		deadline := time.Now().Add(wait)
		var last *database.Job
		for time.Now().Before(deadline) && ctx.Err() == nil {
			if j, err := db.GetJob(id); err == nil && j != nil {
				last = j
				if ok(j) {
					return j
				}
			}
			time.Sleep(500 * time.Millisecond)
		}
		if last != nil {
			t.Errorf("job %s: still %s after %s (progress %q, error %q)", id, last.Status, wait, last.Progress, e2eScrub(last.Error))
		}
		return last
	}
	terminal := func(j *database.Job) bool {
		return j.Status == database.StatusFinished || j.Status == database.StatusError ||
			j.Status == database.StatusCancelled || j.Status == database.StatusCookies
	}

	// probe prints what ffprobe reads of the finished file and returns its
	// video height and duration.
	probe := func(t *testing.T, j *database.Job) (height int, seconds float64) {
		t.Helper()
		if j.OutputFile == "" {
			t.Errorf("job %s finished with no output file", j.ID)
			return 0, 0
		}
		out, err := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-show_entries",
			"stream=codec_type,codec_name,width,height:format=duration", "-of", "default=nw=1", j.OutputFile).CombinedOutput()
		if err != nil {
			t.Errorf("ffprobe %s: %v: %.300s", filepath.Base(j.OutputFile), err, out)
			return 0, 0
		}
		text := strings.Join(strings.Fields(string(out)), " ")
		for _, f := range strings.Fields(string(out)) {
			_, _ = fmt.Sscanf(f, "height=%d", &height)
			_, _ = fmt.Sscanf(f, "duration=%f", &seconds)
		}
		st, _ := os.Stat(j.OutputFile)
		var size int64
		if st != nil {
			size = st.Size()
		}
		t.Logf("FILE %s: %d bytes; ffprobe: %s", filepath.Ext(j.OutputFile), size, text)
		if !strings.Contains(text, "codec_type=video") || !strings.Contains(text, "codec_type=audio") {
			t.Errorf("job %s: the file has not both a video and an audio stream", j.ID)
		}
		return height, seconds
	}
	show := func(t *testing.T, log *e2eLogger, frags ...string) {
		t.Helper()
		lines := log.matching(frags...)
		if len(lines) > 40 {
			lines = append(lines[:20], lines[len(lines)-20:]...)
		}
		for _, l := range lines {
			t.Logf("LOG  %s", l)
		}
	}
	trace := []string{"strategy", "Strategy", "Selected", "selected", "elected format", "web_embedded", "HLS", "Mux", "mux", "ERROR", "WARN", "client result", "config page read", "live HLS client"}

	signedIn := func(t *testing.T) *cookies.CookieJar {
		t.Helper()
		jar := cookies.NewCookieJar()
		if err := jar.Load(cookiePath); err != nil {
			t.Fatal("load the private cookie copy (contents not shown)")
		}
		return jar
	}

	t.Run("signed_in_vod", func(t *testing.T) {
		const id = "jNQXAC9IVRw"
		w, db, log, _ := build(t, signedIn(t))
		add(t, w, db, id)
		j := until(t, db, id, 4*time.Minute, terminal)
		show(t, log, trace...)
		if j == nil || j.Status != database.StatusFinished {
			t.Fatalf("job ended %s, want Finished", e2eJob(j))
		}
		if h, d := probe(t, j); h == 0 || d < 15 {
			t.Errorf("file reads height %d, %.1f s; want a video of about 19 s", h, d)
		}
	})

	t.Run("signed_out_age_restricted_hls_vod", func(t *testing.T) {
		const id = "HtVdAasjOgU"
		w, db, log, _ := build(t, cookies.NewCookieJar())
		add(t, w, db, id)
		j := until(t, db, id, 9*time.Minute, terminal)
		show(t, log, trace...)
		if j == nil || j.Status != database.StatusFinished {
			t.Fatalf("job ended %s, want Finished", e2eJob(j))
		}
		h, d := probe(t, j)
		want := 0.0
		if j.LengthSeconds != nil {
			want = float64(*j.LengthSeconds)
		}
		t.Logf("VERDICT hls vod: height %d, %.1f s of %.0f s", h, d, want)
		if h < 720 {
			t.Errorf("file height %d: itag 18's 360p, not the master's best", h)
		}
		if want > 0 && d < want-5 {
			t.Errorf("file is %.1f s of a %.0f s video", d, want)
		}
	})

	t.Run("signed_out_made_for_kids_vod", func(t *testing.T) {
		const id = "XqZsoesa55w"
		w, db, log, _ := build(t, cookies.NewCookieJar())
		add(t, w, db, id)
		j := until(t, db, id, 6*time.Minute, terminal)
		show(t, log, append(trace, "ios_producer", "made-for-kids", "403", "POT", "itag", "ormat", "refresh", "retry")...)
		if j == nil || j.Status != database.StatusFinished {
			t.Fatalf("job ended %s, want Finished", e2eJob(j))
		}
		if h, d := probe(t, j); h == 0 || d < 60 {
			t.Errorf("file reads height %d, %.1f s; want the whole video", h, d)
		}
	})

	t.Run("signed_in_live", func(t *testing.T) {
		id := e2eLiveVideoID(ctx, t)
		if id == "" {
			t.Skip("none of the channels asked has a live stream right now")
		}
		w, db, log, _ := build(t, signedIn(t))
		add(t, w, db, id)
		j := until(t, db, id, 3*time.Minute, func(j *database.Job) bool {
			return terminal(j) || (j.Status == database.StatusDownloading && j.LastVideoSeq != nil)
		})
		if j == nil || j.Status != database.StatusDownloading {
			show(t, log, trace...)
			t.Fatalf("live job never reached Downloading: %s", e2eJob(j))
		}
		time.Sleep(45 * time.Second)
		if j, _ := db.GetJob(id); j != nil {
			t.Logf("after 45 s of capture: status %s, progress %q", j.Status, j.Progress)
		}
		if _, _, err := w.CancelJob(id); err != nil {
			t.Fatalf("CancelJob: %v", err)
		}
		if !w.WaitForJobExit(id, 90*time.Second) {
			t.Fatal("the cancelled run did not exit in 90 s")
		}
		if err := w.MuxJob(id); err != nil {
			show(t, log, trace...)
			t.Fatalf("MuxJob: %v", err)
		}
		j = until(t, db, id, 3*time.Minute, func(j *database.Job) bool {
			return j.Status == database.StatusFinished || j.Status == database.StatusError
		})
		show(t, log, trace...)
		if j == nil || j.Status != database.StatusFinished {
			t.Fatalf("mux ended %s, want Finished", e2eJob(j))
		}
		for _, l := range log.matching("download strategy selection", "longer than YouTube keeps", "selected HLS variant", "[FormatSelector] best") {
			t.Logf("VERDICT live recorded by: %s", l)
		}
		if h, d := probe(t, j); h == 0 || d < 20 {
			t.Errorf("file reads height %d, %.1f s; want at least 20 s of the stream", h, d)
		}
	})
}

// e2eJob is a row's status and error for a failure line.
func e2eJob(j *database.Job) string {
	if j == nil {
		return "no row"
	}
	return fmt.Sprintf("%s (progress %q, error %q)", j.Status, j.Progress, e2eScrub(j.Error))
}

var (
	e2eCanonicalRe = regexp.MustCompile(`<link rel="canonical" href="https://www\.youtube\.com/watch\?v=([\w-]{11})"`)
	e2eLiveStartRe = regexp.MustCompile(`"startTimestamp":"([^"]+)"`)
)

// e2eLiveVideoID is the video a channel's /live page points at, from a few
// always-on channels. A stream live less than 100 h is preferred — past
// ~120 h YouTube no longer keeps the segments and the capture records the
// HLS playlist instead of DASH from the start — and the first older one is
// the fallback; "" when no channel is live.
func e2eLiveVideoID(ctx context.Context, t *testing.T) string {
	t.Helper()
	fallback := ""
	for _, handle := range []string{"@SkyNews", "@NASA", "@aljazeeraenglish", "@FRANCE24English", "@dwnews", "@ABCNews", "@NBCNews", "@markets", "@euronews", "@LofiGirl"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://www.youtube.com/"+handle+"/live", nil)
		if err != nil {
			continue
		}
		req.Header.Set("Cookie", "SOCS=CAI; PREF=hl=en&tz=UTC")
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		m := e2eCanonicalRe.FindSubmatch(body)
		if m == nil || !strings.Contains(string(body), `"isLive":true`) {
			continue
		}
		age := time.Duration(-1)
		if st := e2eLiveStartRe.FindSubmatch(body); st != nil {
			if started, err := time.Parse(time.RFC3339, string(st[1])); err == nil {
				age = time.Since(started)
			}
		}
		t.Logf("live now: %s on %s, live for %s", m[1], handle, age.Round(time.Minute))
		if age >= 0 && age < 100*time.Hour {
			return string(m[1])
		}
		if fallback == "" {
			fallback = string(m[1])
		}
	}
	return fallback
}
