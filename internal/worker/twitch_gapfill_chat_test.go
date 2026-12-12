package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/engine"
	"github.com/vampiricwulf/Moombox/internal/twitch"
	"github.com/vampiricwulf/Moombox/internal/utils"
)

// chatFake is a vodChat that records each call and writes a chat file of
// msgs (VOD offsets in seconds), placed as FetchVodChatRange places them.
type chatFake struct {
	mu      sync.Mutex
	calls   []twitch.VodChatRangeOptions
	msgs    []float64
	fail    int                                   // the first this many calls fail
	failErr error                                 // what a failing call returns (nil: a page failure)
	block   func(ctx context.Context)             // when set, called before a late write that reports success
	after   func(opts twitch.VodChatRangeOptions) // called after a write
}

func (c *chatFake) fetch(ctx context.Context, opts twitch.VodChatRangeOptions) (int, error) {
	c.mu.Lock()
	c.calls = append(c.calls, opts)
	fail := c.fail > 0
	c.fail--
	block, msgs := c.block, c.msgs
	c.mu.Unlock()
	if block != nil {
		block(ctx)
		// A late write reported as done, as a fetch that finished as the
		// cancel came.
		return 1, writeChatFixture(opts.OutputPath, opts, []float64{opts.FromSec})
	}
	if fail {
		if c.failErr != nil {
			return 0, c.failErr
		}
		return 0, errors.New("vod chat range: page failed")
	}
	var in []float64
	for _, m := range msgs {
		if m >= opts.FromSec && m < opts.ToSec {
			in = append(in, m)
		}
	}
	if err := writeChatFixture(opts.OutputPath, opts, in); err != nil {
		return 0, err
	}
	if c.after != nil {
		c.after(opts)
	}
	return len(in), nil
}

func (c *chatFake) callList() []twitch.VodChatRangeOptions {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]twitch.VodChatRangeOptions(nil), c.calls...)
}

func writeChatFixture(path string, opts twitch.VodChatRangeOptions, offsets []float64) error {
	data := twitch.TwitchChatData{Platform: "twitch", StreamID: opts.VodID, MessageCount: len(offsets), EmoteOffsets: "utf16",
		Messages: []twitch.TwitchChatMessage{}}
	for i, off := range offsets {
		data.Messages = append(data.Messages, twitch.TwitchChatMessage{
			ID:          strconv.Itoa(i),
			Message:     fmt.Sprintf("at %.0f", off),
			OffsetMs:    int64(off*1000) - int64(opts.BaseSec*1000),
			TimestampMs: opts.VodStartMs + int64(off*1000),
		})
	}
	return utils.WriteChatFileAtomic(path, &data)
}

func readChatFixture(t *testing.T, path string) twitch.TwitchChatData {
	t.Helper()
	var data twitch.TwitchChatData
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &data); err != nil {
		t.Fatal(err)
	}
	return data
}

// chatRig is an earlyRig whose capture records chat, with a fake chat fetch.
func chatRig(t *testing.T) (*earlyRig, *chatFake) {
	r := newEarlyRig(t)
	on := true
	r.chat = &on
	c := &chatFake{msgs: []float64{95, 100, 105, 112, 118, 125, 129, 131, 150}}
	r.f.vodChat = c.fetch
	return r, c
}

// stageHole stages the 100-130 hole between part 0 (0-100) and part 1
// (130-200) as a span the look resumes, nothing fetched yet.
func (r *earlyRig) stageHole(t *testing.T) *stagedSpan {
	t.Helper()
	r.part(0, 0, 100)
	r.part(1, 130, 200)
	return stageSpan(t, r.dir, stagedSpan{Span: gapSpan{FromMs: r.at(100).UnixMilli(), ToMs: r.at(130).UnixMilli(), Kind: gapKindLost, AfterPart: 0},
		StreamStart: r.start.Format(time.RFC3339), VodID: "555", Variant: "chunked", VodFromSec: 100, VodToSec: 130, NextSec: 100}, "")
}

