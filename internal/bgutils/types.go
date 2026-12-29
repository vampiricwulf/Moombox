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
type TokenMaker interface {
	// Mint makes a token that is good for binding. fresh asks for one from a new
	// BotGuard run.
	Mint(ctx context.Context, binding string, fresh bool) (string, error)
	LinkRefused()      // what the last tokens were made from counts as used up
	Drop()             // the page and its integrity token go, nothing else
	HoldsMinter() bool // whether the next token needs no new BotGuard run
	CanStart() bool    // false while no script worker can be started
}
