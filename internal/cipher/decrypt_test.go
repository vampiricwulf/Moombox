package cipher

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// These tests exercise RoutedResolveURL and RoutedDecryptNInURL over one
// solver, and over none. They rely on staticSolver (defined in
// solver_composite_test.go) which is package-scoped.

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
	// The solver fails. Should error cleanly, with the solver's failure.
	routed := &staticSolver{sigErr: errors.New("sidecar boom")}
	_, err := RoutedResolveURL(context.Background(), routed, ResolveURLRequest{
		PlayerURL:          "https://www.youtube.com/s/player/cb017549/player_ias.vflset/en_US/base.js",
		StreamURL:          "https://example.com/stream",
		EncryptedSignature: "ABCDEF",
		SignatureKey:       "sig",
	})
	if err == nil {
		t.Fatal("expected error when the solver fails the signature")
	}
	if !strings.Contains(err.Error(), "sidecar boom") {
		t.Errorf("expected error to carry the solver's failure; got: %v", err)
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

// captureSlog routes slog.Default through a buffer for the test. The routed
// n-param helpers log the solver's failure there, at Debug, as it happens.
func captureSlog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// TestRoutedResolveURL_SigFailureKeepsTheRoutedCauseWhenGojaFailsToo: the
// routed sig error used to be dropped on the floor before the goja fallback
// ran, so the error a caller saw was goja's alone — "no sig solver available
// for player X" — whether the sidecar was dead, the player was stale or ejs
// had found no solution. Both causes now travel, and the sidecar's stays the
// one errors.Is matches. Goja is asked inside the composite (owner ruling
// RV-12), and the error comes back through RoutedResolveURL as it was.
//
// Mutants this kills:
//   - the composite returning goja's error alone → errors.Is fails,
//     "no solutions" missing
//   - %w on the goja error instead              → errors.Is fails
func TestRoutedResolveURL_SigFailureKeepsTheRoutedCauseWhenGojaFailsToo(t *testing.T) {
	routed := newCompositeSolverWith(
		&staticSolver{sigErr: fmt.Errorf("%w: ejs solve sig: no solutions", ErrPlayerJSStale)},
		&staticSolver{sigErr: errors.New("goja: no solutions either")})
	_, err := RoutedResolveURL(context.Background(), routed, ResolveURLRequest{
		PlayerURL:          nTestPlayerURL,
		StreamURL:          "https://example.com/stream",
		EncryptedSignature: "ABCDEF",
		SignatureKey:       "sig",
	})
	if err == nil {
		t.Fatal("expected an error when the routed sig and the goja fallback both fail")
	}
	if !errors.Is(err, ErrPlayerJSStale) {
		t.Errorf("errors.Is(err, ErrPlayerJSStale) is false; the routed cause must stay the wrapped one: %v", err)
	}
	for _, want := range []string{"no solutions", "goja fallback: "} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

// TestRoutedDecryptNInURL_ErrorNamesEveryFailedPath: decryptFn swallowed the
// routed N error entirely, so the Warn its callers logged read "n decrypt
// unavailable for player X" for every failure alike. The routed cause is
// logged at Debug as it happens and carried into the error the URL now fails
// with (ErrNUnsolved, which replaced that Warn), with the goja outcome (or
// its absence) beside it, and stays the one errors.Is matches. Goja is asked
// inside the composite (owner rulings RV-11 and RV-12), which names it.
//
// Mutants this kills:
//   - the routed error dropped again   → "routed n: " / "no solutions" missing
//   - the goja outcome not carried     → "goja fallback: " missing
//   - the nil-goja shape misreported   → "(no goja fallback)" missing
//   - %v on the routed error           → errors.Is(ErrPlayerJSStale) fails
func TestRoutedDecryptNInURL_ErrorNamesEveryFailedPath(t *testing.T) {
	logs := captureSlog(t)
	side := &staticSolver{nErr: fmt.Errorf("%w: ejs solve n: no solutions", ErrPlayerJSStale)}
	routed := newCompositeSolverWith(side, &staticSolver{nErr: errors.New("goja: no n either")})
	const raw = "https://example.com/videoplayback?n=abc123"

	out, err := RoutedDecryptNInURL(context.Background(), routed, nTestPlayerURL, raw)
	if out != "" || !errors.Is(err, ErrNUnsolved) || !errors.Is(err, ErrPlayerJSStale) {
		t.Fatalf("RoutedDecryptNInURL = %q, %v; want \"\" and an error matching ErrNUnsolved and the routed ErrPlayerJSStale", out, err)
	}
	if !strings.Contains(logs.String(), "routed n-param decryption failed") {
		t.Errorf("log output does not carry the routed failure's Debug line:\n%s", logs.String())
	}
	for _, want := range []string{"routed n: ", "no solutions", "goja fallback: ", "query form"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}

	out, err = RoutedDecryptNInURL(context.Background(), newCompositeSolverWith(side, nil), nTestPlayerURL, raw)
	if out != "" || !errors.Is(err, ErrNUnsolved) {
		t.Fatalf("RoutedDecryptNInURL without goja = %q, %v; want \"\" and ErrNUnsolved", out, err)
	}
	for _, want := range []string{"routed n: ", "no solutions", "(no goja fallback)"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error without goja %q does not mention %q", err, want)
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

func (w waitingSolver) Batch(ctx context.Context, _ string, _, _ []string) (map[string]string, map[string]string, error) {
	<-ctx.Done()
	return nil, nil, w.err
}

// TestACallerOutOfTimeGetsItsOwnError: a signature or an n that is not answered
// because the caller's own context has ended fails the URL with that context's
// error. The callers read ErrNUnsolved, ErrSidecarUnavailable, ErrPlayerJSStale
// and ErrPlayerJSFetch as a player nobody can solve, and a live capture leaves
// its path on them, while a caller that ran out of its own time has learned
// nothing about the player. That holds whatever the solver says at that point:
// one that was waiting for something of its own says that it could not have it.
// The text still says so, for whoever reads the log.
//
// A solver that runs out of a time limit of its own, its caller still waiting,
// has failed like any other.
//
// Mutants: the check of the caller's context dropped for the signature, or for
// the n (their rows match a sentinel); the solver's error wrapped beside the
// context's (the same rows), or left out of the text; the solver's error read in
// place of the caller's context (the last rows are not ErrNUnsolved).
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
	unsolvable := []error{ErrNUnsolved, ErrSidecarUnavailable, ErrPlayerJSStale, ErrPlayerJSFetch}

	for _, entry := range entries {
		for _, said := range []error{context.DeadlineExceeded, ErrSidecarUnavailable, ErrPlayerJSStale, ErrPlayerJSFetch} {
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

		t.Run(entry.name+"/a time limit of the solver's own", func(t *testing.T) {
			timedOut := &staticSolver{sigErr: context.DeadlineExceeded, nErr: context.DeadlineExceeded}
			got, err := entry.call(t.Context(), timedOut)
			if err == nil || got != "" || errors.Is(err, ErrNUnsolved) != entry.isN {
				t.Errorf("= %q, %v; want no URL and an error that is ErrNUnsolved for an n alone (n: %v)", got, err, entry.isN)
			}
		})
	}
}
