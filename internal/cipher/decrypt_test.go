package cipher

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// These tests exercise RoutedResolveURL and RoutedDecryptNInURL over one
// solver, and over none.

// staticSolver answers what it has an answer for, or fails with its errors.
type staticSolver struct {
	sig    map[string]string
	sigErr error
	n      map[string]string
	nErr   error
}

func (s *staticSolver) Sig(_ context.Context, _, key string) (string, error) {
	return staticAnswer(s.sig, s.sigErr, key)
}

func (s *staticSolver) N(_ context.Context, _, key string) (string, error) {
	return staticAnswer(s.n, s.nErr, key)
}

func staticAnswer(answers map[string]string, err error, key string) (string, error) {
	if err != nil {
		return "", err
	}
	answer, ok := answers[key]
	if !ok {
		return "", errors.New("staticSolver: no answer")
	}
	return answer, nil
}

func TestRoutedResolveURL_NoSolver(t *testing.T) {
	// No way to resolve. Should error cleanly.
	_, err := RoutedResolveURL(context.Background(), nil, ResolveURLRequest{
		PlayerURL:          "https://www.youtube.com/s/player/cb017549/player_ias.vflset/en_US/base.js",
		StreamURL:          "https://example.com/stream",
		EncryptedSignature: "ABCDEF",
		SignatureKey:       "sig",
	})
	if err == nil {
		t.Fatal("expected error when there is no solver")
	}
}

func TestRoutedResolveURL_SigFailureIsReturned(t *testing.T) {
	// The solver fails. The error is the solver's, because the download worker
	// reads from it whether another format of the player would do any better.
	routed := &staticSolver{sigErr: fmt.Errorf("%w: nobody solves it", ErrPlayerJSStale)}
	_, err := RoutedResolveURL(context.Background(), routed, ResolveURLRequest{
		PlayerURL:          "https://www.youtube.com/s/player/cb017549/player_ias.vflset/en_US/base.js",
		StreamURL:          "https://example.com/stream",
		EncryptedSignature: "ABCDEF",
		SignatureKey:       "sig",
	})
	if !errors.Is(err, ErrPlayerJSStale) || !strings.Contains(fmt.Sprint(err), "nobody solves it") {
		t.Errorf("RoutedResolveURL = %v, want the solver's failure", err)
	}
}

func TestRoutedResolveURL_NoSigUsesRoutedNOnly(t *testing.T) {
	// No EncryptedSignature; URL has only an n-param, which the solver
	// handles.
	routed := &staticSolver{n: map[string]string{"raw-n": "decoded-n"}}
	res, err := RoutedResolveURL(context.Background(), routed, ResolveURLRequest{
		PlayerURL: "https://www.youtube.com/s/player/cb017549/player_ias.vflset/en_US/base.js",
		StreamURL: "https://example.com/videoplayback?n=raw-n",
	})
	if err != nil {
		t.Fatalf("RoutedResolveURL: %v", err)
	}
	if !strings.Contains(res.URL, "n=decoded-n") {
		t.Errorf("expected n-param replaced; got %q", res.URL)
	}
	if strings.Contains(res.URL, "n=raw-n") {
		t.Errorf("raw n still present: %q", res.URL)
	}
}

func TestRoutedDecryptNInURL_RoutedSolverHandlesN(t *testing.T) {
	routed := &staticSolver{n: map[string]string{"abc123": "def456"}}
	out, err := RoutedDecryptNInURL(context.Background(), routed,
		"https://www.youtube.com/s/player/cb017549/player_ias.vflset/en_US/base.js",
		"https://example.com/videoplayback?n=abc123&other=foo")
	if err != nil {
		t.Fatalf("RoutedDecryptNInURL: %v", err)
	}
	if !strings.Contains(out, "n=def456") {
		t.Errorf("expected routed n decryption; got %q", out)
	}
}

func TestRoutedDecryptNInURL_NoNParamPassesThrough(t *testing.T) {
	routed := &staticSolver{}
	raw := "https://example.com/videoplayback?other=foo"
	out, err := RoutedDecryptNInURL(context.Background(), routed,
		"https://www.youtube.com/s/player/cb017549/player_ias.vflset/en_US/base.js",
		raw)
	if err != nil || out != raw {
		t.Errorf("expected URL unchanged and no error when no n-param; got %q, %v vs %q", out, err, raw)
	}
}

