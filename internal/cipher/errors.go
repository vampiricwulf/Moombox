package cipher

import "errors"

// Exported sentinel errors for cipher-package failures that consumers may
// classify (e.g. a player that nobody can solve vs a network blip).
// Producers wrap these with `fmt.Errorf("...: %w", ErrXxx)` so consumers
// can match via `errors.Is(err, ErrXxx)` while still surfacing the
// contextual prefix.
//
// Audit cross-cutting C3 sentinel migration follow-on.
var (
	// ErrPlayerJSFetch signals a network-layer failure fetching the
	// player.js file. Typically transient; consumer can retry with backoff.
	ErrPlayerJSFetch = errors.New("failed to fetch player JS")

	// ErrInputRequired signals a programmer-error: the caller passed an
	// empty player URL or stream URL where one is required.
	ErrInputRequired = errors.New("required cipher input is missing")
)

// ErrSolverUnavailable signals that nobody can solve anything at the moment,
// because no script worker can be started. A signature that a learned pattern
// answers does not fail with it. The download worker reads it as a failure
// every format of the player shares (systemicResolveFailure,
// internal/worker/challenge_free.go): while it lasts, only formats that need no
// player JS are left. Its text ends up in the job's error, for an operator, who
// knows the script worker as the YouTube helper.
var ErrSolverUnavailable = errors.New("the YouTube helper is not available")

// ErrNoSolverAnswers signals that no way leads to an answer (WorkerSolver):
// neither the port of ejs nor ejs itself can solve the challenge with the
// player's main script or its tv script, and YouTube has no newer one. The
// usual case is a player that YouTube has just changed and that ejs does not
// handle yet. But where memory is short, the worker can also end over each of
// the ways, so the text does not say that the player is at fault. The download
// worker reads it as a failure every format of the player shares, too, not as
// one format's.
var ErrNoSolverAnswers = errors.New("cipher: no solver has an answer for YouTube's player")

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
