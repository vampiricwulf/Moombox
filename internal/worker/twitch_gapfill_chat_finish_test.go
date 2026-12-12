package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/twitch"
)

// chatOn marks tw_1's pending plan as one whose capture records chat.
func chatOn(t *testing.T, f *gapFillFixture) {
	t.Helper()
	p := f.row(t)
	if p == nil {
		t.Fatal("no plan to mark")
	}
	on := true
	p.Chat = &on
	if err := saveTwitchGapFillPlan(f.db, p, gapStart); err != nil {
		t.Fatal(err)
	}
}

// writeStagedChat gives s a comments.json holding body, covering its media.
func writeStagedChat(t *testing.T, s *stagedSpan, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, stagedChatName), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.update(func() { s.ChatToSec = s.NextSec }); err != nil {
		t.Fatal(err)
	}
}

// recoveredSeg is the job's part whose file is name.
func recoveredSeg(t *testing.T, job *database.Job, name string) database.Segment {
	t.Helper()
	for _, s := range job.Segments {
		if s.Filename == name {
			return s
		}
	}
	t.Fatalf("no part %s in %s", name, partNames(job))
	return database.Segment{}
}

// recoveredChats lists the chat files beside the archive that belong to a
// recovered part.
func recoveredChats(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.Contains(e.Name(), " - recovered") && strings.HasSuffix(e.Name(), ".chat.json") {
			out = append(out, e.Name())
		}
	}
	return out
}

// TestFinishTriesBehindChatWithoutWaitingForTheVod: every stretch's video is
// staged, its chat is behind, and the VOD is still recording. The finish
// fetches the chat once, inside the registered download and before the
// claim, without reading the VOD's playlist (the ready-VOD wait), and adds
// the part with the chat it got. The VOD is not final, so the chat counts
// only to the edge cap.
//
// Mutants: the try run outside the download (order); the try run after the
// claim (order); readyVod used for the try (the playlist is read and the look
// waits); the try skipped when no video work is left (no vodChat call);
// Final taken as true (ChatToSec not capped).
func TestFinishTriesBehindChatWithoutWaitingForTheVod(t *testing.T) {
	f, staging := stagedRig(t)
	f.plan(t, finishParts, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
	chatOn(t, f)
	s := stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)
	f.vodInfo = twitch.TwitchVodInfo{IsRecording: true, Duration: 100, CreatedAt: gapStart.Format(time.RFC3339), ChannelLogin: "streamer"}
	var mu sync.Mutex
	var order []string
	note := func(s string) { mu.Lock(); order = append(order, s); mu.Unlock() }
	var record *stagedSpan
	f.filler.download = func(ctx context.Context, _ string) (context.Context, func(), bool) {
		note("download")
		var once sync.Once // end runs again from finishStaged's defer
		return ctx, func() {
			once.Do(func() {
				record, _ = readSpanRecord(s.dir)
				note("end")
			})
		}, true
	}
	f.filler.claim = func(string) (func(), error) { note("claim"); return func() {}, nil }
	c := &chatFake{msgs: []float64{1, 10, 20}}
	f.filler.vodChat = func(ctx context.Context, opts twitch.VodChatRangeOptions) (int, error) {
		note("vodChat")
		return c.fetch(ctx, opts)
	}
	f.filler.fetch = func(_ context.Context, url string) ([]byte, error) {
		t.Errorf("fetched %s: the try waited for the ready VOD", url)
		return nil, os.ErrNotExist
	}

	f.lookAt(t, gapStart.Add(70*time.Minute))

	mu.Lock()
	got := strings.Join(order, " ")
	mu.Unlock()
	if got != "download vodChat end claim" {
		t.Errorf("order %q, want download vodChat end claim", got)
	}
	if calls := c.callList(); len(calls) != 1 || calls[0].FromSec != 0 || calls[0].ToSec != 26 || calls[0].VodID != "555" {
		t.Errorf("chat calls %+v, want one for 0-26 of VOD 555", calls)
	}
	if record == nil || record.ChatToSec != 0 {
		t.Errorf("the record at the end holds ChatToSec %v, want 0: a recording VOD 100 s long counts to 100-120", record)
	}
	job, _ := f.db.GetJob("tw_1")
	seg := recoveredSeg(t, job, "Streamer - Big day - recovered1.mp4")
	if want := filepath.Join(f.dir, "Streamer - Big day - recovered1.chat.json"); seg.ChatFile != want {
		t.Errorf("part chat %q, want %q", seg.ChatFile, want)
	}
	if o := f.outcome(t); o == nil || o.State != GapFillFilled {
		t.Errorf("outcome %+v, want filled", o)
	}
}