// record reads s's record as the fetcher last saved it. On Windows a read
// that meets the save's rename is refused for a moment, so it tries again.
func (r *earlyRig) record(t *testing.T, s *stagedSpan) *stagedSpan {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		got, err := readSpanRecord(s.dir)
		if err == nil {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestLiveLookFetchesChatBesideMedia: the look that fetches a stretch's video
// fetches its chat for what it fetched, placed from the stretch's media
// start, into gapfill/<n>/comments.json, and records how far it covers.
//
// Mutants: no chat walk after the video; the range or base taken from
// VodToSec; ChatToSec not saved; the file written as chat.json.
func TestLiveLookFetchesChatBesideMedia(t *testing.T) {
	r, c := chatRig(t)
	s := r.stageHole(t)
	r.begin(t)
	r.e.partStarted()
	waitFor(t, "the chat", func() bool { return r.record(t, s).ChatToSec != 0 })
	r.e.stop()
	got := r.record(t, s)
	if !got.Complete || got.NextSec != 130 || got.ChatToSec != 130 || got.MediaFromSec != 100 {
		t.Errorf("record %+v, want complete to 130 with chat to 130 from 100", got)
	}
	calls := c.callList()
	if len(calls) != 1 || calls[0].FromSec != 100 || calls[0].ToSec != 130 || calls[0].BaseSec != 100 || calls[0].VodID != "555" {
		t.Fatalf("calls %+v, want one for 555 [100,130) base 100", calls)
	}
	if want := r.start.Add(100 * time.Second); !calls[0].RecordingStart.Equal(want) {
		t.Errorf("recording start %v, want the stream start + 100 s (%v)", calls[0].RecordingStart, want)
	}
	data := readChatFixture(t, filepath.Join(s.dir, stagedChatName))
	if data.MessageCount != 6 || data.Messages[0].OffsetMs != 0 || data.Messages[5].OffsetMs != 29000 {
		t.Errorf("chat %+v, want the 6 comments of [100,130) from 0", data)
	}
	if _, err := os.Stat(filepath.Join(s.dir, "chat.json")); err == nil {
		t.Error("the stretch's chat was written as chat.json")
	}
}

// TestPartlyFetchedStretchHasChat: a stretch the growing VOD has reached only
// part of has the chat of that part.
//
// Mutant: chat walked only for complete spans.
func TestPartlyFetchedStretchHasChat(t *testing.T) {
	r, c := chatRig(t)
	s := r.stageHole(t)
	r.segs = 12 // the VOD reaches 120 s
	r.onSleep = func(time.Duration) bool { return false }
	r.begin(t)
	r.e.partStarted()
	waitFor(t, "the chat", func() bool { _, err := os.Stat(filepath.Join(s.dir, stagedChatName)); return err == nil })
	r.e.stop()
	// The VOD ends at 120: the chat there is too near its edge to count yet.
	if got := r.record(t, s); got.Complete || got.NextSec != 120 || !got.chatBehind() {
		t.Errorf("record %+v, want incomplete at 120 with its chat still behind", got)
	}
	if data := readChatFixture(t, filepath.Join(s.dir, stagedChatName)); data.MessageCount != 4 {
		t.Errorf("chat holds %d comments, want the 4 of [100,120)", data.MessageCount)
	}
	if calls := c.callList(); len(calls) != 1 || calls[0].ToSec != 120 {
		t.Errorf("calls %+v, want one to 120", calls)
	}
}

// TestFailedChatIsRetriedOnALaterLook: a failed chat fetch is logged at Warn,
// leaves the video's record and the backoff alone, and is fetched by the next
// look though the stretch's video is complete.
//
// Mutants: a chat failure arming the backoff; the failure routed through the
// video's failure line; complete spans not walked; ChatToSec saved on failure.
func TestFailedChatIsRetriedOnALaterLook(t *testing.T) {
	r, c := chatRig(t)
	c.fail = 1
	s := r.stageHole(t)
	r.begin(t)
	r.e.partStarted()
	waitFor(t, "the failed chat", func() bool { return r.logged("[TwitchGapFill] stretch chat failed; retried on the next look") })
	first := r.record(t, s)
	if !first.Complete || first.ChatToSec != 0 {
		t.Errorf("after the failure: %+v, want the video complete and no chat", first)
	}
	if got := r.backoffs(); len(got) != 0 {
		t.Errorf("backoffs %v after a chat failure alone, want none", got)
	}
	if _, failed := r.jlog.field("gap-fill: the early fetch failed; it tries again later", "err"); failed {
		t.Error("the chat failure was logged as the video's")
	}
	r.e.partStarted()
	waitFor(t, "the retried chat", func() bool { return r.record(t, s).ChatToSec != 0 })
	r.e.stop()
	got := r.record(t, s)
	if got.ChatToSec != got.NextSec || got.Duration != first.Duration || got.Bytes != first.Bytes {
		t.Errorf("after the retry: %+v, want chat to %v and the video as it was", got, got.NextSec)
	}
	if n := len(c.callList()); n != 2 {
		t.Errorf("%d chat calls, want 2", n)
	}
}

// TestChatOffFetchesNoChat: a capture that does not record chat fetches none
// and says so in wanted.json.
//
// Mutants: the chat setting ignored; wanted.json without the flag.
func TestChatOffFetchesNoChat(t *testing.T) {
	r, c := chatRig(t)
	off := false
	r.chat = &off
	s := r.stageHole(t)
	r.begin(t)
	r.e.partStarted()
	waitFor(t, "the video", func() bool { return r.record(t, s).Complete })
	r.e.stop()
	if n := len(c.callList()); n != 0 {
		t.Errorf("%d chat calls on a chat-off capture", n)
	}
	data, err := os.ReadFile(filepath.Join(r.dir, gapFillDir, gapWantedFile))
	if err != nil || !strings.Contains(string(data), `"chat":false`) {
		t.Errorf("wanted.json = %s (%v), want \"chat\":false", data, err)
	}
	if spans, chat := readWanted(r.dir); len(spans) != 1 || chat == nil || *chat {
		t.Errorf("readWanted = %v, %v; want one span and chat off", spans, chat)
	}
}

// TestWantedReadsTheBareArray: a wanted.json written before the chat flag (a
// bare list) still reads, with the flag unknown.
//
// Mutant: only the object form read (the progress line vanishes across the
// upgrade).
func TestWantedReadsTheBareArray(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, gapFillDir), 0o755); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal([]gapSpan{lostSpan(1000, 2000), lostSpan(3000, 4000)})
	writeFixtureFile(t, filepath.Join(dir, gapFillDir, gapWantedFile), string(b))
	if got := readWantedSpans(dir); len(got) != 2 {
		t.Errorf("readWantedSpans = %v, want two", got)
	}
	if _, chat := readWanted(dir); chat != nil {
		t.Errorf("chat = %v, want unknown", *chat)
	}
	if err := writeWantedSpans(dir, []gapSpan{lostSpan(1000, 2000)}, true); err != nil {
		t.Fatal(err)
	}
	if spans, chat := readWanted(dir); len(spans) != 1 || chat == nil || !*chat {
		t.Errorf("readWanted = %v, %v; want one span and chat on", spans, chat)
	}
}

