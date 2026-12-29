package worker

import (
	"context"
	"fmt"
	"sync"

	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/youtube"
)

// cipherMissingWarnedURLs deduplicates the "cipher needed but missing"
// warning per playerURL, so a session that probes the same player many
// times only logs once. This is the relocated version of the
// parse-phase cipherNeededButMissing warning that lived in
// parseFormatsWithCipher pre-Stage-3 — we now warn at the moment a
// strategy actually needs to resolve a sigCipher format and finds no
// solver wired, which is the right semantic point.
var cipherMissingWarnedURLs sync.Map // map[playerURL]struct{}

// warnLog calls logger.Warn when logger is non-nil. Wraps every
// logger.Warn call in this file so a nil JobContext.Logger doesn't
// panic — the alternative (typed nil-guard at every call site) is
// noisier.
func warnLog(logger interface {
	Warn(msg string, args ...any)
}, msg string, args ...any) {
	if logger != nil {
		logger.Warn(msg, args...)
	}
}

func infoLog(logger interface {
	Info(msg string, args ...any)
}, msg string, args ...any) {
	if logger != nil {
		logger.Info(msg, args...)
	}
}

// resolveFormatURLByItag finds the Format with matching itag in the
// pool, then runs cipher.ResolveFormatURL to produce a fetchable URL.
// Returns the resolved URL or an error.
//
// Strategies that reach a chosen format via an intermediate type
// (manifestless DASH builds DashStreamInfo from Format) should call
// this helper rather than piping EncryptedSig/SigKey through the
// intermediate. Strategies that already hold the *youtube.Format can
// call cipher.ResolveFormatURL directly.
//
// When the format requires sig decryption but no cipher solver is
// wired, emits a one-shot per-playerURL Warn and returns an error so
// the strategy bubbles up cleanly.
func resolveFormatURLByItag(
	ctx context.Context,
	formats []youtube.Format,
	itag int,
	solver cipher.Solver,
	playerURL string,
	logger interface {
		Warn(msg string, args ...any)
	},
) (string, error) {
	for i := range formats {
		if formats[i].Itag != itag {
			continue
		}
		f := &formats[i]
		if f.EncryptedSig != "" && solver == nil {
			if _, loaded := cipherMissingWarnedURLs.LoadOrStore(playerURL, struct{}{}); !loaded {
				warnLog(logger, "[Cipher] format requires sig decryption but no cipher solver is wired",
					"playerURL", playerURL, "itag", itag)
			}
			return "", fmt.Errorf("cipher: format %d requires sig but no solver wired: %w", itag, cipher.ErrSidecarUnavailable)
		}
		// Solved by the player the format's own client was asked on.
		return cipher.ResolveFormatURL(ctx, solver, f.SolverPlayerURL(playerURL), cipher.ResolveFormatRequest{
			URL:          f.URL,
			EncryptedSig: f.EncryptedSig,
			SigKey:       f.SigKey,
		})
	}
	return "", fmt.Errorf("itag %d not found in format pool", itag)
}