// TestFinishSkipsChatWhenTheVodIsGone: the lookup finds no VOD. No chat is
// fetched, the part is added without chat, and the job's log says so.
//
// Mutants: the try going on with an empty VOD id (vodChat called); the log
// line dropped.
func TestFinishSkipsChatWhenTheVodIsGone(t *testing.T) {
	f, staging := stagedRig(t)
	f.plan(t, finishParts, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
	chatOn(t, f)
	stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)
	f.filler.findVod = func(context.Context, string, time.Time, time.Time) (string, error) { return "", nil }
	c := &chatFake{}
	f.filler.vodChat = c.fetch

	f.lookAt(t, gapStart.Add(70*time.Minute))

	if calls := c.callList(); len(calls) != 0 {
		t.Errorf("chat fetched %+v with no VOD", calls)
	}
	job, _ := f.db.GetJob("tw_1")
	if seg := recoveredSeg(t, job, "Streamer - Big day - recovered1.mp4"); seg.ChatFile != "" {
		t.Errorf("part chat %q, want none", seg.ChatFile)
	}
	if _, ok := f.log.field(gapChatNoVodLine, "jobID"); !ok {
		t.Error("the job's log does not say the stretches are added without their chat")
	}
}

// TestStagedPartGetsItsChatFile: a staged stretch's comments.json goes beside
// its part as <partBase>.chat.json, recorded on the part's row; the job's own
// chat stays where it was.
//
// Mutants: the copy dropped (no file); ChatFile not written with the row;
// the copy named after the archive (the job's chat overwritten); chat_file
// moved to the recovered part.
func TestStagedPartGetsItsChatFile(t *testing.T) {
	f, staging := stagedRig(t)
	noTwitch(t, f)
	f.plan(t, finishParts, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
	s := stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)
	writeStagedChat(t, s, `{"messages":["opening"]}`)
	if err := os.WriteFile(filepath.Join(f.dir, "Streamer - Big day.chat.json"), []byte("JOB CHAT"), 0o644); err != nil {
		t.Fatal(err)
	}
	before, _ := f.db.GetJob("tw_1")

	f.lookAt(t, gapStart.Add(70*time.Minute))

	job, _ := f.db.GetJob("tw_1")
	seg := recoveredSeg(t, job, "Streamer - Big day - recovered1.mp4")
	want := filepath.Join(f.dir, "Streamer - Big day - recovered1.chat.json")
	if seg.ChatFile != want {
		t.Fatalf("part chat %q, want %q", seg.ChatFile, want)
	}
	if data, _ := os.ReadFile(want); string(data) != `{"messages":["opening"]}` {
		t.Errorf("the part's chat holds %q, want the stretch's comments.json", data)
	}
	if job.ChatFile != before.ChatFile || job.ChatFilename != before.ChatFilename {
		t.Errorf("job chat %q/%q, want %q/%q", job.ChatFile, job.ChatFilename, before.ChatFile, before.ChatFilename)
	}
	if data, _ := os.ReadFile(filepath.Join(f.dir, "Streamer - Big day.chat.json")); string(data) != "JOB CHAT" {
		t.Errorf("the job's chat holds %q", data)
	}
	if rec := recoveredSeg(t, job, "Streamer - Big day.mp4"); rec.ChatFile != before.ChatFile {
		t.Errorf("the recording's part chat %q, want %q", rec.ChatFile, before.ChatFile)
	}
}