// TestStaleChatFileIsRewrittenWhole: a comments.json left by a crash before
// its record was saved is replaced, not appended to.
//
// Mutant: the fetch appending to the file there.
func TestStaleChatFileIsRewrittenWhole(t *testing.T) {
	c := &chatFake{msgs: []float64{100, 110, 120}}
	f := &twitchGapFiller{logger: &captureLogger{}, vodChat: c.fetch}
	s := stageSpan(t, t.TempDir(), stagedSpan{Span: lostSpan(1000, 31000), VodID: "555", Variant: "chunked",
		VodFromSec: 100, VodToSec: 130, NextSec: 130, Duration: 30, MediaFromSec: 100, Complete: true}, "[v10][v11][v12]")
	writeFixtureFile(t, filepath.Join(s.dir, stagedChatName), `{"messages":[{"id":"stale"}]} trailing`)
	if err := f.fetchSpanChat(context.Background(), s, chatVod{ID: "555", Final: true}); err != nil {
		t.Fatal(err)
	}
	data := readChatFixture(t, filepath.Join(s.dir, stagedChatName))
	if data.MessageCount != 3 || len(data.Messages) != 3 || data.Messages[0].ID == "stale" {
		t.Errorf("chat %+v, want the 3 new comments alone", data)
	}
	if got, _ := readSpanRecord(s.dir); got.ChatToSec != 130 {
		t.Errorf("ChatToSec %v, want 130", got.ChatToSec)
	}
}

// TestCommentsFileIsNotTheChatCapture: a stretch's comments.json is never
// taken for the live chat capture.
//
// Mutant: the stretch's chat named chat.json.
func TestCommentsFileIsNotTheChatCapture(t *testing.T) {
	dir := t.TempDir()
	writeFixtureFile(t, filepath.Join(dir, gapFillDir, "1", stagedChatName), `{}`)
	if got := findKeptChatCapture(dir); got != "" {
		t.Errorf("findKeptChatCapture = %q, want none", got)
	}
	if isChatCaptureFile(stagedChatName) {
		t.Errorf("isChatCaptureFile(%q) = true", stagedChatName)
	}
}

// TestLegacyPlanFollowsSegmentChat: a plan written before the flag counts as
// chat on when any segment has chat; one with the flag follows it.
//
// Mutants: a nil flag read as off, or as on; the flag ignored.
func TestLegacyPlanFollowsSegmentChat(t *testing.T) {
	with := []database.Segment{{ChatFile: ""}, {ChatFile: "part.chat.json"}}
	without := []database.Segment{{}, {}}
	on, off := true, false
	for _, tc := range []struct {
		chat *bool
		segs []database.Segment
		want bool
	}{
		{nil, with, true},
		{nil, without, false},
		{&on, without, true},
		{&off, with, false},
	} {
		if got := planCapturesChat(&twitchGapFillPlan{Chat: tc.chat}, tc.segs); got != tc.want {
			t.Errorf("planCapturesChat(chat %v, %d with chat) = %v, want %v", tc.chat, len(tc.segs), got, tc.want)
		}
	}
	if !planCapturesChat(nil, with) || planCapturesChat(nil, without) {
		t.Error("a nil plan does not follow the segments")
	}
}

