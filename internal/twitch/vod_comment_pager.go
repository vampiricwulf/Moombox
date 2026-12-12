package twitch

import (
	"context"
	"errors"

	"github.com/vampiricwulf/Moombox/internal/utils"
)

// vodCommentPage fetches one page: by cursor when cursor != "", else by offset.
type vodCommentPage func(ctx context.Context, offsetSec float64, cursor string) ([]VodCommentEdge, bool, error)

// errVodPagingStalled is what next returns when a page cannot be followed:
// Twitch says more pages exist but the answer gives nothing to page by. It is
// never the natural end of chat; reason is the stall's name for the log.
type errVodPagingStalled struct{ reason string }

func (e *errVodPagingStalled) Error() string { return "vod chat paging stalled: " + e.reason }

// vodCommentPager is the one paging step VOD chat fetches share. It asks by
// cursor while cursors are answered. On the first ErrIntegrityRefused —
// Twitch refuses anonymous cursor paging (measured 2026-12-11) — it pages by
// offset for the rest of the run: the next request asks for the last
// comment's offset when that is past the current one, else for the current
// offset + 1 s, giving up the rest of that second (counted in skipped).
// Comments already seen are dropped by id.
//
// Not safe for concurrent use: one paging loop owns it.
type vodCommentPager struct {
	fetch    vodCommentPage
	off      float64
	cur      string
	byOffset bool
	seen     *utils.OrderedDedup[string]
	skipped  int
	// switchAtDebug logs the switch to offset paging at Debug: the range
	// fetch meets the refusal on every VOD, where VodChatDownloader keeps Info.
	switchAtDebug bool

	logger interface {
		Debug(msg string, args ...any)
		Info(msg string, args ...any)
		Warn(msg string, args ...any)
		Error(msg string, args ...any)
	}
}

// newVodCommentPager starts paging at fromSec, or from cursor when it is not
// empty (a refused cursor falls back to fromSec).
func newVodCommentPager(fetch vodCommentPage, fromSec float64, cursor string, logger interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}) *vodCommentPager {
	return &vodCommentPager{
		fetch:  fetch,
		off:    fromSec,
		cur:    cursor,
		seen:   utils.NewOrderedDedup[string](),
		logger: logger,
	}
}

// next returns the next page's new (not yet seen) edges. done is true at the
// natural end (hasNextPage false). The paging position after the call is
// readable through offset() and cursor(); cursor() is "" once offset paging
// began.
//
// A page whose edges were all seen returns no edges and done false: paging
// goes on. A page that cannot be followed is an *errVodPagingStalled returned
// WITH that page's new edges (the caller keeps them before it stops), and the
// position is left at the page that stalled. Any other error is the fetch's,
// with the position unchanged; a refusal answered to an offset request is
// returned too, never retried here.
func (p *vodCommentPager) next(ctx context.Context) (edges []VodCommentEdge, done bool, err error) {
	raw, hasNext, err := p.fetch(ctx, p.off, p.cur)
	// Only a cursor request can be refused into offset mode, and offset mode
	// never asks by cursor again, so this runs (and logs) at most once a run.
	if err != nil && p.cur != "" && errors.Is(err, ErrIntegrityRefused) {
		p.byOffset = true
		log := p.logger.Info
		if p.switchAtDebug {
			log = p.logger.Debug
		}
		log("[TwitchVodChat] cursor paging refused; paging by offset", "offset", p.off)
		p.cur = ""
		raw, hasNext, err = p.fetch(ctx, p.off, "")
	}
	if err != nil {
		return nil, false, err
	}

	if len(raw) == 0 {
		if !hasNext {
			return nil, true, nil
		}
		return nil, false, &errVodPagingStalled{reason: "page carried zero edges with hasNextPage=true"}
	}

	for _, e := range raw {
		if p.seen.Add(e.ID) {
			edges = append(edges, e)
		}
	}
	// Keep the most recent chatDedupMax ids: duplicates come only from the
	// page boundary, and a long VOD holds millions of comments.
	if p.seen.Len() > chatDedupMax*2 {
		p.seen.Keep(chatDedupMax)
	}

	if !hasNext {
		return edges, true, nil
	}

	last := raw[len(raw)-1]
	switch {
	case p.byOffset:
		switch {
		case last.ContentOffsetSeconds > p.off:
			p.off = last.ContentOffsetSeconds
		case last.ContentOffsetSeconds == p.off:
			// The whole page sits on the asked second: give up its rest.
			p.off++
			p.skipped++
		default:
			// Twitch answered a page older than the one asked for. Stepping
			// +1 s from here would walk the rest of the VOD a request a
			// second with nothing to tell it is lost.
			return edges, false, &errVodPagingStalled{reason: "offset page did not reach the asked offset"}
		}
	case last.Cursor == "":
		// A schema surprise, not completion: Twitch still says more pages
		// exist. Ask the next page by offset once (cursors may come back on
		// it); if the offset does not advance either, that IS a stall.
		if last.ContentOffsetSeconds <= p.off {
			return edges, false, &errVodPagingStalled{reason: "page carried no cursor and the offset fallback did not advance"}
		}
		p.logger.Warn("[TwitchVodChat] page carried no cursor; falling back to offset paging",
			"offset", last.ContentOffsetSeconds)
		p.cur = ""
		p.off = last.ContentOffsetSeconds
	case last.Cursor == p.cur:
		// A server answering a cursor with the page it came from would
		// otherwise spin forever.
		return edges, false, &errVodPagingStalled{reason: "cursor did not advance"}
	default:
		p.cur = last.Cursor
		p.off = last.ContentOffsetSeconds
	}
	return edges, false, nil
}

// offset is the VOD offset (seconds) the next request starts from.
func (p *vodCommentPager) offset() float64 { return p.off }

// cursor is the cursor the next request asks by; "" once offset paging began.
func (p *vodCommentPager) cursor() string { return p.cur }

// skippedSeconds counts the seconds offset paging gave up the rest of because
// a page could not advance past them.
func (p *vodCommentPager) skippedSeconds() int { return p.skipped }
