package cipher

import (
	"context"
	"fmt"
)

// fetchTVPlayerJS downloads the tv body of a player (tvVariantPath, or
// tvTCLVariantPath for a `tcl` player) and hands it back. It keeps nothing: not
// in memory, and not in PlayerCache, which this function never touches. That
// cache keys a player by its id alone and replays the stored Last-Modified, and
// the main and tv files of one player carry the same Last-Modified and no ETag —
// a tv fetch through it would be answered 304 and handed the cached main body,
// or would overwrite it (audit G50). The solver keeps what it makes of the tv
// body, so this runs about once per player that needs it.
//
// The GET is fetchPlayerBody's.
func fetchTVPlayerJS(ctx context.Context, playerID string) (PlayerBody, error) {
	tvURL := variantURL(playerID, VariantTV)
	// PlayerIDFromURL takes whatever stands behind /player/ for an id. What
	// cannot be one names no tv file.
	if bare, _ := splitPlayerID(playerID); PlayerIDOf(tvURL) != bare {
		return PlayerBody{}, fmt.Errorf("%w: %q is not a player id, so it has no tv variant", ErrPlayerJSFetch, playerID)
	}
	return fetchPlayerBody(ctx, tvURL, "")
}