// TestPlanRecordsTheChatSetting: the finalize's plan records the capture's
// chat setting, and none when it is not known.
//
// Mutant: Chat left nil on a live capture's plan.
func TestPlanRecordsTheChatSetting(t *testing.T) {
	job := &database.Job{ID: "tw_p", StreamStartTime: gapStart.Format(time.RFC3339)}
	on := true
	for _, tc := range []struct {
		chat *bool
		want string
	}{{&on, "true"}, {nil, "<nil>"}} {
		v := &TwitchVariantInfo{ChannelLogin: "streamer", DownloadChat: tc.chat}
		plan := gapFillPlanOf(job, v, gapStart, nil, nil, false, gapStart)
		got := "<nil>"
		if plan.Chat != nil {
			got = strconv.FormatBool(*plan.Chat)
		}
		if got != tc.want {
			t.Errorf("plan.Chat = %s, want %s", got, tc.want)
		}
	}
}

// TestStopDuringChatFetchWritesNothing: stop() during a chat fetch returns
// with no comments.json written and the record as it was.
//
// Mutants: a late write renamed into place; ChatToSec saved after the cancel.
func TestStopDuringChatFetchWritesNothing(t *testing.T) {
	r, c := chatRig(t)
	entered := make(chan struct{})
	var once sync.Once
	c.block = func(ctx context.Context) {
		once.Do(func() { close(entered) })
		<-ctx.Done()
	}
	s := r.stageHole(t)
	r.begin(t)
	r.e.partStarted()
	within(t, entered, "the chat fetch")
	before := r.record(t, s)
	r.e.stop()
	if _, err := os.Stat(filepath.Join(s.dir, stagedChatName)); !os.IsNotExist(err) {
		t.Errorf("comments.json after stop: %v", err)
	}
	entries, _ := os.ReadDir(s.dir)
	for _, e := range entries {
		if e.Name() != gapMediaFile && e.Name() != gapSpanFile {
			t.Errorf("left %s in the stretch's directory", e.Name())
		}
	}
	if after := r.record(t, s); !reflect.DeepEqual(after, before) || after.ChatToSec != 0 {
		t.Errorf("record %+v after stop, want %+v", after, before)
	}
}

// TestStretchChatSkipsARefusedRange: comments inside a refused range are
// dropped; later ones move back past every refused range the mux closes (one
// of muxClosedHoleSec or more, or one at the media's start) and keep their
// time past a shorter one.
//
// Mutants: comments inside a range kept; a short range shifted; a long range
// not shifted; the start range not closed; MessageCount left stale.
func TestStretchChatSkipsARefusedRange(t *testing.T) {
	t.Run("recorded media start", func(t *testing.T) {
		c := &chatFake{msgs: []float64{105, 115, 125, 132, 140}}
		f := &twitchGapFiller{logger: &captureLogger{}, vodChat: c.fetch}
		s := stageSpan(t, t.TempDir(), stagedSpan{Span: lostSpan(1000, 61000), VodID: "555", Variant: "chunked",
			VodFromSec: 102, VodToSec: 160, NextSec: 160, Duration: 46, RefusedSec: 14, MediaFromSec: 100,
			Refused: [][2]float64{{110, 120}, {130, 134}}, Complete: true}, "media")
		if err := f.fetchSpanChat(context.Background(), s, chatVod{ID: "555", Final: true}); err != nil {
			t.Fatal(err)
		}
		data := readChatFixture(t, filepath.Join(s.dir, stagedChatName))
		var got []int64
		for _, m := range data.Messages {
			got = append(got, m.OffsetMs)
		}
		if fmt.Sprint(got) != "[5000 15000 30000]" || data.MessageCount != 3 {
			t.Errorf("offsets %v (count %d), want [5000 15000 30000]", got, data.MessageCount)
		}
		if calls := c.callList(); calls[0].FromSec != 100 || calls[0].BaseSec != 100 {
			t.Errorf("call %+v, want from and base 100", calls[0])
		}
	})
	t.Run("derived media start", func(t *testing.T) {
		// Staged before MediaFromSec: the base is derived, and a refused
		// range there is the media's start, which the mux closes.
		c := &chatFake{msgs: []float64{102, 106, 120}}
		f := &twitchGapFiller{logger: &captureLogger{}, vodChat: c.fetch}
		s := stageSpan(t, t.TempDir(), stagedSpan{Span: lostSpan(1000, 31000), VodID: "555", Variant: "chunked",
			VodFromSec: 103, VodToSec: 130, NextSec: 130, Duration: 26, RefusedSec: 4,
			Refused: [][2]float64{{100, 104}}, Complete: true}, "media")
		if err := f.fetchSpanChat(context.Background(), s, chatVod{ID: "555", Final: true}); err != nil {
			t.Fatal(err)
		}
		data := readChatFixture(t, filepath.Join(s.dir, stagedChatName))
		var got []int64
		for _, m := range data.Messages {
			got = append(got, m.OffsetMs)
		}
		if fmt.Sprint(got) != "[2000 16000]" {
			t.Errorf("offsets %v, want [2000 16000]", got)
		}
	})
}

