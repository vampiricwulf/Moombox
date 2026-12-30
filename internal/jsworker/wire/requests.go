// Package wire is what Moombox and its script worker say to each other: the
// messages, the requests in them, how these fail, and how long they may take. The
// worker is a copy of Moombox, so both sides use this one package.
//
// Of Moombox it must import nothing but the engine, which itself imports nothing of
// Moombox. Then every package that asks something of the worker can import it, also one
// that the worker itself is made of.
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

// Op is what the worker can be asked for. This is what travels with it, in the Body
// or, where it says file, in Files:
//
//	                request                              answer
//	page.open       nothing                              the page's number, from 1
//	page.botguard   BotGuardIn;                          file: BotGuard's answer
//	                files: the interpreter, then ytcfg
//	page.token      TokenIn                              the token, a string
//	page.close      the page's number                    nothing
//	player.prepare  PrepareIn; file: the player          file: the compiled player
//	player.load     LoadIn; file: the compiled player    nothing
//	player.solve    SolveIn                              SolveOut
//
// A request with anything else in it fails with KindRequest.
//
// The worker begins each request when it comes. Only those for the same page wait
// for each other, and so do loading and solving. What else must not run side by
// side is for Moombox to see to.
//
// After any error but KindRequest, the page that the request was for is closed. Without
// one it stays open for as long as the worker lives, so whoever has no more use for a
// page has to close it. page.close is answered at once: from then on the number is good
// for nothing, and the page closes as soon as nothing runs on it. It is no error to
// close a page that is not there.
type Op string

const (
	OpOpenPage  Op = "page.open"
	OpBotGuard  Op = "page.botguard"
	OpToken     Op = "page.token"
	OpClosePage Op = "page.close"
	OpPrepare   Op = "player.prepare"
	OpLoad      Op = "player.load"
	OpSolve     Op = "player.solve"
)

// Preparer is who prepares a player. It is also in the files of compiled players.
type Preparer string

const (
	ByPort Preparer = "port" // the Go port of yt-dlp's ejs
	ByEjs  Preparer = "ejs"  // ejs itself
)

// PlayerFormat numbers what the worker puts around a player before it compiles it, in
// compilePlayer in internal/jsworker/players.go. When that text changes, this has to be
// raised by hand. Moombox keeps compiled players on disk, and one with another number is
// not there for it. Protocol changes along with it.
const PlayerFormat = 1

// Limit is how long the worker may work on a request, counted from when it
// begins to. by says who prepares, for OpPrepare. A BotGuard run has two steps,
// each with half of its time. A request that runs no script has no limit: 0.
func Limit(op Op, by Preparer) time.Duration {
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
	Program    string          // the challenge, which the interpreter runs
	GlobalName string          // the global variable that the interpreter makes
	Binding    json.RawMessage // goes into the answer; without one: nothing, or null

	// Ytcfg is what YouTube's page has as yt.config_. It is JSON, but an attachment
	// too: with 0.7 MB it would soon outgrow a line. So the sender has to attach
	// it, and the worker puts it back here.
	Ytcfg json.RawMessage `json:"-"`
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
	By Preparer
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

// Kind is how a request fails.
type Kind string

const (
	KindScript    Kind = "script"     // the script failed, or what it gave is no answer
	KindTime      Kind = "time"       // it was not done in time
	KindMemory    Kind = "memory"     // the script reached its memory limit
	KindNotLoaded Kind = "not_loaded" // the page is closed, or the player not loaded
	KindRequest   Kind = "request"    // nothing was tried: the request makes no sense
)

// Error is how the worker answers a request that failed.
type Error struct {
	Kind Kind
	Text string // see NewError
}

func (e *Error) Error() string { return e.Text }

// maxText is how many characters the text of an Error has at most.
const maxText = 300

// secretLength is how long a word has to be to count as a secret. Hardly any name
// that an error mentions is that long.
const secretLength = 32

// maxRead is after how many bytes NewError stops at the next word. A script can throw
// a hundred megabytes of which nothing ever gets into the line.
const maxRead = 64 << 10

// NewError makes one line of text and cuts it, because a script puts into its
// error text what it likes, and as much as it likes. The text goes into the log, so
// what could be a token, a challenge or visitor data becomes … before that.
func NewError(kind Kind, text string) *Error {
	var line []rune
	word := 0 // the length of the word that r ends, if a secret can look like it
	for i, r := range text {
		if inSecrets(r) {
			word++
		} else {
			word = 0
		}
		if word == 0 && (len(line) >= maxText || i > maxRead) {
			break
		}
		switch {
		case word > secretLength: // nothing: the … stands for this one too
		case word == secretLength:
			line = append(line[:len(line)-secretLength+1], '…')
		case r != ' ' && unicode.IsPrint(r):
			line = append(line, r)
		case len(line) > 0 && line[len(line)-1] != ' ':
			line = append(line, ' ')
		}
	}
	line = line[:min(len(line), maxText)]
	return &Error{kind, strings.TrimSuffix(string(line), " ")}
}

// inSecrets reports whether r is one of the characters that tokens and the like
// are written in: base64 of both kinds, also as a part of an address.
func inSecrets(r rune) bool {
	return 'A' <= r && r <= 'Z' || 'a' <= r && r <= 'z' || '0' <= r && r <= '9' || strings.ContainsRune("+/_=%-", r)
}
