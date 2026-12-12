package worker

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/twitch"
	"github.com/vampiricwulf/Moombox/internal/utils"
)

// A recovered stretch carries the archive VOD's chat replay for what its media
// holds, fetched beside its video: while the stream is live by the early
// fetcher's looks (lookChat), so it survives the VOD being deleted as the
// video does. Chat never holds up the video: a failed fetch is logged and
// tried again at a later look, and counts against nothing the video counts.

// stagedChatName is a stretch's chat file in gapfill/<n>/. Never chat.json:
// findKeptChatCapture and isChatCaptureFile take any chat.json in staging for
// the live chat capture.
const stagedChatName = "comments.json"

// stagedChatFetchName is where a chat fetch writes before its file replaces
// stagedChatName, so a fetch stopped part-way never leaves a file there.
const stagedChatFetchName = stagedChatName + ".fetch"

// muxClosedHoleSec is the shortest hole in a stretch's media that the part's
// mux closes up. MuxCopy reads the concatenated MPEG-TS as one discontinuous
// stream, and FFmpeg re-bases a timestamp jump past its mpegts DTS-jump
// threshold (dts_delta_threshold, 10 s): measured 2026-12-11, a hole of 4, 6,
// 8, 9, 9.5 or 9.9 s kept its time in the part, one of 10, 11 or 20 s closed
// up entirely (TestMuxClosedHoleSecMatchesFFmpeg). A refused Twitch VOD
// segment is 10 s, so one refused segment closes the timeline.
const muxClosedHoleSec = 10.0

// chatEdgeMargin is how far short of a recording VOD's length its chat replay
// is counted as whole. Measured 2026-12-11: Twitch serves the replay of a VOD
// still recording, but only to within about 2 minutes of the live edge, so
// chat fetched nearer than this is fetched again (whole) at a later look.
const chatEdgeMargin = 2 * time.Minute

// mediaBase is the VOD offset that is time 0 of the part s's media becomes:
// the first segment written to it (MuxCopy starts the part there), which is
// up to a segment before VodFromSec. A record staged before MediaFromSec was
// kept derives it as the start of the segments fetched or refused, capped at
// VodFromSec; that is also exact when the media starts at offset 0.
func (s *stagedSpan) mediaBase() float64 {
	if s.MediaFromSec > 0 {
		return s.MediaFromSec
	}
	return min(s.NextSec-s.Duration-s.RefusedSec, s.VodFromSec)
}

// chatBehind reports that s's chat covers less than its media holds.
func (s *stagedSpan) chatBehind() bool {
	return s.Bytes > 0 && s.ChatToSec < s.NextSec-0.01 && s.NextSec > s.VodFromSec
}

// chatVod is what a stretch's chat is fetched with: its VOD, the VOD's
// channel, the VOD's start (for each comment's wall-clock time) and the
// stretch's recording start.
type chatVod struct {
	ID, Login, Name, ChannelID string
	StartMs                    int64
	RecordingStart             func(s *stagedSpan) time.Time
	// Final: the VOD is complete, so its replay is whole to NextSec. While
	// it grows, the chat counts only to chatEdgeMargin short of VodSec, its
	// length at the look.
	Final  bool
	VodSec float64
}

// fetchSpanChat rewrites s's comments.json for [mediaBase, NextSec), placed
// from mediaBase and closed over the refused ranges the mux closes, then
// saves ChatToSec: NextSec for a final VOD, else no further than
// chatEdgeMargin short of vod.VodSec, so chat fetched near a growing VOD's
// edge stays behind and is fetched again. The file is replaced whole, or not at all: a
// fetch that fails or is stopped leaves the file and the record as they were.
// It writes nothing to the database.
func (f *twitchGapFiller) fetchSpanChat(ctx context.Context, s *stagedSpan, vod chatVod) error {
	if f.vodChat == nil {
		return errors.New("no chat fetch")
	}
	base, to := s.mediaBase(), s.NextSec
	tmp := filepath.Join(s.dir, stagedChatFetchName)
	_ = os.Remove(tmp)
	opts := twitch.VodChatRangeOptions{
		VodID: vod.ID, ChannelLogin: vod.Login, ChannelName: vod.Name, ChannelID: vod.ChannelID,
		FromSec: base, ToSec: to, BaseSec: base, VodStartMs: vod.StartMs, OutputPath: tmp,
	}
	if vod.RecordingStart != nil {
		opts.RecordingStart = vod.RecordingStart(s)
	}
	_, err := f.vodChat(ctx, opts)
	if err == nil {
		err = ctx.Err() // stop() came during the fetch: nothing replaces the file
	}
	if err == nil {
		err = placeStretchChat(tmp, base, s.Refused)
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(s.dir, stagedChatName))
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	covered := to
	if !vod.Final {
		covered = max(0, min(to, vod.VodSec-chatEdgeMargin.Seconds()))
	}
	return s.update(func() { s.ChatToSec = covered })
}

// placeStretchChat rewrites the chat file at path, placed from base, to the
// part's timeline over the refused ranges: a comment inside a range is
// dropped, and a later one moves back by each range before it that the mux
// closes (one of muxClosedHoleSec or more, or one where the media starts).
// A range shorter than that keeps its time in the part, so the comments
// after it keep theirs. With no range past base the file is left as it is.
func placeStretchChat(path string, base float64, refused [][2]float64) error {
	type hole struct {
		fromMs, toMs, closeMs int64
	}
	baseMs := int64(math.Round(base * 1000))
	var holes []hole
	for _, r := range refused {
		if r[1] <= base+vodSegmentSlack {
			continue // before the media: the fetch starts at base
		}
		h := hole{fromMs: int64(math.Round(r[0] * 1000)), toMs: int64(math.Round(r[1] * 1000))}
		if r[1]-r[0] >= muxClosedHoleSec-vodSegmentSlack || r[0] <= base+vodSegmentSlack {
			h.closeMs = h.toMs - max(h.fromMs, baseMs)
		}
		holes = append(holes, h)
	}
	if len(holes) == 0 {
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var data twitch.TwitchChatData
	if err := json.Unmarshal(raw, &data); err != nil {
		return err
	}
	kept := data.Messages[:0]
messages:
	for _, m := range data.Messages {
		at := baseMs + m.OffsetMs
		var shift int64
		for _, h := range holes {
			if at >= h.fromMs && at < h.toMs {
				continue messages
			}
			if at >= h.toMs {
				shift += h.closeMs
			}
		}
		m.OffsetMs -= shift
		kept = append(kept, m)
	}
	data.Messages = kept
	data.MessageCount = len(kept)
	return utils.WriteChatFileAtomic(path, &data)
}

// planCapturesChat reports whether plan's job captures chat: the plan's own
// record of the setting at the capture's start, or, for a plan written before
// it was recorded, whether any of the job's segments has chat.
func planCapturesChat(plan *twitchGapFillPlan, segs []database.Segment) bool {
	if plan != nil && plan.Chat != nil {
		return *plan.Chat
	}
	for _, s := range segs {
		if s.ChatFile != "" {
			return true
		}
	}
	return false
}