// TestCutPartGetsItsChat: on fill's path (nothing staged) the part cut from
// the final VOD gets its chat in the same pass: the part's own VOD range,
// placed from the first segment written to it (the first one is refused
// here, so 10 s), copied as <partBase>.chat.json and recorded on its row.
//
// Mutants: no chat fetched on the cut path; the base taken from the first
// segment asked for (0) rather than the first written; the row's ChatFile
// not set; Final passed false (no matter here: the fetch's range is the
// same) — so the range end is pinned instead.
func TestCutPartGetsItsChat(t *testing.T) {
	f := newGapFillFixture(t)
	lateStartPlan(t, f, gapStart.Add(25*time.Hour))
	chatOn(t, f)
	f.refuse = map[string]bool{"https://vod.example/chunked/0.ts": true}
	f.vodInfo = twitch.TwitchVodInfo{Duration: 60, CreatedAt: gapStart.Format(time.RFC3339), ChannelLogin: "streamer", ChannelDisplayName: "Streamer"}
	c := &chatFake{msgs: []float64{5, 12, 22}}
	f.filler.vodChat = c.fetch

	f.lookAt(t, gapStart.Add(70*time.Minute))

	calls := c.callList()
	if len(calls) != 1 {
		t.Fatalf("chat calls %+v, want one", calls)
	}
	if o := calls[0]; o.BaseSec != 10 || o.FromSec != 10 || o.ToSec != 30 || o.VodID != "555" || o.ChannelName != "Streamer" {
		t.Errorf("chat call %+v, want VOD 555 10-30 placed from 10", o)
	}
	if want := gapStart.Add(10 * time.Second); !calls[0].RecordingStart.Equal(want) {
		t.Errorf("recording start %v, want %v", calls[0].RecordingStart, want)
	}
	job, _ := f.db.GetJob("tw_1")
	seg := recoveredSeg(t, job, "Streamer - Big day - recovered1.mp4")
	want := filepath.Join(f.dir, "Streamer - Big day - recovered1.chat.json")
	if seg.ChatFile != want {
		t.Fatalf("part chat %q, want %q", seg.ChatFile, want)
	}
	data := readChatFixture(t, want)
	if len(data.Messages) != 2 || data.Messages[0].OffsetMs != 2000 {
		t.Errorf("part chat %+v, want the comments at 12 and 22 placed from 10", data.Messages)
	}
	if _, err := os.Stat(want + ".fetch"); !os.IsNotExist(err) {
		t.Error("the fetch's temp file was left beside the part")
	}
}

// TestCommitRecoveryAddsChatOnce: a crash after the commit, before the added
// stretch left staging and before the plan settled (the recoverCommit seam;
// a crash between the mux and the commit leaves an orphan part by design and
// is not this). The recovery copies a part's chat that is missing beside it,
// and leaves one that is there alone: the row keeps its one ChatFile, and
// one chat file exists for the part.
//
// Mutants: the recovery not copying (the file stays missing); the copy made
// whatever is there (the kept file is overwritten); the commit not recording
// which part each stretch became (nothing to copy to).
func TestCommitRecoveryAddsChatOnce(t *testing.T) {
	for _, tc := range []struct {
		name    string
		missing bool
	}{{"missing beside the part", true}, {"already beside the part", false}} {
		t.Run(tc.name, func(t *testing.T) {
			f, staging := stagedRig(t)
			f.filler.findVod = func(context.Context, string, time.Time, time.Time) (string, error) { return "", nil }
			f.plan(t, finishParts, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
			s := stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)
			writeStagedChat(t, s, "FIRST")
			p := crashAfterRemoval(t, f, gapStart.Add(70*time.Minute))
			if p.Commit == nil || len(p.Commit.Chats) != 1 {
				t.Fatalf("the commit %+v records no part chat", p.Commit)
			}
			// The crash came before the removal: the stretch is still staged.
			s = stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)
			writeStagedChat(t, s, "STAGED")
			var dst string
			for _, v := range p.Commit.Chats {
				dst = v
			}
			p.Commit.Dirs = []string{filepath.Base(s.dir)}
			p.Commit.Chats = map[string]string{filepath.Base(s.dir): dst}
			if err := saveTwitchGapFillPlan(f.db, p, gapStart); err != nil {
				t.Fatal(err)
			}
			want := filepath.Join(f.dir, "Streamer - Big day - recovered1.chat.json")
			if dst != want {
				t.Fatalf("the commit names chat %q, want %q", dst, want)
			}
			if tc.missing {
				if err := os.Remove(want); err != nil {
					t.Fatal(err)
				}
			}
			noRecut(t, f)

			f.lookAt(t, gapStart.Add(71*time.Minute))

			job, _ := f.db.GetJob("tw_1")
			if len(job.Segments) != 2 {
				t.Fatalf("parts %s, want the two committed", partNames(job))
			}
			if seg := recoveredSeg(t, job, "Streamer - Big day - recovered1.mp4"); seg.ChatFile != want {
				t.Errorf("part chat %q, want %q", seg.ChatFile, want)
			}
			wantBody := "FIRST"
			if tc.missing {
				wantBody = "STAGED"
			}
			if data, _ := os.ReadFile(want); string(data) != wantBody {
				t.Errorf("the part's chat holds %q, want %q", data, wantBody)
			}
			if got := recoveredChats(t, f.dir); len(got) != 1 {
				t.Errorf("recovered chat files %v, want one", got)
			}
			if gapDirExists(staging) {
				t.Error("gapfill/ is still there")
			}
			if o := f.outcome(t); o == nil || o.State != GapFillFilled || o.Spans != 1 {
				t.Errorf("outcome %+v, want filled, 1 span", o)
			}
		})
	}
}

