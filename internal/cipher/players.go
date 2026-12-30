package cipher

import (
	"context"
	"fmt"
)

// Players keeps YouTube's player scripts as YouTube sends them, and what is known of them
// without running them: their timestamps, and the signature patterns that were learned
// from their answers. Running a player is for the solver (WorkerSolver), which has the
// scripts from here.
type Players struct {
	playerCache *PlayerCache
	stsCache    *StsCache
	// onLinkRefused and onScriptChanged are the solver's, or nil.
	onLinkRefused   func(playerURL string)
	onScriptChanged func(playerID, sha256 string)
	logger          interface {
		Debug(msg string, args ...any)
		Info(msg string, args ...any)
		Warn(msg string, args ...any)
		Error(msg string, args ...any)
	}
}

var _ playerFiles = (*Players)(nil) // what the solver needs

// NewPlayers returns players that are kept below cacheDir (NewPlayerCache).
func NewPlayers(cacheDir string, logger interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}) (*Players, error) {
	pc, err := NewPlayerCache(cacheDir, logger)
	if err != nil {
		return nil, fmt.Errorf("create player cache: %w", err)
	}
	s := &Players{playerCache: pc, stsCache: NewStsCache(), logger: logger}
	pc.onChange = s.bodyChanged
	return s, nil
}

// InTempFolder reports whether the scripts are in the system's temporary folder, because
// the user's own cannot be used.
func (s *Players) InTempFolder() bool { return s.playerCache.inTemp }

// Sweep deletes the scripts that nobody has asked for in a day, with everything that is
// kept beside them.
func (s *Players) Sweep() {
	if err := s.playerCache.Evict(); err != nil {
		s.logger.Debug("cipher: the old player scripts were not deleted", "err", err)
	}
}

// OnLinkRefused sets who hears of every refused link (LinkRefused). It has to be set
// before the first of them.
func (s *Players) OnLinkRefused(fn func(playerURL string)) { s.onLinkRefused = fn }

// OnScriptChanged sets who hears of the main script that a player has now, by its digest:
// of each one that is another than the last, and of the first after a start. It has to be
// set before anybody asks for a player.
//
// fn is called in the middle of the fetch that has found the script, and everybody else
// who waits for that fetch waits for fn too. So it only takes note.
func (s *Players) OnScriptChanged(fn func(playerID, sha256 string)) { s.onScriptChanged = fn }

// LinkRefused notes that YouTube has refused a link that was made with a player (a 403).
// What was learned from the player goes, because it can be what was wrong. The script
// stays: whether YouTube has another one by now is for the solver to ask, before it uses
// the player again.
//
// The solver hears of the link first. From then on it learns no pattern from an answer
// that is in question. The other way round it could learn one again in between.
func (s *Players) LinkRefused(playerURL string) {
	if PlayerIDOf(playerURL) == "" {
		return // no player had a part in that link
	}
	if s.onLinkRefused != nil {
		s.onLinkRefused(playerURL)
	}
	playerID := PlayerIDFromURL(playerURL)
	s.dropLearned(playerID)
	s.logger.Debug("cipher: YouTube refused a link that was made with this player", "playerID", playerID)
}

// bodyChanged is the player cache's onChange. It drops the player's timestamp before it
// tells the solver. One that is there is from another body, and that is not used in any
// case (StsCache). But one can just be read from an older body, by somebody who still
// waits for a fetch that nobody joins any more, and would be kept.
func (s *Players) bodyChanged(now PlayerBody) {
	s.stsCache.InvalidateKey(CacheKey(now.URL))
	if s.onScriptChanged != nil {
		s.onScriptChanged(PlayerIDFromURL(now.URL), now.SHA256)
	}
}

// GetSts returns the signatureTimestamp for a player URL.
func (s *Players) GetSts(ctx context.Context, playerURL string) (string, error) {
	return s.stsCache.GetSts(ctx, s.playerCache, playerURL)
}

// sigSpec returns the pattern that was learned for this player's signatures of this
// length.
func (s *Players) sigSpec(playerID string, length int) ([]int, bool) {
	return s.playerCache.GetSigSpec(playerURLForID(playerID), length)
}

// putSigSpec keeps a pattern. If that fails, the next signature of this length teaches it
// again.
func (s *Players) putSigSpec(playerID string, length int, spec []int) {
	if err := s.playerCache.PutSigSpec(playerURLForID(playerID), length, spec); err != nil {
		s.logger.Debug("cipher: sig spec write failed", "playerID", playerID, "err", err)
	}
}

// playerURLForID is the address of a player's main script. YouTube's answers name a player
// by an address, which can be that of another of its scripts, and a solver knows it by its
// ID. The ID of a `tcl` player (tclIDSuffix) gives the address of that family's script.
func playerURLForID(playerID string) string {
	bare, tcl := splitPlayerID(playerID)
	return playerVariantURL(bare, familyVariantPath(bare, tcl))
}