// resolveManifestlessStream wraps resolveFormatURLByItag with bounded
// re-selection: on resolve failure for the chosen DashStreamInfo,
// excludes its itag and runs SelectBestDashStream once more before
// giving up. Returns (resolvedURL, replacementStream, err).
// replacementStream is non-nil only when the second selection picked a
// different stream than the original — caller substitutes it.
//
// In practice cipher failures are systemic (works for all formats from
// a player or none), so the re-selection rarely fires; this is a hedge
// against the rare case where one specific URL is broken while
// siblings work. A failure that IS systemic (systemicResolveFailure: the
// sidecar down or not configured, a player ejs cannot solve, an n no solver
// answered, no player URL) skips it — the next itag would fail alike — and
// comes back at once marked errChallengesUnsolvable, which the
// orchestrator's challenge-free fallback acts on (setupWithFallback): the
// live HLS playlist for a capture still on air, the formats that need no
// player JS for a post-live one.
//
// Once ctx has ended, any failure comes back at once. The setup is over then,
// and a format that needs nothing solved would have it succeed all the same,
// with a stand-in that the whole capture is made of.
func resolveManifestlessStream(
	ctx context.Context,
	formatPool []youtube.Format,
	candidates []DashStreamInfo,
	chosen *DashStreamInfo,
	preferItag int,
	maxRes int,
	isVideo bool,
	qualityPref string,
	prefer60fps bool,
	preferHDR bool,
	solver cipher.Solver,
	playerURL string,
	excluded map[int]bool,
	logger interface {
		Warn(msg string, args ...any)
		Info(msg string, args ...any)
	},
) (string, *DashStreamInfo, error) {
	resolved, err := resolveFormatURLByItag(ctx, formatPool, chosen.Itag, solver, playerURL, logger)
	if err == nil {
		return resolved, nil, nil
	}
	if f := formatByItag(formatPool, chosen.Itag); ctx.Err() != nil || systemicResolveFailure(err, f, playerURL) {
		return "", nil, fmt.Errorf("itag %d: %w", chosen.Itag, markChallengeFailure(err, f, playerURL))
	}

	warnLog(logger, "[Cipher] format resolve failed; attempting re-selection",
		"itag", chosen.Itag, "err", err)
	excluded[chosen.Itag] = true

	// Filter candidates excluding the broken itag + any prior failures.
	filtered := make([]DashStreamInfo, 0, len(candidates))
	for i := range candidates {
		if excluded[candidates[i].Itag] {
			continue
		}
		filtered = append(filtered, candidates[i])
	}
	// The resolve error rides both give-ups below, wrapped: it is the reason
	// the stream has no URL (cipher.ErrNUnsolved for an n no solver answered),
	// and dropping it left the job's error naming the re-selection alone.
	if len(filtered) == 0 {
		return "", nil, fmt.Errorf("no remaining candidates after excluding itag %d: %w", chosen.Itag, err)
	}

	retry := SelectBestDashStream(filtered, preferItag, maxRes, isVideo, qualityPref, prefer60fps, preferHDR)
	if retry == nil {
		return "", nil, fmt.Errorf("re-selection produced no candidate after excluding itag %d: %w", chosen.Itag, err)
	}

	resolved, err = resolveFormatURLByItag(ctx, formatPool, retry.Itag, solver, playerURL, logger)
	if err != nil {
		return "", nil, fmt.Errorf("re-selection itag %d also failed to resolve: %w", retry.Itag, markChallengeFailure(err, formatByItag(formatPool, retry.Itag), playerURL))
	}
	infoLog(logger, "[Cipher] re-selection succeeded", "originalItag", chosen.Itag, "newItag", retry.Itag)
	return resolved, retry, nil
}

// resolveFormatURL is the non-itag-lookup variant for strategies that
// already hold the chosen *youtube.Format (e.g. VOD).
func resolveFormatURL(
	ctx context.Context,
	f *youtube.Format,
	solver cipher.Solver,
	playerURL string,
	logger interface {
		Warn(msg string, args ...any)
	},
) (string, error) {
	if f == nil {
		return "", fmt.Errorf("resolve format URL: nil format")
	}
	if f.EncryptedSig != "" && solver == nil {
		if _, loaded := cipherMissingWarnedURLs.LoadOrStore(playerURL, struct{}{}); !loaded {
			warnLog(logger, "[Cipher] format requires sig decryption but no cipher solver is wired",
				"playerURL", playerURL, "itag", f.Itag)
		}
		return "", fmt.Errorf("cipher: format %d requires sig but no solver wired: %w", f.Itag, cipher.ErrSidecarUnavailable)
	}
	return cipher.ResolveFormatURL(ctx, solver, f.SolverPlayerURL(playerURL), cipher.ResolveFormatRequest{
		URL:          f.URL,
		EncryptedSig: f.EncryptedSig,
		SigKey:       f.SigKey,
	})
}