// TestChatFailureDoesNotBlockTheAdd: every chat fetch fails. The staged part
// and the cut part are added all the same, without chat, the plan settles
// filled, nothing is counted against it, and the failure is logged.
//
// Mutants: a failed try returning without the claim (the part waits); the
// failure setting cutFailed; the cut path's failure undoing the parts.
func TestChatFailureDoesNotBlockTheAdd(t *testing.T) {
	failing := func(context.Context, twitch.VodChatRangeOptions) (int, error) {
		return 0, os.ErrDeadlineExceeded
	}
	t.Run("staged", func(t *testing.T) {
		f, staging := stagedRig(t)
		f.plan(t, finishParts, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
		chatOn(t, f)
		stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)
		f.filler.vodChat = failing

		f.lookAt(t, gapStart.Add(70*time.Minute))

		job, _ := f.db.GetJob("tw_1")
		if seg := recoveredSeg(t, job, "Streamer - Big day - recovered1.mp4"); seg.ChatFile != "" {
			t.Errorf("part chat %q, want none", seg.ChatFile)
		}
		p := f.stored(t)
		if p == nil || p.Outcome == nil || p.Outcome.State != GapFillFilled || p.CutFailures != 0 || p.Attempts != 0 {
			t.Errorf("plan %+v, want filled with nothing counted", p)
		}
		if _, ok := f.log.field(gapChatFailedLine, "jobID"); !ok {
			t.Error("the chat failure was not logged")
		}
	})
	t.Run("cut", func(t *testing.T) {
		f := newGapFillFixture(t)
		lateStartPlan(t, f, gapStart.Add(25*time.Hour))
		chatOn(t, f)
		f.filler.vodChat = failing

		f.lookAt(t, gapStart.Add(70*time.Minute))

		job, _ := f.db.GetJob("tw_1")
		if seg := recoveredSeg(t, job, "Streamer - Big day - recovered1.mp4"); seg.ChatFile != "" {
			t.Errorf("part chat %q, want none", seg.ChatFile)
		}
		p := f.stored(t)
		if p == nil || p.Outcome == nil || p.Outcome.State != GapFillFilled || p.CutFailures != 0 {
			t.Errorf("plan %+v, want filled with nothing counted", p)
		}
		if got := recoveredChats(t, f.dir); len(got) != 0 {
			t.Errorf("chat files %v beside the parts", got)
		}
	})
}

// TestRemovalTakesComments: removing an added stretch takes its
// comments.json with the rest of its directory (a pin: removeAdded clears
// the whole directory).
func TestRemovalTakesComments(t *testing.T) {
	staging := t.TempDir()
	s := stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)
	writeStagedChat(t, s, "CHAT")
	if err := removeAddedSpans(staging, []*stagedSpan{s}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.dir); !os.IsNotExist(err) {
		t.Errorf("the stretch's directory is still there (%v)", err)
	}
	if gapDirExists(staging) {
		t.Error("gapfill/ is still there")
	}
}