// TestMediaBase: the base is MediaFromSec when recorded, else derived from
// the record and capped at VodFromSec.
//
// Mutants: VodFromSec used though MediaFromSec is recorded; RefusedSec left
// out of the derivation; the cap missing.
func TestMediaBase(t *testing.T) {
	for _, tc := range []struct {
		s    stagedSpan
		want float64
	}{
		{stagedSpan{VodFromSec: 143, MediaFromSec: 150, NextSec: 170, Duration: 20, RefusedSec: 10}, 150}, // segment 14 refused
		{stagedSpan{VodFromSec: 143, NextSec: 170, Duration: 20, RefusedSec: 10}, 140},
		{stagedSpan{VodFromSec: 143, NextSec: 170, Duration: 0}, 143},
		{stagedSpan{VodFromSec: 0, NextSec: 30, Duration: 30}, 0},
	} {
		if got := tc.s.mediaBase(); got != tc.want {
			t.Errorf("mediaBase(%+v) = %v, want %v", tc.s, got, tc.want)
		}
	}
}

// TestChatBehind: a stretch's chat is behind while it covers less than the
// media fetched.
//
// Mutants: a span with no media counted; the slack dropped.
func TestChatBehind(t *testing.T) {
	for _, tc := range []struct {
		s    stagedSpan
		want bool
	}{
		{stagedSpan{VodFromSec: 100, NextSec: 130, Bytes: 5}, true},
		{stagedSpan{VodFromSec: 100, NextSec: 130, ChatToSec: 120, Bytes: 5}, true},
		{stagedSpan{VodFromSec: 100, NextSec: 130, ChatToSec: 129.995, Bytes: 5}, false},
		{stagedSpan{VodFromSec: 100, NextSec: 0}, false},
		{stagedSpan{VodFromSec: 100, NextSec: 120, RefusedSec: 20}, false}, // refused alone: no media
	} {
		if got := tc.s.chatBehind(); got != tc.want {
			t.Errorf("chatBehind(%+v) = %v, want %v", tc.s, got, tc.want)
		}
	}
}

// TestFetchSpanRecordsMediaStartAndRefusedRanges: the after-stream fetch
// records where its media begins (the first segment written) and each
// refused VOD range, adjacent ones merged.
//
// Mutants: MediaFromSec set at a refused segment or overwritten later;
// ranges not merged; a range not recorded.
func TestFetchSpanRecordsMediaStartAndRefusedRanges(t *testing.T) {
	f, s, pl := fetchRig(t, 50)
	f.refuse = map[string]bool{
		"https://vod.example/chunked/0.ts":       true,
		"https://vod.example/chunked/2-muted.ts": true,
		"https://vod.example/chunked/3.ts":       true,
	}
	if err := f.filler.fetchSpan(context.Background(), s, pl, spanFetchOpts{}); err != nil {
		t.Fatal(err)
	}
	r := savedSpan(t, s)
	if r.MediaFromSec != 10 || fmt.Sprint(r.Refused) != "[[0 10] [20 40]]" || r.RefusedSec != 30 {
		t.Errorf("record %+v, want media from 10, refused [0,10) and [20,40)", r)
	}
}

