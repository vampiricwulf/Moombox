package cipher

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// checkNResult returns why out is no answer to the n challenge, or nil when
// it is one: an answer is not empty and does not end with the challenge —
// which also rules out the challenge itself, handed back unchanged. The
// suffix is the player's exception sentinel: an n function that throws
// returns from its catch block a string that ends with its own input
// ("enhanced_except_…_<challenge>"), which yt-dlp's
// validate_nsig_challenge_output rejects with "if they end with the input
// challenge then the js function returned with an exception"
// (jsc/_director.py:265-278, 6224a3898), and its bulk_solve records nothing
// for (_director.py:117-124). ejs itself returns whatever the function did
// (src/yt/solver/main.ts), and both of Moombox's solvers used to install it:
// the CDN refuses such an n as it refuses an unsolved one. Neither value is
// quoted: an n is one of the media-URL values redact.MediaURL cuts.
func checkNResult(challenge, out string) error {
	switch {
	case out == "":
		return errors.New("empty n result")
	case strings.HasSuffix(out, challenge):
		return errors.New("n result ends with its own challenge (exception sentinel, or the challenge unchanged)")
	}
	return nil
}

// errNUndecodable is why a query n whose raw value does not percent-decode
// is unsolved: RawQueryParam reads it as "", so there is no challenge to
// hand a solver, and the URL would go out with the n as YouTube sent it —
// refused, like any n left unsolved. The value is not quoted: an n is one of
// the media-URL values redact.MediaURL cuts.
var errNUndecodable = errors.New("the n parameter does not percent-decode")

// replaceQueryN swaps the query's n=<raw> for n=<solved> in place, keeping
// the parameter order, and reports whether it did. yt-dlp checks the same of
// a manifest path (`solved_n = n_result in manifest_path`, _video.py:3699,
// 3737, d20f58d72): a solve whose answer never landed in the URL has solved
// nothing.
func replaceQueryN(rawURL, rawN, solved string) (string, bool) {
	for _, prefix := range []string{"?", "&"} {
		old := prefix + "n=" + rawN
		if strings.Contains(rawURL, old) {
			return strings.Replace(rawURL, old, prefix+"n="+url.QueryEscape(solved), 1), true
		}
	}
	return rawURL, false
}

// unsolvedIfNOnly marks err, which failed req before any solving began (no
// solver, no player URL), as ErrNUnsolved when an n is all req needed the
// player for: no encrypted signature rides it (needsNoPlayer has already
// handed back every URL that needs neither). A URL that also carries a
// signature fails over that first, and the error says so alone.
func unsolvedIfNOnly(req ResolveURLRequest, err error) error {
	if req.EncryptedSignature != "" {
		return err
	}
	return fmt.Errorf("%w: %w", ErrNUnsolved, err)
}

// needsNoPlayer reports whether req asks nothing of a player: no encrypted
// signature to append and no n to transform, neither handed in (NParam) nor
// in the URL's query, the one form RoutedResolveURL rewrites. Such a URL
// already is the fetchable one, and RoutedResolveURL hands it back unchanged,
// whatever PlayerURL says and whether or not there is a solver.
//
// yt-dlp asks no player about it either: _extract_formats solves a signature
// only `if encrypted_sig` and an n only `if query.get('n')`, so a direct URL
// with no n goes out as YouTube sent it (_video.py:3556-3579). Without this an
// extraction whose watch page took the player URL down with it would fail every
// VOD and manifest-free resolve, cipher-free visionos and android_vr URLs
// included, and one with a player URL would fail such a URL whenever that
// player cannot be solved with.
func needsNoPlayer(req ResolveURLRequest) bool {
	if req.EncryptedSignature != "" || req.NParam != "" {
		return false
	}
	rawQuery := ""
	if q := strings.Index(req.StreamURL, "?"); q >= 0 {
		rawQuery = req.StreamURL[q+1:]
	}
	rawN, _ := RawQueryParam(rawQuery, "n")
	return rawN == ""
}

// RawQueryParam extracts a query parameter's raw (percent-encoded) and decoded
// values from a raw query string. This is needed for accurate string replacement
// in URLs — url.Values.Get() returns only the decoded value, which may not match
// the raw URL when the value contains percent-encoded characters.
func RawQueryParam(rawQuery, key string) (raw, decoded string) {
	for part := range strings.SplitSeq(rawQuery, "&") {
		k, v, ok := strings.Cut(part, "=")
		if ok && k == key {
			decoded, _ = url.QueryUnescape(v)
			return v, decoded
		}
	}
	return "", ""
}
