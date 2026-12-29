package cipher

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
)

// RoutedResolveURL applies signature and n-parameter decryption to a stream
// URL. It asks solver for each, and solver alone decides who answers and in
// which order (owner rulings RV-11 and RV-12). A nil solver means that there is
// nobody to ask.
//
// A URL that asks nothing of a player resolves to itself, with or without a
// player URL and a solver (needsNoPlayer).
//
// The URL is edited as a string, which keeps the order of its parameters:
// url.Values.Encode() sorts them, and YouTube's signature check answers a
// reordered URL with HTTP 403.
//
// A signature that solver does not answer fails the URL, since the CDN refuses
// an unsigned one, and the caller can act on the error. So does an n in the
// query, with ErrNUnsolved; see solveN for what counts as an answer. When
// solver fails once ctx has ended, either fails with ctx's error instead
// (outOfTime).
func RoutedResolveURL(ctx context.Context, solver Solver, req ResolveURLRequest) (*ResolveURLResponse, error) {
	if req.StreamURL == "" {
		return nil, fmt.Errorf("stream URL: %w", ErrInputRequired)
	}
	// Ahead of the solver and player checks below: neither is needed for it.
	if needsNoPlayer(req) {
		return &ResolveURLResponse{URL: req.StreamURL}, nil
	}
	if solver == nil {
		return nil, unsolvedIfNOnly(req, fmt.Errorf("cipher: no solver available"))
	}
	if req.PlayerURL == "" {
		return nil, unsolvedIfNOnly(req, fmt.Errorf("player URL is required"))
	}

	result := req.StreamURL
	playerID := PlayerIDFromURL(req.PlayerURL)

	// --- Sig decryption: appended as a new query parameter ---
	if req.EncryptedSignature != "" {
		decryptedSig, err := solver.Sig(ctx, playerID, req.EncryptedSignature)
		if err != nil {
			what := "signature (player " + playerID + ")"
			if ctx.Err() != nil {
				return nil, outOfTime(ctx, what, err)
			}
			return nil, fmt.Errorf("cipher: %s: %w", what, err)
		}
		sigKey := req.SignatureKey
		if sigKey == "" {
			sigKey = "sig"
		}
		sep := "&"
		if !strings.Contains(result, "?") {
			sep = "?"
		}
		result = result + sep + url.QueryEscape(sigKey) + "=" + url.QueryEscape(decryptedSig)
	}

	// --- N-param decryption: the answer replaces the challenge in place ---
	//
	// The query is cut out at the first '?' rather than with url.Parse, whose
	// strict validation has stumbled on decrypted signatures with reserved
	// characters. The raw (percent-encoded) form of the n is what the
	// replacement has to look for: the decoded one is not in the URL when the
	// value holds %2F or %3D.
	rawQuery := ""
	if q := strings.Index(result, "?"); q >= 0 {
		rawQuery = result[q+1:]
	}
	rawN, decodedN := RawQueryParam(rawQuery, "n")
	nParam := req.NParam
	if nParam != "" {
		// An n handed in is decoded already. The URL's own raw form is still
		// what is replaced.
		decodedN = nParam
		if rawN == "" {
			rawN = url.QueryEscape(nParam)
		}
	} else {
		nParam = decodedN
	}
	if nParam == "" && rawN != "" {
		return nil, fmt.Errorf("%w (player %s): %w", ErrNUnsolved, playerID, errNUndecodable)
	}
	if nParam != "" && rawN != "" {
		decryptedN, err := solveN(ctx, solver, playerID, nParam)
		if err != nil {
			// An n left as YouTube sent it is refused, not throttled: this
			// used to be a Warn and the URL as it came (ErrNUnsolved).
			return nil, unsolvedN(ctx, "player "+playerID, err)
		}
		var ok bool
		if result, ok = replaceQueryN(result, rawN, decryptedN); !ok {
			return nil, fmt.Errorf("%w (player %s): no n parameter in the URL to replace", ErrNUnsolved, playerID)
		}
	}

	return &ResolveURLResponse{URL: result}, nil
}

