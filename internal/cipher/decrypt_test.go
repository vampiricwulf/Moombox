package cipher

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

// staticSolver answers an n that it has an answer for, or fails with its errors.
type staticSolver struct {
	sigErr error
	n      map[string]string
	nErr   error
}

func (s *staticSolver) Sig(context.Context, string, string) (string, error) { return "", s.sigErr }

func (s *staticSolver) N(_ context.Context, _, key string) (string, error) { return s.n[key], s.nErr }

func TestRoutedResolveURL_SigFailureIsReturned(t *testing.T) {
	// The error is the solver's, because the download worker reads from it whether
	// another format of the player would do any better.
	routed := &staticSolver{sigErr: fmt.Errorf("%w: nobody solves it", ErrNoSolverAnswers)}
	_, err := RoutedResolveURL(context.Background(), routed, ResolveURLRequest{
		PlayerURL:          "https://www.youtube.com/s/player/cb017549/player_ias.vflset/en_US/base.js",
		StreamURL:          "https://example.com/stream",
		EncryptedSignature: "ABCDEF",
		SignatureKey:       "sig",
	})
	if !errors.Is(err, ErrNoSolverAnswers) || errors.Is(err, ErrNUnsolved) {
		t.Errorf("RoutedResolveURL = %v, want the solver's failure and nothing about an n", err)
	}
}

// waitingSolver has no answer yet: it keeps its caller waiting until the
// caller's context ends, and fails with err then.
type waitingSolver struct{ err error }

func (w waitingSolver) Sig(ctx context.Context, _, _ string) (string, error) {
	<-ctx.Done()
	return "", w.err
}

func (w waitingSolver) N(ctx context.Context, _, _ string) (string, error) {
	<-ctx.Done()
	return "", w.err
}

// TestACallerOutOfTimeGetsItsOwnError: a signature or an n that is not answered
// because the caller's own context has ended fails the URL with that context's
// error. The callers read ErrNUnsolved and the solver's errors as a player
// nobody can solve, and a live capture leaves its path on them, while a caller
// that ran out of its own time has learned nothing about the player. That holds
// whatever the solver says at that point: one that was waiting for something of
// its own says that it could not have it.
//
// Mutants: the check of the caller's context dropped for the signature, or for
// the n (their rows match a sentinel); the solver's error wrapped beside the
// context's (the same rows).
func TestACallerOutOfTimeGetsItsOwnError(t *testing.T) {
	const (
		plain  = "https://r1.googlevideo.com/videoplayback?itag=18"
		queryN = plain + "&n=" + nChallenge
		pathN  = "https://r1.googlevideo.com/videoplayback/id/abc.1/itag/299/n/" + nChallenge + "/sq/1"
	)
	for name, call := range map[string]func(context.Context, Solver) (string, error){
		"a signature": func(ctx context.Context, s Solver) (string, error) {
			return ResolveFormatURL(ctx, s, nTestPlayerURL, ResolveFormatRequest{URL: plain, EncryptedSig: "ENC"})
		},
		"a query n": func(ctx context.Context, s Solver) (string, error) {
			return ResolveFormatURL(ctx, s, nTestPlayerURL, ResolveFormatRequest{URL: queryN})
		},
		"a path n": func(ctx context.Context, s Solver) (string, error) {
			return RoutedDecryptNInURL(ctx, s, nTestPlayerURL, pathN)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
				defer cancel()
				got, err := call(ctx, waitingSolver{ErrSolverUnavailable})
				if !errors.Is(err, context.DeadlineExceeded) || got != "" {
					t.Errorf("= %q, %v; want no URL and the context's own error", got, err)
				}
				if errors.Is(err, ErrNUnsolved) || errors.Is(err, ErrSolverUnavailable) {
					t.Errorf("= %v, which reads as a player that cannot be solved", err)
				}
			})
		})
	}
}
