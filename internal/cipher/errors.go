package cipher

import "errors"

// Exported sentinel errors for cipher-package failures that consumers may
// classify (e.g. cipher-rotation vs network-blip vs extractor-needs-update).
// Producers wrap these with `fmt.Errorf("...: %w", ErrXxx)` so consumers
// can match via `errors.Is(err, ErrXxx)` while still surfacing the
// contextual prefix.
//
// Audit cross-cutting C3 sentinel migration follow-on.
var (
	// ErrExtractorMismatch signals that the Go port of ejs (PreparePlayer)
	// could not prepare the player: it does not parse, it is not in either of
	// the two shapes ejs knows, or no URL-builder function is found in it.
	// Typically means YouTube changed the player in a way ejs does not handle
	// yet.
	ErrExtractorMismatch = errors.New("cipher extractor pattern did not match player JS")

	// ErrPlayerJSFetch signals a network-layer failure fetching the
	// player.js file. Typically transient; consumer can retry with backoff.
	ErrPlayerJSFetch = errors.New("failed to fetch player JS")

	// ErrInputRequired signals a programmer-error: the caller passed an
	// empty player URL or stream URL where one is required.
	ErrInputRequired = errors.New("required cipher input is missing")
)

// ErrSolverUnavailable signals that nobody can solve anything at the moment: no
// script worker can be started, or the caller has no solver at all. A signature
// that a learned pattern answers does not fail with it. The download worker
// reads it as a failure every format of the player shares
// (systemicResolveFailure, internal/worker/challenge_free.go): while it lasts,
// only formats that need no player JS are left.
var ErrSolverUnavailable = errors.New("cipher: the solver is not available")

// ErrPlayerJSStale signals that no way leads to an answer (WorkerSolver):
// neither the port of ejs nor ejs itself can solve the challenge with the
// player's main script or its tv script, and YouTube has no newer one. The
// usual case is a player that YouTube has just changed and that ejs does not
// handle yet. The download worker reads it as a failure every format of the
// player shares, too, not as one format's.
var ErrPlayerJSStale = errors.New("cipher: player JS is stale or unsupported")

// ErrNUnsolved signals a stream URL that carries an n challenge without a valid
// answer: the solver failed, or answered with something that is not an answer
// (checkNResult), or there was no player or no solver to ask, or the n does not
// percent-decode (errNUndecodable), or the answer could not be put in the
// challenge's place.
// RoutedResolveURL (and so ResolveFormatURL) and RoutedDecryptNInURL return
// it, wrapping the cause. An n that went unanswered because the caller's own
// context ended is not one of these: it fails with that context's error.
//
// It used to be no error at all: the URL went out with its n as YouTube sent
// it, and a Warn said "downloads may be throttled". yt-dlp dropped that
// premise in 800ec085c (2024-06-21, "Skip formats if nsig decoding fails",
// ref youtube-dl#32815), because such URLs are refused outright: an HTTPS
// format whose n has no answer is skipped (`if not n_result: continue`,
// _video.py:3570-3580), and an HLS or DASH manifest is used only `if solved_n
// or not n_challenge` (_video.py:3692-3713, 3730-3751, d20f58d72). The
// consumers here do the same: the VOD and manifest-free strategies treat it
// as their format's resolve failure, and the DASH and HLS strategies fail
// their setup on it rather than download segments that 403.
var ErrNUnsolved = errors.New("cipher: n challenge unsolved")