// TestMuxClosedHoleSecMatchesFFmpeg runs the real MuxCopy over two segments
// with a hole between them: a hole just under muxClosedHoleSec keeps its time,
// one of muxClosedHoleSec closes up. A future FFmpeg that moves its threshold
// fails here. Skipped without ffmpeg.
func TestMuxClosedHoleSecMatchesFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not on PATH")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not on PATH")
	}
	encoders, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output()
	if err != nil || !strings.Contains(string(encoders), " libx264 ") || !strings.Contains(string(encoders), " aac ") {
		t.Skip("ffmpeg lacks the libx264 or aac encoder")
	}
	dir := t.TempDir()
	seg := func(name string, at float64) string {
		p := filepath.Join(dir, name)
		out, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
			"-f", "lavfi", "-i", "testsrc=size=160x120:rate=30", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
			"-t", "2", "-c:v", "libx264", "-g", "30", "-c:a", "aac", "-output_ts_offset", strconv.FormatFloat(at, 'f', 3, 64),
			"-f", "mpegts", p).CombinedOutput()
		if err != nil {
			t.Fatalf("ffmpeg: %v: %s", err, out)
		}
		return p
	}
	first := seg("a.ts", 10)
	m := engine.NewMuxer("", slog.New(slog.DiscardHandler))
	for _, tc := range []struct {
		hole float64
		want float64 // output seconds
	}{
		{4, 8},
		{muxClosedHoleSec - 0.1, 4 + muxClosedHoleSec - 0.1},
		{muxClosedHoleSec, 4},
	} {
		second := seg(fmt.Sprintf("b%.1f.ts", tc.hole), 12+tc.hole)
		media := filepath.Join(dir, fmt.Sprintf("media%.1f.bin", tc.hole))
		a, _ := os.ReadFile(first)
		b, _ := os.ReadFile(second)
		if err := os.WriteFile(media, append(a, b...), 0o644); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(dir, fmt.Sprintf("out%.1f.mp4", tc.hole))
		if err := m.MuxCopy(context.Background(), media, "", out); err != nil {
			t.Fatal(err)
		}
		probe, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", out).Output()
		if err != nil {
			t.Fatal(err)
		}
		got, err := strconv.ParseFloat(strings.TrimSpace(string(probe)), 64)
		if err != nil {
			t.Fatal(err)
		}
		if !near(got, tc.want, 0.2) {
			t.Errorf("a %.1f s hole muxes to %.3f s, want about %.1f s", tc.hole, got, tc.want)
		}
	}
}

// TestEdgeChatIsFetchedAgainOnceTheVodGrows: chat fetched up to a growing
// VOD's edge counts only as far as chatEdgeMargin short of it, so the stretch
// stays behind, and a later look, the VOD longer, fetches it again whole and
// completes it.
//
// Mutants: ChatToSec = NextSec while live (never refetched); the margin left
// out; the file appended to on the second fetch.
func TestEdgeChatIsFetchedAgainOnceTheVodGrows(t *testing.T) {
	r, c := chatRig(t)
	s := r.stageHole(t)
	r.segs = 13 // the VOD ends where the stretch does
	r.begin(t)
	r.e.partStarted()
	waitFor(t, "the first chat", func() bool { return len(c.callList()) == 1 && r.record(t, s).Complete })
	waitFor(t, "the first chat saved", func() bool { _, err := os.Stat(filepath.Join(s.dir, stagedChatName)); return err == nil })
	if got := r.record(t, s); !got.chatBehind() || got.ChatToSec >= 130 {
		t.Fatalf("after a fetch at the edge: %+v, want its chat still behind", got)
	}
	r.mu.Lock()
	r.segs = 30
	r.mu.Unlock()
	r.e.partStarted()
	waitFor(t, "the chat completed", func() bool { return r.record(t, s).ChatToSec == 130 })
	r.e.stop()
	calls := c.callList()
	if len(calls) != 2 || calls[1].FromSec != 100 || calls[1].ToSec != 130 {
		t.Errorf("calls %+v, want a second whole fetch of [100,130)", calls)
	}
	if data := readChatFixture(t, filepath.Join(s.dir, stagedChatName)); data.MessageCount != 6 {
		t.Errorf("chat holds %d comments, want the 6 of [100,130) once", data.MessageCount)
	}
}

// TestChatToSecIsCappedWhileLive: while the VOD grows, the chat counts only
// to chatEdgeMargin short of the VOD's length at the look; a final VOD's to
// NextSec.
//
// Mutants: the cap applied to a final VOD; the cap missing while live.
func TestChatToSecIsCappedWhileLive(t *testing.T) {
	for _, tc := range []struct {
		vod  chatVod
		want float64
	}{
		{chatVod{ID: "555", VodSec: 200}, 80},
		{chatVod{ID: "555", VodSec: 600}, 130},
		{chatVod{ID: "555", VodSec: 200, Final: true}, 130},
	} {
		c := &chatFake{msgs: []float64{100, 110}}
		f := &twitchGapFiller{logger: &captureLogger{}, vodChat: c.fetch}
		s := stageSpan(t, t.TempDir(), stagedSpan{Span: lostSpan(1000, 31000), VodID: "555", Variant: "chunked",
			VodFromSec: 100, VodToSec: 130, NextSec: 130, Duration: 30, MediaFromSec: 100, Complete: true}, "media")
		if err := f.fetchSpanChat(context.Background(), s, tc.vod); err != nil {
			t.Fatal(err)
		}
		if got, _ := readSpanRecord(s.dir); got.ChatToSec != tc.want {
			t.Errorf("%+v: ChatToSec %v, want %v", tc.vod, got.ChatToSec, tc.want)
		}
		if calls := c.callList(); calls[0].ToSec != 130 {
			t.Errorf("%+v: fetched to %v, want 130 whatever the cap", tc.vod, calls[0].ToSec)
		}
	}
}