// TestChatOffJobFetchesNoChatAtTheFinish: a plan whose capture did not record
// chat asks for none after the stream, and its part is added.
//
// Mutant: the try run without asking planCapturesChat.
func TestChatOffJobFetchesNoChatAtTheFinish(t *testing.T) {
	f, staging := stagedRig(t)
	noTwitch(t, f)
	f.plan(t, finishParts, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
	p := f.row(t)
	off := false
	p.Chat = &off
	if err := saveTwitchGapFillPlan(f.db, p, gapStart); err != nil {
		t.Fatal(err)
	}
	stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)
	c := &chatFake{}
	f.filler.vodChat = c.fetch

	f.lookAt(t, gapStart.Add(70*time.Minute))

	if calls := c.callList(); len(calls) != 0 {
		t.Errorf("chat fetched %+v for a chat-off job", calls)
	}
	if o := f.outcome(t); o == nil || o.State != GapFillFilled {
		t.Errorf("outcome %+v, want filled", o)
	}
}

// TestLegacySingleFileJobCapturesChat: a plan written before the chat
// setting was recorded, on a single-file archive (no part rows), counts as
// chat on when the job has a chat file.
func TestLegacySingleFileJobCapturesChat(t *testing.T) {
	job := &database.Job{ChatFile: "x.chat.json"}
	if !jobCapturesChat(&twitchGapFillPlan{}, job) {
		t.Error("a legacy single-file job with chat reads as chat off")
	}
	if jobCapturesChat(&twitchGapFillPlan{}, &database.Job{}) {
		t.Error("a job with no chat reads as chat on")
	}
	off := false
	if jobCapturesChat(&twitchGapFillPlan{Chat: &off}, job) {
		t.Error("the plan's own record is not followed")
	}
}

// TestAFailedMuxTakesTheChatItCopied: a look whose second stretch fails to
// mux removes the first one's part and the chat copied beside it, so nothing
// is left beside the archive; once the failing stretch is left out, the part
// added carries its own stretch's chat and no other.
//
// Mutant: the failure's cleanup removing the part only (its chat stays as
// recovered1.chat.json).
func TestAFailedMuxTakesTheChatItCopied(t *testing.T) {
	f, staging := stagedRig(t)
	noTwitch(t, f)
	mux := f.filler.mux
	f.filler.mux = func(ctx context.Context, ts, out string) error {
		if data, _ := os.ReadFile(ts); string(data) == "[l]" {
			return os.ErrPermission
		}
		return mux(ctx, ts, out)
	}
	f.plan(t, finishParts, []gapSpan{finishOpening, finishLost}, gapStart.Add(25*time.Hour))
	opening := stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)
	writeStagedChat(t, opening, "OPENING")
	lost := stageGap(t, staging, finishLost, 39, 50, 50, "[l]", true)
	writeStagedChat(t, lost, "LOST")

	f.lookAt(t, gapStart.Add(time.Hour))
	if left, _ := filepath.Glob(filepath.Join(f.dir, "*recovered*")); len(left) != 0 {
		t.Fatalf("a look that added nothing left %v", left)
	}
	for i := 2; i <= 3; i++ {
		f.lookAt(t, gapStart.Add(time.Duration(i)*time.Hour))
	}
	f.lookAt(t, gapStart.Add(26*time.Hour))

	job, _ := f.db.GetJob("tw_1")
	seg := recoveredSeg(t, job, "Streamer - Big day - recovered1.mp4")
	if data, _ := os.ReadFile(seg.ChatFile); string(data) != "OPENING" {
		t.Errorf("the opening's part chat holds %q", data)
	}
	if got := recoveredChats(t, f.dir); len(got) != 1 {
		t.Errorf("recovered chat files %v, want the opening's only", got)
	}
}

// TestFinishChatSkipsAnotherVodsStretch: a stretch staged from another VOD
// than the one the lookup answers asks for no chat: its offsets are that
// VOD's. It is added as it stands.
//
// Mutant: the VOD check dropped (its chat is fetched from the wrong VOD).
func TestFinishChatSkipsAnotherVodsStretch(t *testing.T) {
	f, staging := stagedRig(t)
	f.plan(t, finishParts, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
	chatOn(t, f)
	s := stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)
	if err := s.update(func() { s.VodID = "444" }); err != nil {
		t.Fatal(err)
	}
	c := &chatFake{}
	f.filler.vodChat = c.fetch

	f.lookAt(t, gapStart.Add(70*time.Minute))

	if calls := c.callList(); len(calls) != 0 {
		t.Errorf("chat fetched %+v for another VOD's stretch", calls)
	}
	if _, ok := f.log.field(gapChatOtherVodLine, "jobID"); !ok {
		t.Error("the job's log does not say the other VOD's stretch had no chat try")
	}
	if o := f.outcome(t); o == nil || o.State != GapFillFilled {
		t.Errorf("outcome %+v, want filled", o)
	}
}

