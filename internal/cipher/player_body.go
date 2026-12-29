package cipher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
)

// PlayerBody is a player as YouTube sends it.
type PlayerBody struct {
	JS           string `json:"-"` // a CompiledStore keeps the rest
	URL          string // where it is from
	LastModified string // what YouTube said with it, "" for nothing
	SHA256       string // of JS, in hex
}

// The two scripts of a player that a solver can work with. Both give the same answers.
const (
	VariantMain = "main" // the one that Moombox uses for the player's family (familyVariantPath)
	VariantTV   = "tv"
)

// variantURL is the address of one of the two scripts. For a player with an entry in
// variantOverrides they can be the same one.
func variantURL(playerID, variant string) string {
	if variant != VariantTV {
		return playerURLForID(playerID)
	}
	bare, tcl := splitPlayerID(playerID)
	if tcl {
		return playerVariantURL(bare, tvTCLVariantPath)
	}
	return playerVariantURL(bare, tvVariantPath)
}

// PlayerBody returns one of a player's scripts. The main one comes from PlayerCache, which
// asks YouTube whether its copy is still the current one, and uses it when YouTube cannot
// be reached. The tv one is downloaded each time (fetchTVPlayerJS).
func (s *GojaResolver) PlayerBody(ctx context.Context, playerID, variant string) (PlayerBody, error) {
	if variant == VariantTV {
		return fetchTVPlayerJS(ctx, playerID)
	}
	fr, err := s.playerCache.FetchDetail(ctx, variantURL(playerID, VariantMain))
	return fr.PlayerBody, err
}

// Recheck asks YouTube whether the script at b.URL is still b. Only its bytes count: the
// date can change without them.
//
// It asks once, and never answers from PlayerCache: when YouTube cannot be reached, nobody
// knows, and that is an error. A main script that comes is in the cache afterwards, and the
// timestamp is read from it again.
//
// If the script is another one, what was learned from the player has gone, also when it is
// the tv script: both give the same answers, so one does not change alone. The main one
// stays in the cache then, because the next fetch asks about it anyway.
func (s *GojaResolver) Recheck(ctx context.Context, playerID, variant string, b PlayerBody) (changed bool, err error) {
	got, err := fetchPlayerBody(ctx, b.URL, b.LastModified)
	if errors.Is(err, playerFetchStatus(http.StatusNotModified)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// The cache has one script for each player, the one that is fetched today. b can be
	// from an address that was used before.
	if variant == VariantMain && b.URL == variantURL(playerID, VariantMain) {
		s.playerCache.keepBody(got, "", b.SHA256) // no ETag: YouTube sends none
		s.dropTimestamp(b.URL)
	}
	if got.SHA256 == b.SHA256 {
		return false, nil
	}
	s.dropLearned(playerID)
	return true, nil
}

// dropLearned forgets what was learned from a player, the signature patterns and the
// timestamp. The script itself stays.
func (s *GojaResolver) dropLearned(playerID string) {
	playerURL := variantURL(playerID, VariantMain)
	if err := s.playerCache.removeSigSpecs(playerURL); err != nil {
		s.logger.Debug("cipher: failed to remove the signature patterns", "playerID", playerID, "err", err)
	}
	s.dropTimestamp(playerURL)
}

// dropTimestamp forgets a player's timestamp, and one that somebody is just reading. That
// can be from a fetch that is under way, whose answer is older than what the caller knows.
// So nobody must join that fetch any more either, and that has to be seen to first.
func (s *GojaResolver) dropTimestamp(playerURL string) {
	s.playerCache.fetchSF.Forget(CacheKey(playerURL))
	s.stsCache.InvalidateKey(CacheKey(playerURL))
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
