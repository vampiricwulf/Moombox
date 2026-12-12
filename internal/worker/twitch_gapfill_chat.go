package worker

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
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

// chatFetchSuffix names where a chat fetch writes before its file replaces
// the chat file (stagedChatName, or a cut part's <partBase>.chat.json), so a
// fetch stopped part-way never leaves a file there.
const chatFetchSuffix = ".fetch"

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
// still recording, and comments were seen served within about 2 minutes of
// the live edge. The margin is a caution, not a claim that Twitch withholds
// newer comments: chat fetched nearer than this is fetched again (whole) at a
// later look.
const chatEdgeMargin = 2 * time.Minute

// chatTryBudget is how long the after-stream chat try may take in one look,
// and each cut part's chat fetch: a stretch's chat never holds up its video
// longer. When it runs out the stretch is added with the chat it already has
// and a cut part with none. A variable for a test.
var chatTryBudget = 3 * time.Minute

// gapChatOutOfTimeLine is the line for a chat try that ran out of
// chatTryBudget: the stretches or the part are added with what they have.
const gapChatOutOfTimeLine = "gap-fill: fetching the chat ran out of time; the part is added with the chat fetched so far"

// gapChatOtherVodLine is the line for a stretch staged from another archive
// VOD than the one the after-stream try fetches from: its offsets are that
// VOD's, so its chat is not tried and it is added with what it has.
const gapChatOtherVodLine = "gap-fill: a stretch was staged from another archive VOD; its chat was not tried"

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
	base, to := s.mediaBase(), s.NextSec
	var recStart time.Time
	if vod.RecordingStart != nil {
		recStart = vod.RecordingStart(s)
	}
	if err := f.fetchChatFile(ctx, vod, base, to, recStart, s.Refused, filepath.Join(s.dir, stagedChatName)); err != nil {
		return err
	}
	covered := to
	if !vod.Final {
		covered = max(0, min(to, vod.VodSec-chatEdgeMargin.Seconds()))
	}
	return s.update(func() { s.ChatToSec = covered })
}