// solveN asks solver for the answer to one n challenge, for RoutedResolveURL
// and RoutedDecryptNInURL, which hand its error to unsolvedN. An answer that
// checkNResult says is no answer counts as solver failing. It is checked here
// for a solver that hands on whatever the player's n function returned. The
// error is the solver's as it came (ErrPlayerJSStale, ErrSolverUnavailable).
func solveN(ctx context.Context, solver Solver, playerID, challenge string) (string, error) {
	dec, err := solver.N(ctx, playerID, challenge)
	if err == nil {
		err = checkNResult(challenge, dec)
	}
	if err != nil {
		slog.Debug("cipher: n-param decryption failed", "player", playerID, "err", err)
		return "", err
	}
	return dec, nil
}

// unsolvedN is the error of a URL whose n solveN got no answer for, because of
// err. where says which n it is. It wraps ErrNUnsolved, on which a download
// gives up every format of the player, and a live capture its path, to which it
// can return once in a run. A caller whose own context has ended gets that
// context's error instead (outOfTime).
func unsolvedN(ctx context.Context, where string, err error) error {
	if ctx.Err() != nil {
		return outOfTime(ctx, "n challenge ("+where+")", err)
	}
	return fmt.Errorf("%w (%s): %w", ErrNUnsolved, where, err)
}

// outOfTime is the error for a caller whose own context has ended without an
// answer to its challenge, which what names. It is that context's error, with
// err, the solver's, as text only. The caller has run out of time, which says
// nothing about the player, and err can claim otherwise: a solver that was
// waiting for something reports that it could not have it.
func outOfTime(ctx context.Context, what string, err error) error {
	if err == ctx.Err() { // the solver has nothing to add
		return fmt.Errorf("cipher: %s: %w", what, err)
	}
	return fmt.Errorf("cipher: %s: %w (%v)", what, ctx.Err(), err)
}

// RoutedDecryptNInURL solves the n challenge of rawURL in both forms a
// googlevideo URL carries one, the path's /n/<value>/ (at least 10
// characters) and the query's n=, through solveN, and returns the URL with each
// answer in its challenge's place. A URL that carries no n comes back unchanged
// with a nil error, whatever the player and solver.
//
// An n it cannot answer fails the URL: the error wraps ErrNUnsolved and the
// URL is "". That is no player URL to solve with (the solver is not asked), no
// solver, a solver that fails or answers with no answer (checkNResult), or a
// query n that does not percent-decode (errNUndecodable). When solver fails once
// ctx has ended, the URL fails with ctx's error instead (unsolvedN).
// It used to hand the URL back unchanged with a Warn that downloads "may be
// throttled", and its callers downloaded segments that 403. yt-dlp uses a
// manifest only once its path n is solved and the answer is in the path
// (`solved_n = n_result in manifest_path`, _video.py:3699, 3737, d20f58d72);
// here both forms' answers land by construction, the challenge replaced
// being the one just read out of the URL.
//
// The path form is read only when its value is at least 10 characters: the
// match is a bare "/n/" substring, and the floor is the shape check the
// original path regex made of "values that look like encrypted n-params"
// (`/n/([a-zA-Z0-9_-]{10,})/`). yt-dlp's get_manifest_n_challenge takes any
// `/n/([^/]+)/` (_video.py:3292-3298); a real challenge is well over the
// floor, so the two read the same URLs.
//
// playerURL is the player.js URL, which names the player that solver is asked
// about (PlayerIDFromURL).
func RoutedDecryptNInURL(ctx context.Context, solver Solver, playerURL, rawURL string) (string, error) {
	if rawURL == "" {
		return rawURL, nil
	}
	solve := func(challenge, form string) (string, error) {
		if playerURL == "" {
			return "", fmt.Errorf("%w (%s form): no player URL to solve it with", ErrNUnsolved, form)
		}
		if solver == nil {
			return "", fmt.Errorf("%w (%s form): no solver to ask", ErrNUnsolved, form)
		}
		// Not before the first check: PlayerIDFromURL warns of a URL it
		// cannot read an id from, "" included, and its callers now ask with
		// no player URL too (a URL with no n needs none).
		playerID := PlayerIDFromURL(playerURL)
		dec, err := solveN(ctx, solver, playerID, challenge)
		if err != nil {
			return "", unsolvedN(ctx, fmt.Sprintf("player %s, %s form", playerID, form), err)
		}
		return dec, nil
	}

	result := rawURL

	// Path-encoded n: /n/{value}/
	const pathPrefix = "/n/"
	if idx := strings.Index(result, pathPrefix); idx >= 0 {
		rest := result[idx+len(pathPrefix):]
		if encryptedN, _, ok := strings.Cut(rest, "/"); ok && len(encryptedN) >= 10 {
			dec, err := solve(encryptedN, "path")
			if err != nil {
				return "", err
			}
			// Always lands: the segment replaced is the one just found.
			result = strings.Replace(result, pathPrefix+encryptedN+"/", pathPrefix+dec+"/", 1)
		}
	}

	// Query-string n param.
	rawQuery := ""
	if q := strings.Index(result, "?"); q >= 0 {
		rawQuery = result[q+1:]
	}
	rawN, decodedN := RawQueryParam(rawQuery, "n")
	if rawN != "" && decodedN == "" {
		return "", fmt.Errorf("%w (query form): %w", ErrNUnsolved, errNUndecodable)
	}
	if rawN != "" {
		dec, err := solve(decodedN, "query")
		if err != nil {
			return "", err
		}
		// Always lands too: rawN was read from this URL's own query, where
		// it follows a "?" or a "&". RoutedResolveURL's n can come from
		// elsewhere (NParam), and there a miss is checked.
		result, _ = replaceQueryN(result, rawN, dec)
	}

	return result, nil
}