// TestRefinalizeKeepsTheJobChatOnTheRecording: a re-finalize of a job whose
// first part in time order is a recovered opening that carries its own chat
// (a Mux of a Finished job, a boot re-mux) keeps the job's chat fields on the
// recorded footage's first part, as the gap-fill commit does: they never
// move to a recovered part.
//
// Mutant: the job chat taken from segments[0] whatever it is (chat_file
// becomes the recovered opening's).
func TestRefinalizeKeepsTheJobChatOnTheRecording(t *testing.T) {
	w, db := testWorkerSetup(t)
	o := w.orchestrator
	job := &database.Job{ID: "tw_refin", VideoID: "refin", URL: "https://twitch.tv/x", Platform: "twitch", Status: database.StatusMuxing}
	if _, err := db.AddJob(job); err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	write := func(name string) string {
		p := filepath.Join(outDir, name)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	rec := write("show - recovered1.mp4")
	recChat := write("show - recovered1.chat.json")
	part := write("show - part1.mp4")
	partChat := write("show - part1.chat.json")
	jobCtx := &JobContext{Job: job, DB: db, Config: &JobConfig{}, StagingDir: t.TempDir(),
		OutputDir: outDir, Filename: "show.mp4", Logger: &discardLogger{}}
	segments := []database.Segment{
		{SegmentIndex: 0, Filename: filepath.Base(rec), FilePath: rec, Quality: "chunked", ChatFile: recChat},
		{SegmentIndex: 1, Filename: filepath.Base(part), FilePath: part, Quality: "chunked", ChatFile: partChat},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // no network for copyAssets' fallbacks
	if err := o.finalizeMultiSegmentJob(ctx, jobCtx, segments, nil); err != nil {
		t.Fatalf("finalizeMultiSegmentJob: %v", err)
	}
	got, _ := db.GetJob("tw_refin")
	if got.ChatFile != partChat {
		t.Errorf("chat_file %q, want the recording's %q", got.ChatFile, partChat)
	}
	if filepath.Base(got.ChatFilename) != filepath.Base(partChat) {
		t.Errorf("chat_filename %q, want the recording's", got.ChatFilename)
	}
}

// TestCutPartChatClosesARefusedSegment: on fill's path a refused segment
// inside the part (10 s, which the mux closes) drops the comments inside it
// and moves the later ones back by it (ruling C2).
//
// Mutant: cutPartChat passing no refused ranges (the comment at 12 kept, the
// one at 22 at 22000 ms).
func TestCutPartChatClosesARefusedSegment(t *testing.T) {
	f := newGapFillFixture(t)
	lateStartPlan(t, f, gapStart.Add(25*time.Hour))
	chatOn(t, f)
	f.refuse = map[string]bool{"https://vod.example/chunked/1.ts": true}
	c := &chatFake{msgs: []float64{5, 12, 22}}
	f.filler.vodChat = c.fetch

	f.lookAt(t, gapStart.Add(70*time.Minute))

	job, _ := f.db.GetJob("tw_1")
	seg := recoveredSeg(t, job, "Streamer - Big day - recovered1.mp4")
	if seg.ChatFile == "" {
		t.Fatal("the cut part has no chat")
	}
	data := readChatFixture(t, seg.ChatFile)
	var got []int64
	for _, m := range data.Messages {
		got = append(got, m.OffsetMs)
	}
	if len(got) != 2 || got[0] != 5000 || got[1] != 12000 || data.MessageCount != 2 {
		t.Errorf("offsets %v (count %d), want [5000 12000]", got, data.MessageCount)
	}
}

// TestFinishChatTryNeverHoldsTheAdd: the try is skipped, and the part added,
// when the device is offline (complete footage is added without Twitch) and
// when the download cannot be registered with chat its only work.
//
// Mutants: the offline check dropped (vodChat called offline); a refused
// registration holding the look when only chat was to be fetched.
func TestFinishChatTryNeverHoldsTheAdd(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(f *gapFillFixture)
	}{
		{"offline", func(f *gapFillFixture) { f.filler.online = func() bool { return false } }},
		{"registration refused", func(f *gapFillFixture) {
			f.filler.download = func(context.Context, string) (context.Context, func(), bool) { return nil, nil, false }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, staging := stagedRig(t)
			f.plan(t, finishParts, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
			chatOn(t, f)
			stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)
			c := &chatFake{}
			f.filler.vodChat = c.fetch
			tc.set(f)

			f.lookAt(t, gapStart.Add(70*time.Minute))

			if calls := c.callList(); len(calls) != 0 {
				t.Errorf("chat fetched %+v", calls)
			}
			if o := f.outcome(t); o == nil || o.State != GapFillFilled {
				t.Errorf("outcome %+v, want filled", o)
			}
		})
	}
}

// TestAfterStreamChatTriesEverySpan: the after-stream try goes on past a
// span whose fetch failed in passing, so every span behind gets its one try;
// an answer that the VOD is gone (or refuses, or the login expired) ends it,
// since every later fetch would get the same.
//
// Mutants: the walk ending at any failure (the second span gets no call);
// the walk going on past a VOD-level answer (a second call).
func TestAfterStreamChatTriesEverySpan(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		wantCalls int
	}{
		{"a failure in passing", errors.New("vod chat range: page failed"), 2},
		{"the VOD is gone", fmt.Errorf("page: %w", twitch.ErrVodCommentsVideoGone), 1},
		{"an integrity refusal", twitch.ErrIntegrityRefused, 1},
		{"the login expired", twitch.ErrTwitchAuthExpired, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, staging := stagedRig(t)
			f.plan(t, finishParts, []gapSpan{finishOpening, finishLost}, gapStart.Add(25*time.Hour))
			stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)
			stageGap(t, staging, finishLost, 39, 50, 50, "[l]", true)
			var calls []float64
			f.filler.vodChat = func(ctx context.Context, opts twitch.VodChatRangeOptions) (int, error) {
				calls = append(calls, opts.FromSec)
				if len(calls) == 1 {
					return 0, tc.err
				}
				return 0, writeChatFixture(opts.OutputPath, opts, nil)
			}
			f.filler.tryStagedChat(context.Background(), f.row(t), staging)
			if len(calls) != tc.wantCalls {
				t.Errorf("chat calls at %v, want %d", calls, tc.wantCalls)
			}
		})
	}
}