// fetchChatFile writes dst with vod's chat replay for [base, to), placed from
// base and closed over the refused ranges the mux closes (placeStretchChat).
// It writes to dst + chatFetchSuffix first, so dst is replaced whole or not
// at all: a fetch that fails or whose ctx ended leaves dst as it was and no
// temp file. It writes nothing to the database.
func (f *twitchGapFiller) fetchChatFile(ctx context.Context, vod chatVod, base, to float64, recStart time.Time, refused [][2]float64, dst string) error {
	if f.vodChat == nil {
		return errors.New("no chat fetch")
	}
	tmp := dst + chatFetchSuffix
	_ = os.Remove(tmp)
	opts := twitch.VodChatRangeOptions{
		VodID: vod.ID, ChannelLogin: vod.Login, ChannelName: vod.Name, ChannelID: vod.ChannelID,
		FromSec: base, ToSec: to, BaseSec: base, VodStartMs: vod.StartMs, RecordingStart: recStart, OutputPath: tmp,
	}
	_, err := f.vodChat(ctx, opts)
	if err == nil {
		err = ctx.Err() // stop() came during the fetch: nothing replaces the file
	}
	if err == nil {
		err = placeStretchChat(tmp, base, refused)
	}
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// newChatVod is what a stretch of VOD id fetches its chat with: the VOD's
// metadata when info has it (createdAt as the VOD's start), else the
// channel's login and the broadcast's start, which the VOD's offset 0 is. A
// stretch's recording starts at the broadcast's start plus its media base
// (ruling C3). Final and VodSec are the caller's.
func newChatVod(id, login string, start time.Time, info *twitch.TwitchVodInfo) chatVod {
	v := chatVod{ID: id, Login: login, Name: login, StartMs: start.UnixMilli(),
		RecordingStart: func(s *stagedSpan) time.Time {
			return start.Add(time.Duration(s.mediaBase() * float64(time.Second)))
		}}
	if info != nil {
		if info.ChannelLogin != "" {
			v.Login = info.ChannelLogin
		}
		if info.ChannelDisplayName != "" {
			v.Name = info.ChannelDisplayName
		}
		v.ChannelID = info.ChannelID
		if at, err := time.Parse(time.RFC3339, info.CreatedAt); err == nil {
			v.StartMs = at.UnixMilli()
		}
	}
	return v
}

// gapChatNoVodLine is the job log's line when the after-stream chat try
// finds no VOD to fetch from: the stretches are added with what they have.
const gapChatNoVodLine = "gap-fill: no archive VOD to fetch the stretches' chat from; they are added with the chat they have"

// gapChatFailedLine is the line for a chat fetch that failed after the
// stream: the stretch or part is added with the chat it has, or none.
const gapChatFailedLine = "gap-fill: a stretch's chat could not be fetched; it is added with the chat it has"

// jobCapturesChat is planCapturesChat for job, whose single-file archive (no
// part rows) counts by the job's own chat file when the plan records nothing.
func jobCapturesChat(plan *twitchGapFillPlan, job *database.Job) bool {
	if planCapturesChat(plan, job.Segments) {
		return true
	}
	return (plan == nil || plan.Chat == nil) && len(job.Segments) == 0 && job.ChatFile != ""
}

// anyChatBehind reports whether a span of spans has chat behind its media.
func anyChatBehind(spans []*stagedSpan) bool {
	for _, s := range spans {
		if s.chatBehind() {
			return true
		}
	}
	return false
}

// tryStagedChat is the after-stream chat try (finishStaged): one fetch for
// each staged span of the VOD the lookup answers whose chat is behind its
// media, without waiting for the VOD to be final. It runs under the look's
// registered download (dlCtx) and writes no database row. A VOD that cannot
// be found or read skips the try, logged. A failed fetch is logged and the
// next span is tried; an answer for the whole VOD (vodChatGone) ends it.
// When completeStaged's readyVod read the VOD this look (plan.readyInfo),
// that read is used.
// Neither touches the plan: the stretches are added with what they have.
// The whole try runs under chatTryBudget: when that runs out it ends with a
// Warn, and only parent ending (a shutdown, a yield) ends it unlogged.
func (f *twitchGapFiller) tryStagedChat(parent context.Context, plan *twitchGapFillPlan, stagingDir string) {
	ctx, cancel := context.WithTimeout(parent, chatTryBudget)
	defer cancel()
	defer func() {
		if parent.Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			f.logger.Warn(gapChatOutOfTimeLine, "jobID", plan.JobID, "budget", chatTryBudget.String())
		}
	}()
	read := readStagedSpans(stagingDir, plan.StreamStart)
	if read.Err != nil {
		return
	}
	var behind []*stagedSpan
	for _, s := range read.Spans {
		if s.chatBehind() {
			behind = append(behind, s)
		}
	}
	if len(behind) == 0 {
		return
	}
	start, err := time.Parse(time.RFC3339, plan.StreamStart)
	if err != nil {
		return
	}
	id, info := plan.VodID, (*twitch.TwitchVodInfo)(nil)
	if plan.readyInfo != nil && id != "" {
		// completeStaged's readyVod read this VOD this look: final, and
		// nothing more to ask of Twitch about it.
		info = plan.readyInfo
	} else {
		if f.findVod == nil || f.vodInfo == nil {
			return
		}
		if id == "" {
			end, _ := time.Parse(time.RFC3339, plan.EndedAt)
			if id, err = f.findVod(ctx, plan.Login, start, end); err != nil {
				if ctx.Err() == nil {
					f.logger.Info(gapChatNoVodLine, "jobID", plan.JobID, "spans", len(behind),
						"reason", "the archive VOD lookup failed: "+withoutURLs(err).Error())
				}
				return
			}
		}
		if id == "" {
			f.logger.Info(gapChatNoVodLine, "jobID", plan.JobID, "spans", len(behind), "reason", "no archive VOD is listed")
			return
		}
		info, err = f.vodInfo(ctx, id)
		if err != nil || info == nil {
			if ctx.Err() == nil {
				why := "the archive VOD could not be read"
				if err != nil {
					why += ": " + withoutURLs(err).Error()
				}
				f.logger.Info(gapChatNoVodLine, "jobID", plan.JobID, "spans", len(behind), "reason", why)
			}
			return
		}
	}
	vod := newChatVod(id, plan.Login, start, info)
	vod.Final, vod.VodSec = !info.IsRecording, float64(info.Duration)
	for _, s := range behind {
		if ctx.Err() != nil {
			return
		}
		if s.VodID != id {
			// Its offsets are another VOD's.
			f.logger.Info(gapChatOtherVodLine, "jobID", plan.JobID,
				"vodFromSec", roundTenth(s.mediaBase()), "vodToSec", roundTenth(s.NextSec))
			continue
		}
		if err := f.fetchSpanChat(ctx, s, vod); err != nil {
			if ctx.Err() != nil {
				return
			}
			f.logger.Warn(gapChatFailedLine, "jobID", plan.JobID,
				"vodFromSec", roundTenth(s.mediaBase()), "vodToSec", roundTenth(s.NextSec), "err", withoutURLs(err).Error())
			if vodChatGone(err) {
				return // every later span would get the same answer
			}
		}
	}
}