// chatWalkRig stages complete stretches at the given VOD offsets (20 s each)
// and a fetcher whose wall clock reads now seconds into the broadcast, for
// lookChat called directly.
func chatWalkRig(t *testing.T, now float64, from ...float64) (*earlyRig, *chatFake, []*stagedSpan) {
	r, c := chatRig(t)
	start := r.start.Format(time.RFC3339)
	var spans []*stagedSpan
	for i, at := range from {
		spans = append(spans, stageSpan(t, r.dir, stagedSpan{Span: gapSpan{FromMs: r.at(at).UnixMilli(), ToMs: r.at(at + 20).UnixMilli(), Kind: gapKindLost, AfterPart: i},
			StreamStart: start, VodID: "555", Variant: "chunked", VodFromSec: at, VodToSec: at + 20, NextSec: at + 20,
			Duration: 20, MediaFromSec: at, Complete: true}, "media"))
	}
	r.e = newEarlyGapFetcher(r.f, &JobContext{Job: &database.Job{ID: "tw_early"}, StagingDir: r.dir, Logger: r.jlog},
		&TwitchVariantInfo{ChannelLogin: "streamer", DownloadChat: r.chat}, r.start)
	r.e.now = func() time.Time { return r.start.Add(time.Duration(now * float64(time.Second))) }
	return r, c, spans
}

// chatFailures counts the lookChat failure lines logged.
func (r *earlyRig) chatFailures() int {
	n := 0
	for _, l := range r.jlog.lines() {
		if len(l) > 0 && l[0] == "[TwitchGapFill] stretch chat failed; retried on the next look" {
			n++
		}
	}
	return n
}

// TestLookChatGoesOnPastASpanFailure: a span's failed chat fetch does not end
// the look's chat walk; an answer for the whole VOD (gone, integrity refused,
// login expired) does. Each span's failure is logged once per fetcher, not at
// every look.
//
// Mutants: the walk ending at the first failure; the walk going on past a
// VOD-level answer; the failure logged at every look.
func TestLookChatGoesOnPastASpanFailure(t *testing.T) {
	r, c, _ := chatWalkRig(t, 600, 100, 140)
	c.fail = 100
	r.e.lookChat(context.Background())
	if calls := c.callList(); len(calls) != 2 || calls[0].FromSec != 100 || calls[1].FromSec != 140 {
		t.Errorf("calls %+v, want both spans'", calls)
	}
	r.e.lookChat(context.Background())
	if n := len(c.callList()); n != 4 {
		t.Errorf("%d calls after two looks, want 4", n)
	}
	if n := r.chatFailures(); n != 2 {
		t.Errorf("the failure was logged %d times over two looks, want once per span (2)", n)
	}

	for _, vodErr := range []error{fmt.Errorf("page: %w", twitch.ErrVodCommentsVideoGone), twitch.ErrIntegrityRefused, twitch.ErrTwitchAuthExpired} {
		r, c, _ := chatWalkRig(t, 600, 100, 140)
		c.fail, c.failErr = 100, vodErr
		r.e.lookChat(context.Background())
		if calls := c.callList(); len(calls) != 1 {
			t.Errorf("%v: calls %+v, want the oldest span's alone", vodErr, calls)
		}
	}
}

// TestLookChatSkipsASpanItCannotAdvance: while the VOD grows, a span whose
// chat is counted up to the edge cap is fetched again only once the cap can
// move past what is recorded; a look that could not advance it fetches
// nothing (a multi-hour opening is a thousand pages), and arms the edge wake.
//
// Mutants: no skip (a fetch at every look); the skip not arming the wake;
// a span the cap has moved past skipped too; a span with no chat file yet
// skipped (TestPartlyFetchedStretchHasChat).
func TestLookChatSkipsASpanItCannotAdvance(t *testing.T) {
	// The wall clock 215 s in: the VOD about 200 s long, its chat counted to 80.
	r, c, spans := chatWalkRig(t, 215, 100)
	writeStagedChat(t, spans[0], `{"platform":"twitch","messageCount":0,"messages":[]}`)
	if err := spans[0].update(func() { spans[0].ChatToSec = 80 }); err != nil {
		t.Fatal(err)
	}
	r.e.lookChat(context.Background())
	if calls := c.callList(); len(calls) != 0 {
		t.Errorf("calls %+v: the cap could not move past 80", calls)
	}
	if !r.e.edgeCapped {
		t.Error("a span left behind at the edge armed no wake")
	}
	r.e.now = func() time.Time { return r.start.Add(250 * time.Second) } // the cap at 115
	r.e.lookChat(context.Background())
	if calls := c.callList(); len(calls) != 1 {
		t.Errorf("calls %+v, want one once the cap can move", calls)
	}
	if got := r.record(t, spans[0]); got.ChatToSec != 115 {
		t.Errorf("ChatToSec %v, want 115", got.ChatToSec)
	}
}

