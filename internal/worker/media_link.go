package worker

import (
	"cmp"
	"sync"
	"time"

	"github.com/vampiricwulf/Moombox/internal/engine"
	"github.com/vampiricwulf/Moombox/internal/youtube"
)

// mediaLink is what a download asks YouTube with, and what has to be known about it when
// YouTube refuses it (reportRefusedLink).
type mediaLink struct {
	url   string
	since time.Time // since when there has been the URL
	// player is the address of YouTube's player that solved a challenge in the URL, "" if
	// there was none to solve.
	player string
	// token is the PO token that rides the URL, "" for none, and tokenSince since when it
	// has. A new token can go on an old URL.
	token      string
	tokenSince time.Time
	// judgedAtOnce says that YouTube looks at the token with the first request already. It
	// does when a setup asks for its playlist or its manifest. In a download it does so once
	// the link is about 45 s old.
	judgedAtOnce bool
	// guessed says that the token was made for a guessed binding, and refused for that.
	guessed bool
}

// linkHolder has the link of one download. A renewal replaces it as a whole, also while the
// download asks for something (engine.DownloaderOptions.OnProactiveRefresh).
type linkHolder struct {
	mu    sync.Mutex
	link  mediaLink
	began time.Time // since when there has been the first URL
}

// holdLink takes the link that a download is set up with.
func holdLink(l mediaLink) *linkHolder { return &linkHolder{link: l, began: l.since} }

func (h *linkHolder) get() mediaLink {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.link
}

// fromSetup reports whether the URL still comes from the response that the download was set up
// with. Once another one has come in its place, the first must not come back: it ends hours
// earlier.
func (h *linkHolder) fromSetup() bool { return h.get().since.Equal(h.began) }

// renew notes what a refresh hands the engine: a new link, or a new token for the one there
// is. As with the engine, an empty URL or token leaves the present one. That token is new in
// the new link, unless the URL is from the same response: then it is the same link, whose
// challenges were only solved again.
func (h *linkHolder) renew(fresh mediaLink) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case fresh.url != "":
		if fresh.token == "" {
			fresh.token = h.link.token
			if fresh.since.Equal(h.link.since) {
				fresh.tokenSince = h.link.tokenSince
			}
		}
		h.link = fresh
	case fresh.token != "":
		h.link.token, h.link.tokenSince = fresh.token, fresh.tokenSince
	}
}

// refused is the link that YouTube has just refused to d. If the answer named the token, the
// player is not at fault, and is left out.
func (h *linkHolder) refused(d *engine.SegmentDownloader) mediaLink {
	l := h.get()
	if d.RefusalNamesToken() {
		l.player = ""
	}
	return l
}

// madeAt is since when there have been the URLs of an extraction. That can be an hour before
// the download begins, because a finished video waits for its turn.
func madeAt(info *youtube.VideoInfo) time.Time { return cmp.Or(info.ExtractedAt, linkNow()) }

// solvedBy is the address of the player that solves the challenges in f's URL, "" if there
// are none. playerURL is the extraction's, for a format whose client has none of its own.
func solvedBy(f *youtube.Format, playerURL string) string {
	if f == nil || !f.NeedsPlayerJS() {
		return ""
	}
	return f.SolverPlayerURL(playerURL)
}