// TestFinishChatReusesTheReadyVod: a look that completed a stretch from the
// final VOD has read that VOD; the chat try takes its id, metadata and
// recording state from that read instead of asking again, and counts the
// final VOD's chat as whole.
//
// Mutants: the try looking the VOD up again (a second vodInfo); the ready
// VOD read as still recording (ChatToSec capped).
func TestFinishChatReusesTheReadyVod(t *testing.T) {
	f, staging := stagedRig(t)
	f.plan(t, []stagedPartCoverage{covPart(0, 25*time.Second, time.Minute, false)}, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
	chatOn(t, f)
	s := stageGap(t, staging, finishOpening, 0, 26, 10, "[v0]", false)
	f.vodInfo = twitch.TwitchVodInfo{Duration: 60, CreatedAt: gapStart.Format(time.RFC3339), ChannelDisplayName: "Streamer"}
	infos, finds := 0, 0
	vodInfo, findVod := f.filler.vodInfo, f.filler.findVod
	f.filler.vodInfo = func(ctx context.Context, id string) (*twitch.TwitchVodInfo, error) { infos++; return vodInfo(ctx, id) }
	f.filler.findVod = func(ctx context.Context, l string, a, b time.Time) (string, error) {
		finds++
		return findVod(ctx, l, a, b)
	}
	c := &chatFake{msgs: []float64{5, 15, 25}}
	f.filler.vodChat = c.fetch
	var record *stagedSpan
	f.filler.download = func(ctx context.Context, _ string) (context.Context, func(), bool) {
		var once sync.Once
		return ctx, func() { once.Do(func() { record, _ = readSpanRecord(s.dir) }) }, true
	}

	f.lookAt(t, gapStart.Add(70*time.Minute))

	if infos != 1 || finds != 1 {
		t.Errorf("the VOD was read %d times and looked up %d, want once each", infos, finds)
	}
	calls := c.callList()
	if len(calls) != 1 || calls[0].ChannelName != "Streamer" || calls[0].ToSec != 30 {
		t.Fatalf("chat calls %+v, want one to 30 with the VOD's metadata", calls)
	}
	if record == nil || record.ChatToSec != 30 {
		t.Errorf("record %+v, want its chat counted to 30 (final VOD)", record)
	}
}

// shortChatBudget makes chatTryBudget d for the test.
func shortChatBudget(t *testing.T, d time.Duration) {
	t.Helper()
	prev := chatTryBudget
	chatTryBudget = d
	t.Cleanup(func() { chatTryBudget = prev })
}

// blockingChat is a vodChat that answers only when its context ends (or
// after 10 s, an error: no budget came).
func blockingChat(t *testing.T) func(ctx context.Context, opts twitch.VodChatRangeOptions) (int, error) {
	return func(ctx context.Context, opts twitch.VodChatRangeOptions) (int, error) {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(10 * time.Second):
			t.Error("the chat fetch ran with no time budget")
			return 0, errors.New("no budget")
		}
	}
}