// ResolveFormatRequest carries the parsed components of a YouTube Format
// that ResolveFormatURL needs to produce a fetchable URL. URL is the raw
// stream URL (either a direct URL from streamingData.formats[].url or
// the `url=` value parsed out of a signatureCipher entry).
// EncryptedSig + SigKey describe the sigCipher contribution; both are
// empty when the format shipped with a direct URL.
type ResolveFormatRequest struct {
	URL          string
	EncryptedSig string
	SigKey       string // defaults to "signature" when empty
}

// ResolveFormatURL turns a parsed YouTube Format into a fetchable URL by
// combining sig-decryption (when EncryptedSig is set) with n-param
// decryption (always, since YouTube format URLs always carry an
// encrypted n).
//
// This was previously done eagerly in parseFormatsWithCipher for every
// format in the response (7-26 calls per stream setup); deferring to
// post-selection means only the chosen format(s) pay the cost. See
// docs/plans/cipher-pipeline-rework.md Stage 3.
//
// On error the caller (worker strategy) should mark this format as
// broken in its in-memory exclusion set and re-run selection, unless
// ctx has ended, which ends the setup. This function is stateless — it
// has no knowledge of what alternatives exist or what "broken" means in
// the strategy context.
func ResolveFormatURL(ctx context.Context, solver Solver, playerURL string, req ResolveFormatRequest) (string, error) {
	if req.URL == "" {
		return "", fmt.Errorf("cipher: resolve format: empty URL")
	}
	urlReq := ResolveURLRequest{
		StreamURL:          req.URL,
		PlayerURL:          playerURL,
		EncryptedSignature: req.EncryptedSig,
		SignatureKey:       req.SigKey,
	}
	if req.EncryptedSig != "" && urlReq.SignatureKey == "" {
		urlReq.SignatureKey = "signature"
	}
	resp, err := RoutedResolveURL(ctx, solver, urlReq)
	if err != nil {
		return "", err
	}
	return resp.URL, nil
}

// GetSts returns the signatureTimestamp for a player URL.
func (s *Players) GetSts(ctx context.Context, playerURL string) (string, error) {
	if s.stsCache == nil {
		s.stsCache = NewStsCache()
	}
	return s.stsCache.GetSts(ctx, s.playerCache, playerURL)
}