// TestRoutedDecryptNInURL_NoSolverIsUnsolved: with no solver at all an n
// cannot be answered, and the URL is refused rather than returned unchanged
// (ErrNUnsolved). It used to come back as it was. The caller's time has
// nothing to do with it, so an ended context changes nothing.
func TestRoutedDecryptNInURL_NoSolverIsUnsolved(t *testing.T) {
	raw := "https://example.com/videoplayback?n=abc123"
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for _, ctx := range []context.Context{context.Background(), ended} {
		out, err := RoutedDecryptNInURL(ctx, nil,
			"https://www.youtube.com/s/player/cb017549/player_ias.vflset/en_US/base.js",
			raw)
		if !errors.Is(err, ErrNUnsolved) || out != "" {
			t.Errorf("RoutedDecryptNInURL with no solver, context %v = %q, %v; want \"\" and ErrNUnsolved", ctx.Err(), out, err)
		}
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
// error. The callers read ErrNUnsolved, ErrSolverUnavailable, ErrPlayerJSStale
// and ErrPlayerJSFetch as a player nobody can solve, and a live capture leaves
// its path on them, while a caller that ran out of its own time has learned
// nothing about the player. That holds whatever the solver says at that point:
// one that was waiting for something of its own says that it could not have it.
// The text still says so, for whoever reads the log. One that only hands the
// context's error back has nothing to add, and the text says it once.
//
// A solver that runs out of a time limit of its own, its caller still waiting,
// has failed like any other.
//
// Mutants: the check of the caller's context dropped for the signature, or for
// the n (their rows match a sentinel); the solver's error wrapped beside the
// context's (the same rows), or left out of the text; the context's error said
// twice; the solver's error read in place of the caller's context (the last rows
// are not ErrNUnsolved).
func TestACallerOutOfTimeGetsItsOwnError(t *testing.T) {
	const (
		plain  = "https://r1.googlevideo.com/videoplayback?itag=18"
		queryN = plain + "&n=" + nChallenge
		pathN  = "https://r1.googlevideo.com/videoplayback/id/abc.1/itag/299/n/" + nChallenge + "/sq/1"
	)
	routedResolve := func(ctx context.Context, s Solver, req ResolveURLRequest) (string, error) {
		req.PlayerURL = nTestPlayerURL
		res, err := RoutedResolveURL(ctx, s, req)
		if res == nil {
			return "", err
		}
		return res.URL, err
	}
	entries := []struct {
		name string
		isN  bool
		call func(context.Context, Solver) (string, error)
	}{
		{"RoutedResolveURL, a signature", false, func(ctx context.Context, s Solver) (string, error) {
			return routedResolve(ctx, s, ResolveURLRequest{StreamURL: plain, EncryptedSignature: "ENC"})
		}},
		{"RoutedResolveURL, a query n", true, func(ctx context.Context, s Solver) (string, error) {
			return routedResolve(ctx, s, ResolveURLRequest{StreamURL: queryN})
		}},
		{"ResolveFormatURL, a signature", false, func(ctx context.Context, s Solver) (string, error) {
			return ResolveFormatURL(ctx, s, nTestPlayerURL, ResolveFormatRequest{URL: plain, EncryptedSig: "ENC"})
		}},
		{"ResolveFormatURL, a query n", true, func(ctx context.Context, s Solver) (string, error) {
			return ResolveFormatURL(ctx, s, nTestPlayerURL, ResolveFormatRequest{URL: queryN})
		}},
		{"RoutedDecryptNInURL, a query n", true, func(ctx context.Context, s Solver) (string, error) {
			return RoutedDecryptNInURL(ctx, s, nTestPlayerURL, queryN)
		}},
		{"RoutedDecryptNInURL, a path n", true, func(ctx context.Context, s Solver) (string, error) {
			return RoutedDecryptNInURL(ctx, s, nTestPlayerURL, pathN)
		}},
	}
	unsolvable := []error{ErrNUnsolved, ErrSolverUnavailable, ErrPlayerJSStale, ErrPlayerJSFetch}

	for _, entry := range entries {
		for _, said := range []error{context.DeadlineExceeded, ErrSolverUnavailable, ErrPlayerJSStale, ErrPlayerJSFetch} {
			t.Run(entry.name+"/"+said.Error(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
					defer cancel()
					got, err := entry.call(ctx, waitingSolver{fmt.Errorf("still waiting: %w", said)})
					if !errors.Is(err, context.DeadlineExceeded) || got != "" {
						t.Errorf("= %q, %v; want no URL and the context's own error", got, err)
					}
					if !strings.Contains(fmt.Sprint(err), "still waiting: "+said.Error()) {
						t.Errorf("= %v, which does not say what the solver was waiting for", err)
					}
					for _, u := range unsolvable {
						if errors.Is(err, u) {
							t.Errorf("= %v, which reads as a player that cannot be solved (%v)", err, u)
						}
					}
				})
			})
		}

		t.Run(entry.name+"/nothing to add", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
				defer cancel()
				_, err := entry.call(ctx, waitingSolver{context.DeadlineExceeded})
				if !errors.Is(err, context.DeadlineExceeded) || strings.Count(fmt.Sprint(err), context.DeadlineExceeded.Error()) != 1 {
					t.Errorf("= %v, want the context's own error, said once", err)
				}
			})
		})

		t.Run(entry.name+"/a time limit of the solver's own", func(t *testing.T) {
			timedOut := &staticSolver{sigErr: context.DeadlineExceeded, nErr: context.DeadlineExceeded}
			got, err := entry.call(t.Context(), timedOut)
			if err == nil || got != "" || errors.Is(err, ErrNUnsolved) != entry.isN {
				t.Errorf("= %q, %v; want no URL and an error that is ErrNUnsolved for an n alone (n: %v)", got, err, entry.isN)
			}
		})
	}
}
