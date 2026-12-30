package bgutils

import (
	"context"
	"time"
)

// SessionCacheTTL is how long a finished token is handed out again.
const SessionCacheTTL = 6 * time.Hour

// SessionData contains a cached PO token session.
type SessionData struct {
	PoToken        string
	ContentBinding string
	ExpiresAt      time.Time
}

// TokenMaker makes tokens. *potoken.Maker is the one of the program.
//
// Mint alone may take its time. The others return at once, also while a mint is
// under way: the recovery from a 403 calls them within its own time limit, and a
// caller that waits for another's mint asks CanStart again and again.
type TokenMaker interface {
	// Mint makes a token that is good for binding. fresh asks for one from a
	// BotGuard run that began after the call. It need not be a run of its own:
	// callers whose links are refused in the same moment share one, because each
	// has 45 s at most and would otherwise wait for the runs of all the others.
	//
	// The error is that of ctx if ctx has ended, and only then does errors.Is find
	// context.Canceled or context.DeadlineExceeded in it. A time limit inside the
	// mint does not look like that.
	Mint(ctx context.Context, binding string, fresh bool) (string, error)
	// LinkRefused says that YouTube has refused a link: the token that it carried,
	// since when it had that, and linkSince, when the link itself began. What the
	// last tokens were made from counts as used up, and goes as with Drop.
	//
	// linkSince is the zero time if YouTube judges the token of the link at once,
	// however new that is: with a playlist or a manifest that a setup asks for.
	LinkRefused(token string, since, linkSince time.Time)
	Drop()             // the page and its integrity token go, nothing else
	HoldsMinter() bool // whether the next token needs no new BotGuard run
	CanStart() bool    // false while no script worker can be started
}