// TestLookChatReadsTheVodOnAMiss: a span resumed after a capture restart has
// no VOD metadata from this fetcher; its chat look reads the VOD once, so
// the channel id (third-party emotes), the names and the VOD's start are the
// VOD's own.
//
// Mutants: no read (no channel id); a read for every span.
func TestLookChatReadsTheVodOnAMiss(t *testing.T) {
	r, c, _ := chatWalkRig(t, 600, 100, 140)
	created := r.start.Add(7 * time.Second)
	reads := 0
	r.f.vodInfo = func(_ context.Context, id string) (*twitch.TwitchVodInfo, error) {
		reads++
		return &twitch.TwitchVodInfo{VodID: id, IsRecording: true, ChannelID: "77", ChannelLogin: "streamer",
			ChannelDisplayName: "Streamer", CreatedAt: created.Format(time.RFC3339)}, nil
	}
	r.e.lookChat(context.Background())
	r.e.lookChat(context.Background())
	if reads != 1 {
		t.Errorf("the VOD was read %d times, want once", reads)
	}
	calls := c.callList()
	if len(calls) != 2 {
		t.Fatalf("calls %+v, want two", calls)
	}
	for _, o := range calls {
		if o.ChannelID != "77" || o.ChannelName != "Streamer" || o.VodStartMs != created.UnixMilli() {
			t.Errorf("call %+v, want the VOD's channel and start", o)
		}
	}
}

// TestNoChatFetchMeansNoChatWalk: a filler without a chat fetch walks no
// chat, though the capture records chat.
//
// Mutant: lookChat run with a nil vodChat (every span logged as failed).
func TestNoChatFetchMeansNoChatWalk(t *testing.T) {
	r, _ := chatRig(t)
	r.f.vodChat = nil
	s := r.stageHole(t)
	r.begin(t)
	r.e.partStarted()
	waitFor(t, "the video", func() bool { return r.record(t, s).Complete })
	r.e.stop()
	if r.logged("[TwitchGapFill] stretch chat failed; retried on the next look") {
		t.Error("a chat walk ran with no chat fetch")
	}
}

// TestEdgeChatWakesTheFetcher: a look whose chat fetch was capped at the
// live edge arms one wake chatEdgeMargin later, so the stretch's chat is
// fetched again while live without waiting for a new part. A look that caps
// nothing arms none; stop stops the timer.
//
// Mutants: no wake armed (the chat stays behind); a wake armed after every
// look (a second arm); the timer not stopped when the fetcher stops.
func TestEdgeChatWakesTheFetcher(t *testing.T) {
	r, c := chatRig(t)
	s := r.stageHole(t)
	r.segs = 13 // the VOD ends where the stretch does
	var mu sync.Mutex
	var arms []time.Duration
	stops := 0
	fire := make(chan time.Time, 1)
	r.edgeTimer = func(d time.Duration) (<-chan time.Time, func() bool) {
		mu.Lock()
		defer mu.Unlock()
		arms = append(arms, d)
		return fire, func() bool { mu.Lock(); stops++; mu.Unlock(); return true }
	}
	armed := func() int { mu.Lock(); defer mu.Unlock(); return len(arms) }
	r.begin(t)
	r.e.partStarted()
	waitFor(t, "the first chat", func() bool { return len(c.callList()) == 1 && r.record(t, s).Complete })
	waitFor(t, "the wake armed", func() bool { return armed() == 1 })
	if got := r.record(t, s); !got.chatBehind() {
		t.Fatalf("after a fetch at the edge: %+v, want its chat behind", got)
	}
	mu.Lock()
	if arms[0] != chatEdgeMargin {
		t.Errorf("wake armed for %v, want %v", arms[0], chatEdgeMargin)
	}
	mu.Unlock()
	r.mu.Lock()
	r.segs = 30
	r.mu.Unlock()
	fire <- time.Now()
	waitFor(t, "the chat completed", func() bool { return r.record(t, s).ChatToSec == 130 })
	r.e.stop()
	if n := armed(); n != 1 {
		t.Errorf("armed %d times, want once: the second look capped nothing", n)
	}
	if len(c.callList()) != 2 {
		t.Errorf("chat calls %+v, want two", c.callList())
	}
	mu.Lock()
	defer mu.Unlock()
	if stops == 0 {
		t.Error("the timer was not stopped")
	}
}
