// Package wire is what Moombox and its script worker say to each other: the
// requests, how they fail, and how long they may take. The worker is a copy of
// Moombox, so both sides use this one package.
//
// It imports nothing of Moombox. The solver in internal/cipher uses it, and the
// worker uses a part of that solver.
//
// Most of what a request holds must never be logged: tokens, challenges, and what
// YouTube knows about the visitor.
package wire

import (
	"encoding/json"
	"strings"
	"time"
	"unicode"
)

// What the worker can be asked for.
const (
	OpOpenPage  = "page.open"
	OpBotGuard  = "page.botguard"
	OpToken     = "page.token"
	OpClosePage = "page.close"
	OpPrepare   = "player.prepare"
	OpLoad      = "player.load"
	OpSolve     = "player.solve"
)

// Who prepares a player.
const (
	ByPort = "port" // the Go port of yt-dlp's ejs
	ByEjs  = "ejs"  // ejs itself
)

// Limit is how long the worker may work on a request, counted from when it
// begins to. by says who prepares, for OpPrepare. A BotGuard run has two steps,
// each with half of its time. A request that runs no script has no limit: 0.
func Limit(op, by string) time.Duration {
	switch op {
	case OpOpenPage:
		return 15 * time.Second
	case OpBotGuard:
		return 2 * 10 * time.Second
	case OpToken:
		return 10 * time.Second
	case OpPrepare:
		if by == ByEjs {
			return 5 * time.Minute
		}
		return time.Minute
	case OpLoad, OpSolve:
		return 20 * time.Second
	}
	return 0
}

// BotGuardIn asks for BotGuard's answer to a challenge. The interpreter, which is
// Google's script, comes as an attachment, and the answer goes as one.
type BotGuardIn struct {
	Page       int
	Ytcfg      json.RawMessage // what YouTube's page has as yt.config_
	Program    string          // the challenge, which the interpreter runs
	GlobalName string          // the global variable that the interpreter makes
	Binding    json.RawMessage // goes into the answer; without one: nothing, or null
}

// TokenIn asks for a token. BotGuard must have answered on that page.
type TokenIn struct {
	Page           int
	IntegrityToken string // base64, what Google gave for the answer
	Binding        string // what the token is good for: a video or a visitor
}

// PrepareIn asks for the compiled form of a player. The player as YouTube sends
// it comes as an attachment, and the compiled one goes as one.
type PrepareIn struct {
	By string
}

// LoadIn makes a player ready for SolveIn. The compiled one comes as an attachment.
type LoadIn struct {
	Player string
}

// SolveIn asks a loaded player for answers.
type SolveIn struct {
	Player   string
	Sigs, Ns []string
}

// SolveOut has the answer to each challenge of a SolveIn.
type SolveOut struct {
	Sigs, Ns map[string]string
}

// How a request fails.
const (
	KindScript    = "script"     // the script failed, or what it gave is no answer
	KindTime      = "time"       // it was not done in time
	KindMemory    = "memory"     // the script reached its memory limit
	KindNotLoaded = "not_loaded" // the page is closed, or the player not loaded
	KindRequest   = "request"    // nothing was tried: the request makes no sense
)

// Error is how the worker answers a request that failed.
type Error struct {
	Kind string
	Text string // see NewError
}

func (e *Error) Error() string { return e.Text }

// maxText is how many characters the text of an Error has at most.
const maxText = 300

// NewError makes one line of text and cuts it, because a script puts into its
// error text what it likes, and as much as it likes.
func NewError(kind, text string) *Error {
	line := make([]rune, 0, maxText)
	for _, r := range text {
		if !unicode.IsPrint(r) {
			r = ' '
		}
		if r == ' ' && (len(line) == 0 || line[len(line)-1] == ' ') {
			continue
		}
		if line = append(line, r); len(line) == maxText {
			break
		}
	}
	return &Error{kind, strings.TrimSuffix(string(line), " ")}
}
