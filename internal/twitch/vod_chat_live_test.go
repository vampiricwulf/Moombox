package twitch

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestLiveTwitchVodChatPagesPastTheFirstPage is the live gate for VOD chat
// paging without a signed-in session.
//
// WHY A LIVE GATE. On 2026-12-11 Twitch answered every anonymous cursor
// request for VOD chat with "failed integrity check" and served offset
// requests. A fixture cannot see Twitch change that either way: if offset
// paging stopped being served, or cursors came back, a recorded reply would
// keep passing. This reads a real recording VOD, anonymously, and asserts the
// shared pager gets past the first pages, then that FetchVodChatRange writes a
// parseable file whose comments all sit inside the asked range.
//
// WHAT IT ASSERTS:
//   - more than 2 pages are read from offset 0;
//   - offsets never go backwards across pages, and no comment id repeats;
//   - FetchVodChatRange over [60, 120) writes a file that parses, with every
//     offsetMs in [0, 60000).
//
// It skips, with the reason, when the channel is not live, no archive VOD of
// the broadcast is listed, the VOD cannot be read anonymously, or its first
// minutes carry too little chat to page through.
//
// WHAT IT NEVER PRINTS. A URL or a token. Counts only.
//
// Enable with:
//
//	MOOMBOX_LIVE_TWITCH_TEST=1
//	MOOMBOX_LIVE_TWITCH_CHANNEL=<login of a channel that is LIVE right now>
//
// Always run with -count=1.
func TestLiveTwitchVodChatPagesPastTheFirstPage(t *testing.T) {
	if os.Getenv("MOOMBOX_LIVE_TWITCH_TEST") != "1" {
		t.Skip("set MOOMBOX_LIVE_TWITCH_TEST=1 to run the live Twitch VOD chat paging gate")
	}
	channel := os.Getenv("MOOMBOX_LIVE_TWITCH_CHANNEL")
	if channel == "" {
		t.Skip("set MOOMBOX_LIVE_TWITCH_CHANNEL=<login of a channel that is live right now> to run the live Twitch VOD chat paging gate")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	lg := &testLogger{}
	api := NewAPI(lg)

	info, err := api.GetStreamInfo(ctx, channel, "")
	if err != nil {
		t.Fatalf("GetStreamInfo failed: %v", err)
	}
	if info == nil || !info.IsLive {
		t.Skipf("%s is not live right now; nothing to measure", channel)
	}
	startedAt, err := time.Parse(time.RFC3339, info.StartedAt)
	if err != nil {
		t.Skipf("the stream has no usable start time (%q)", info.StartedAt)
	}
	vodID, err := api.ArchiveVodBetween(ctx, channel, startedAt, time.Now(), "")
	if err != nil {
		t.Skipf("the channel's archive VODs could not be listed: %v", err)
	}
	if vodID == "" {
		t.Skip("no archive VOD of this broadcast is listed")
	}
	vod, err := api.GetVodInfo(ctx, vodID, "")
	if err != nil || vod == nil {
		t.Skipf("the archive VOD could not be read anonymously: %v", err)
	}
	t.Logf("recording VOD: isRecording=%v durationSec=%d", vod.IsRecording, vod.Duration)

	// Page from offset 0 through the shared pager, anonymously.
	pager := newVodCommentPager(func(ctx context.Context, offsetSec float64, cursor string) ([]VodCommentEdge, bool, error) {
		return api.GetVodComments(ctx, vodID, offsetSec, cursor, "")
	}, 0, "", lg)
	const wantPages = 3
	pages, total := 0, 0
	seen := map[string]bool{}
	last := -1.0
	for pages < wantPages+1 {
		edges, done, err := pager.next(ctx)
		if err != nil {
			t.Fatalf("page %d failed: %v", pages+1, err)
		}
		pages++
		for _, e := range edges {
			if seen[e.ID] {
				t.Errorf("comment id repeated across pages (page %d)", pages)
			}
			seen[e.ID] = true
			if e.ContentOffsetSeconds < last {
				t.Errorf("offset went backwards: %.1f after %.1f (page %d)", e.ContentOffsetSeconds, last, pages)
			}
			last = e.ContentOffsetSeconds
			total++
		}
		if done {
			break
		}
	}
	t.Logf("paged %d pages, %d comments, last offset %.0f s, skipped seconds %d, by offset %v",
		pages, total, last, pager.skippedSeconds(), pager.byOffset)
	if pages <= 2 {
		t.Skipf("only %d pages of chat within reach; too quiet a channel to show paging", pages)
	}

	out := filepath.Join(t.TempDir(), "range.chat.json")
	n, err := FetchVodChatRange(ctx, api, VodChatRangeOptions{
		VodID:          vodID,
		ChannelLogin:   channel,
		ChannelName:    channel,
		FromSec:        60,
		ToSec:          120,
		BaseSec:        60,
		RecordingStart: startedAt.Add(60 * time.Second),
		OutputPath:     out,
	}, lg)
	if err != nil {
		t.Fatalf("FetchVodChatRange [60,120) failed: %v", err)
	}
	var data TwitchChatData
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("range file not written: %v", err)
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		t.Fatalf("range file does not parse: %v", err)
	}
	if len(data.Messages) != n || data.MessageCount != n {
		t.Errorf("count mismatch: returned %d, messageCount %d, messages %d", n, data.MessageCount, len(data.Messages))
	}
	for _, m := range data.Messages {
		if m.OffsetMs < 0 || m.OffsetMs >= 60000 {
			t.Errorf("offsetMs %d outside [0, 60000)", m.OffsetMs)
		}
	}
	t.Logf("range [60,120): %d comments", n)
}