// TestAfterStreamChatTryHasATimeBudget: the after-stream chat try runs under
// chatTryBudget. When that runs out, the try ends with a Warn, and the
// stretch is added with the chat it already had.
//
// Mutants: no deadline (the fetch never returns); the deadline taken as the
// look stopping (nothing added); the stretch's earlier chat dropped.
func TestAfterStreamChatTryHasATimeBudget(t *testing.T) {
	shortChatBudget(t, 50*time.Millisecond)
	f, staging := stagedRig(t)
	f.plan(t, finishParts, []gapSpan{finishOpening}, gapStart.Add(25*time.Hour))
	chatOn(t, f)
	s := stageGap(t, staging, finishOpening, 0, 26, 26, "[o]", true)
	writeStagedChat(t, s, `{"platform":"twitch","messageCount":0,"messages":[]}`)
	if err := s.update(func() { s.ChatToSec = 10 }); err != nil { // behind
		t.Fatal(err)
	}
	f.filler.vodChat = blockingChat(t)

	f.lookAt(t, gapStart.Add(70*time.Minute))

	if o := f.outcome(t); o == nil || o.State != GapFillFilled {
		t.Fatalf("outcome %+v, want filled", o)
	}
	job, _ := f.db.GetJob("tw_1")
	if seg := recoveredSeg(t, job, "Streamer - Big day - recovered1.mp4"); seg.ChatFile == "" {
		t.Error("the part was added without the chat its stretch already had")
	}
	if _, ok := f.log.field(gapChatOutOfTimeLine, "jobID"); !ok {
		t.Error("the try running out of time was not logged")
	}
}

// TestCutPartChatHasATimeBudget: each cut part's chat fetch runs under
// chatTryBudget; when it runs out the part is added without chat, never
// discarded.
//
// Mutants: no deadline; the deadline taken as the look stopping (the cut
// part removed and nothing added).
func TestCutPartChatHasATimeBudget(t *testing.T) {
	shortChatBudget(t, 50*time.Millisecond)
	f := newGapFillFixture(t)
	lateStartPlan(t, f, gapStart.Add(25*time.Hour))
	chatOn(t, f)
	f.vodInfo = twitch.TwitchVodInfo{Duration: 60, CreatedAt: gapStart.Format(time.RFC3339), ChannelLogin: "streamer"}
	f.filler.vodChat = blockingChat(t)

	f.lookAt(t, gapStart.Add(70*time.Minute))

	if o := f.outcome(t); o == nil || o.State != GapFillFilled {
		t.Fatalf("outcome %+v, want filled", o)
	}
	job, _ := f.db.GetJob("tw_1")
	seg := recoveredSeg(t, job, "Streamer - Big day - recovered1.mp4")
	if seg.ChatFile != "" {
		t.Errorf("part chat %q, want none", seg.ChatFile)
	}
	if _, err := os.Stat(filepath.Join(f.dir, "Streamer - Big day - recovered1.mp4")); err != nil {
		t.Errorf("the cut part is gone: %v", err)
	}
	if got := recoveredChats(t, f.dir); len(got) != 0 {
		t.Errorf("chat files %v beside the parts", got)
	}
	if _, ok := f.log.field(gapChatOutOfTimeLine, "jobID"); !ok {
		t.Error("the chat running out of time was not logged")
	}
}
