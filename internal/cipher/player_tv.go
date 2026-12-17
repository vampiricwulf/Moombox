package cipher

import (
	"context"
	"fmt"
)

// TVPlayerSource is the optional half of a PlayerSource that can also yield
// the tv body of a player (tvVariantPath, or tvTCLVariantPath for a `tcl`
// player), for the sidecar solver's retry
// when ejs cannot solve with the main one. A source without it gets no tv
// retry. *GojaResolver is the production one.
type TVPlayerSource interface {
	TVPlayerJS(ctx context.Context, playerID string) (string, error)
}

// TVPlayerJS satisfies TVPlayerSource. It does not go through the resolver's
// player cache: see fetchTVPlayerJS.
func (s *GojaResolver) TVPlayerJS(ctx context.Context, playerID string) (string, error) {
	return fetchTVPlayerJS(ctx, playerID)
}

// fetchTVPlayerJS downloads the tv body of a player and hands it back. It
// keeps nothing: not in memory, and not in PlayerCache, which this function
// never touches. That cache keys a player by its id alone and replays the
// stored Last-Modified, and the main and tv files of one player carry the
// same Last-Modified and no ETag — a tv fetch through it would be answered
// 304 and handed the cached main body, or would overwrite it (audit G50
// again). The sidecar keeps the prepared tv copy under its own key
// (tvKeySuffix), in memory and in its store, so this runs about once per
// player that needs it.
//
// The GET is fetchPlayerBody's.
func fetchTVPlayerJS(ctx context.Context, playerID string) (string, error) {
	// The tv body of the player's own family: tv_tcl for a `tcl` player.
	bare, tcl := splitPlayerID(playerID)
	tvURL := playerVariantURL(bare, tvVariantPath)
	if tcl {
		tvURL = playerVariantURL(bare, tvTCLVariantPath)
	}
	// A player id that is not one (PlayerIDFromURL's hash of a URL it could
	// not read) names no tv file.
	if PlayerIDOf(tvURL) != bare {
		return "", fmt.Errorf("%w: %q is not a player id, so it has no tv variant", ErrPlayerJSFetch, playerID)
	}
	return fetchPlayerBody(ctx, tvURL)
}

// Compile-time check: GojaResolver can yield the tv body.
var _ TVPlayerSource = (*GojaResolver)(nil)