// vodChatGone reports a chat fetch error that is the VOD's answer for every
// range, not one range's failure: the VOD is gone, Twitch refuses the
// request's integrity, or the login expired (the errors FetchVodChatRange
// does not retry; it asks once anonymously after a refused login).
func vodChatGone(err error) bool {
	return errors.Is(err, twitch.ErrVodCommentsVideoGone) || errors.Is(err, twitch.ErrIntegrityRefused) ||
		errors.Is(err, twitch.ErrTwitchAuthExpired)
}

// cutPartChat fetches the chat of a part fill cut from the final VOD into
// <partBase>.chat.json beside it, for the part's own VOD range. offsets are
// the cut segments' VOD offsets and the end of the last. The chat is placed
// from the first segment written to the part (time 0 of its mux), and the
// segments the VOD refused are closed as a staged stretch's are (ruling C2).
// The fetch runs under chatTryBudget. It returns the file, "" when the fetch
// failed or ran out of time (logged at Warn unless ctx ended): the part is
// added without chat, its video kept.
func (f *twitchGapFiller) cutPartChat(ctx context.Context, jobID string, vod chatVod, start time.Time, offsets []float64, part recoveredPart) string {
	refusedIdx := map[int]bool{}
	var refused [][2]float64
	for _, i := range part.refusedAt {
		refusedIdx[i] = true
		refused = addRefusedRange(refused, offsets[i], offsets[i+1])
	}
	base, to := offsets[0], offsets[len(offsets)-1]
	for i := range len(offsets) - 1 {
		if !refusedIdx[i] {
			base = offsets[i]
			break
		}
	}
	dst := partChatPath(part.path)
	recStart := start.Add(time.Duration(base * float64(time.Second)))
	chatCtx, cancel := context.WithTimeout(ctx, chatTryBudget)
	defer cancel()
	if err := f.fetchChatFile(chatCtx, vod, base, to, recStart, refused, dst); err != nil {
		switch {
		case ctx.Err() != nil:
			// The look is stopping: the caller takes the part back.
		case chatCtx.Err() != nil:
			f.logger.Warn(gapChatOutOfTimeLine, "jobID", jobID, "vodFromSec", roundTenth(base), "vodToSec", roundTenth(to),
				"budget", chatTryBudget.String())
		default:
			f.logger.Warn(gapChatFailedLine, "jobID", jobID,
				"vodFromSec", roundTenth(base), "vodToSec", roundTenth(to), "err", withoutURLs(err).Error())
		}
		return ""
	}
	return dst
}

// partChatPath is the chat file beside the recovered part at partPath:
// <partBase>.chat.json, as muxSegment names a captured part's.
func partChatPath(partPath string) string {
	return strings.TrimSuffix(partPath, filepath.Ext(partPath)) + ".chat.json"
}

// copyPartChat copies the stretch's chat file src beside the part at
// partPath and returns where, "" when src is missing or the copy failed: a
// part goes on without its chat, never the other way round (logged at Warn).
func (f *twitchGapFiller) copyPartChat(jobID, src, partPath string) string {
	if _, err := os.Stat(src); err != nil {
		return ""
	}
	dst := partChatPath(partPath)
	if err := copyFile(src, dst); err != nil {
		f.logger.Warn("gap-fill: a stretch's chat could not be copied beside its part; the part is added without it",
			"jobID", jobID, "file", filepath.Base(partPath), "err", err)
		return ""
	}
	return dst
}

// removeRecoveredPart removes a part not committed, and its chat file.
func removeRecoveredPart(p recoveredPart) {
	_ = os.Remove(p.path)
	if p.chat != "" {
		_ = os.Remove(p.chat)
	}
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

// hasStagedChat reports whether s has a chat file staged.
func hasStagedChat(s *stagedSpan) bool {
	_, err := os.Stat(filepath.Join(s.dir, stagedChatName))
	return err == nil
}
