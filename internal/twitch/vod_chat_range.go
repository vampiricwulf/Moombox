package twitch

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/vampiricwulf/Moombox/internal/utils"
)

// vodChatRangeRetries is how many times a failed page is asked again (so a
// page is tried up to 1+vodChatRangeRetries times) before the range fetch
// gives up. The wait before retry n is n * vodChatErrorBackoff.
const vodChatRangeRetries = 3

// chatMessageFromEdge is the one edge-to-message conversion. baseSec is the
// VOD offset that is time 0 of the file being written (0 for a whole VOD):
// offsetMs counts from it, while timestampMs stays the VOD's own clock
// (vodStartMs + the comment's VOD offset), as VOD chat has always written it.
func chatMessageFromEdge(e VodCommentEdge, baseSec float64, vodStartMs int64) TwitchChatMessage {
	authorName := e.CommenterDisplayName
	if authorName == "" {
		authorName = "Deleted User"
	}
	// Both rounded, as placeStretchChat reads offsetMs back against the
	// base: a truncation would put some comments a millisecond off.
	vodMs := int64(math.Round(e.ContentOffsetSeconds * 1000))
	timestampMs := vodMs
	if vodStartMs > 0 {
		timestampMs = vodStartMs + vodMs
	}
	return TwitchChatMessage{
		ID:           e.ID,
		TimestampMs:  timestampMs,
		OffsetMs:     vodMs - int64(math.Round(baseSec*1000)),
		AuthorName:   authorName,
		AuthorID:     e.CommenterID,
		AuthorBadges: e.UserBadges,
		AuthorColor:  e.UserColor,
		Message:      e.MessageText,
		Emotes:       e.Emotes,
		MessageType:  "chat",
	}
}

// VodChatRangeOptions describes one FetchVodChatRange call.
type VodChatRangeOptions struct {
	VodID, ChannelLogin, ChannelName, ChannelID string
	FromSec, ToSec                              float64 // VOD offsets; comments with FromSec <= offset < ToSec
	BaseSec                                     float64 // VOD offset that is time 0 of the part
	VodStartMs                                  int64
	RecordingStart                              time.Time // the part's wall-clock start
	OutputPath                                  string
	AuthToken                                   func() string
	Emotes                                      *EmoteResolver
}

// FetchVodChatRange writes the range's comments to OutputPath (temp file +
// rename; nothing under that name on error) and returns how many it wrote.
//
// It reads the VOD's replay through the shared pager and stops at the first
// comment at or past ToSec, so a range that ends before the VOD's end never
// reaches the end of chat. A pager stall inside the range is an error, as is
// a page that still fails after its retries. A login Twitch refuses is not
// the VOD's answer: the page is asked again without it, and the rest of the
// range is fetched anonymously. It touches no database and calls nothing back.
func FetchVodChatRange(ctx context.Context, api *API, opts VodChatRangeOptions, logger interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}) (int, error) {
	// anonymous: Twitch refused the login once this fetch; the rest of the
	// range is asked without it (chat replay is served anonymously).
	anonymous := false
	token := func() string {
		if opts.AuthToken == nil || anonymous {
			return ""
		}
		return opts.AuthToken()
	}
	// Twitch's GraphQL types contentOffsetSeconds as an Int, and FromSec is
	// a segment offset (3541.667): the range is entered at the whole second
	// below it, and the comments before FromSec that brings are dropped
	// below. Later offsets come from comments, which are whole seconds.
	pager := newVodCommentPager(func(ctx context.Context, offsetSec float64, cursor string) ([]VodCommentEdge, bool, error) {
		return api.GetVodComments(ctx, opts.VodID, offsetSec, cursor, token())
	}, math.Floor(opts.FromSec), "", logger)
	// Every range fetch past one page meets the cursor refusal: the switch is
	// routine here, so it is a Debug line.
	pager.switchAtDebug = true

	msgs := []TwitchChatMessage{}
	retries := 0
paging:
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		edges, done, err := pager.next(ctx)
		// A stall carries its page's new comments; they are read below, and a
		// range that ends inside that page is complete, not stalled.
		var stall *errVodPagingStalled
		isStall := errors.As(err, &stall)
		if err != nil && !isStall {
			if cerr := ctx.Err(); cerr != nil {
				return 0, cerr
			}
			if errors.Is(err, ErrTwitchAuthExpired) && !anonymous && token() != "" {
				// The login's refusal, not the VOD's: asked again once
				// without it.
				anonymous = true
				logger.Debug("[TwitchVodChat] Twitch refused the login; the range is fetched anonymously")
				continue
			}
			if errors.Is(err, ErrVodCommentsVideoGone) || errors.Is(err, ErrTwitchAuthExpired) || errors.Is(err, ErrIntegrityRefused) || retries >= vodChatRangeRetries {
				return 0, fmt.Errorf("vod chat range: %w", err)
			}
			retries++
			logger.Warn("[TwitchVodChat] range fetch error; retrying", "attempt", retries, "err", err)
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(time.Duration(retries) * vodChatErrorBackoff):
			}
			continue
		}
		retries = 0

		for _, e := range edges {
			if e.ContentOffsetSeconds >= opts.ToSec {
				break paging
			}
			if e.ContentOffsetSeconds < opts.FromSec {
				continue
			}
			msgs = append(msgs, chatMessageFromEdge(e, opts.BaseSec, opts.VodStartMs))
		}
		if isStall {
			return 0, fmt.Errorf("vod chat range: %w", stall)
		}
		if done {
			break
		}
	}

	if err := ctx.Err(); err != nil {
		return 0, err
	}
	data := TwitchChatData{
		Platform:           "twitch",
		ChannelLogin:       opts.ChannelLogin,
		ChannelDisplayName: opts.ChannelName,
		StreamID:           opts.VodID,
		DownloadedAt:       time.Now().UTC().Format(time.RFC3339),
		MessageCount:       len(msgs),
		EmoteOffsets:       chatEmoteOffsetsUTF16,
		Messages:           msgs,
	}
	if !opts.RecordingStart.IsZero() {
		data.RecordingStartTime = opts.RecordingStart.Format(time.RFC3339Nano)
	}
	if len(msgs) > 0 && opts.Emotes != nil && opts.ChannelID != "" {
		emoteCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		data.Emotes = opts.Emotes.Resolve(emoteCtx, opts.ChannelID, opts.ChannelLogin)
		cancel()
	}
	if err := utils.WriteChatFileAtomic(opts.OutputPath, &data); err != nil {
		return 0, fmt.Errorf("vod chat range: write: %w", err)
	}
	return len(msgs), nil
}
