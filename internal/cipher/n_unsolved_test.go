package cipher

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// nTestPlayerURL is the player every row below solves under.
const nTestPlayerURL = "https://www.youtube.com/s/player/cb017549/player_ias.vflset/en_US/base.js"

// The n challenge every row carries, and the answer a working solver gives.
const (
	nChallenge = "abcdefghijk"
	nAnswer    = "SOLVEDvalue"
)

// TestNUnsolvedFailsTheURL is audit G9 and G14 at the cipher package's three
// entry points. An n challenge that no solver answered used to leave the URL
// as YouTube sent it, err nil, behind a Warn that "downloads may be
// throttled" — but such URLs are refused, which is why yt-dlp skips the
// format (800ec085c, _video.py:3570-3580) — and an answer was installed
// whatever it was, the player's exception sentinel included (an n function
// that throws returns "<prefix>_<challenge>", which yt-dlp's
// validate_nsig_challenge_output rejects: jsc/_director.py:265-278). Each row
// is a way of getting no answer, and each entry point now fails the URL with
// ErrNUnsolved and hands back no URL.
//
// Mutants: checkNResult's suffix arm dropped, or solveN not checking the
// solver's answer (the sentinel row installs "enhanced_except_…");
// RoutedResolveURL's failure turned back into a Warn and the URL as it came
// (every ResolveFormatURL row returns the URL); RoutedDecryptNInURL's
// likewise, per form (that form's rows return the URL); the solver's own error
// as text only (the first row, whose cause the download worker looks for).
func TestNUnsolvedFailsTheURL(t *testing.T) {
	for _, tc := range []struct {
		name   string
		solver Solver
		cause  error // in the error beside ErrNUnsolved
	}{
		{"the solver fails", &staticSolver{nErr: fmt.Errorf("%w: nobody solves it", ErrNoSolverAnswers)}, ErrNoSolverAnswers},
		{"the solver answers with the exception sentinel", &staticSolver{n: map[string]string{nChallenge: "enhanced_except_AAAAAAAA_" + nChallenge}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, entry := range []struct {
				name string
				call func() (string, error)
			}{
				{"ResolveFormatURL (query)", func() (string, error) {
					return ResolveFormatURL(context.Background(), tc.solver, nTestPlayerURL,
						ResolveFormatRequest{URL: "https://r1.googlevideo.com/videoplayback?itag=18&n=" + nChallenge + "&c=TVHTML5"})
				}},
				{"RoutedDecryptNInURL (query)", func() (string, error) {
					return RoutedDecryptNInURL(context.Background(), tc.solver, nTestPlayerURL,
						"https://r1.googlevideo.com/videoplayback?itag=18&n="+nChallenge)
				}},
				{"RoutedDecryptNInURL (path)", func() (string, error) {
					return RoutedDecryptNInURL(context.Background(), tc.solver, nTestPlayerURL,
						"https://r1.googlevideo.com/videoplayback/id/abc.1/itag/299/n/"+nChallenge+"/sq/1")
				}},
			} {
				got, err := entry.call()
				if !errors.Is(err, ErrNUnsolved) {
					t.Errorf("%s = %q, %v; want ErrNUnsolved", entry.name, got, err)
					continue
				}
				if got != "" {
					t.Errorf("%s handed back %q with its error; want no URL", entry.name, got)
				}
				if tc.cause != nil && !errors.Is(err, tc.cause) {
					t.Errorf("%s = %v; want the solver's own error in it", entry.name, err)
				}
				for _, leak := range []string{nChallenge, "enhanced_except"} {
					if strings.Contains(err.Error(), leak) {
						t.Errorf("%s error quotes the n or its answer (%q): %v", entry.name, leak, err)
					}
				}
			}
		})
	}
}

// TestNUnsolvedWithNothingToSolveWith: an n with no player URL has no answer
// either, and the solver is not asked, since there is no player id to ask under.
//
// Mutants: either function's no-player guard dropped (the solver is asked under
// player ""); RoutedResolveURL's failure not marked (it is not ErrNUnsolved).
func TestNUnsolvedWithNothingToSolveWith(t *testing.T) {
	asked := 0
	routed := &fakeRoutedSolver{NFn: func(string) (string, error) { asked++; return nAnswer, nil }}
	if got, err := RoutedDecryptNInURL(context.Background(), routed, "",
		"https://r1.googlevideo.com/videoplayback/id/abc.1/n/"+nChallenge+"/sq/1"); !errors.Is(err, ErrNUnsolved) || got != "" {
		t.Errorf("RoutedDecryptNInURL with no player URL = %q, %v; want \"\" and ErrNUnsolved", got, err)
	}
	if got, err := ResolveFormatURL(context.Background(), routed, "",
		ResolveFormatRequest{URL: "https://r1.googlevideo.com/videoplayback?itag=18&n=" + nChallenge}); !errors.Is(err, ErrNUnsolved) || got != "" {
		t.Errorf("ResolveFormatURL with no player URL = %q, %v; want \"\" and ErrNUnsolved", got, err)
	}
	if asked != 0 {
		t.Errorf("the solver was asked %d times with no player URL; want none", asked)
	}
}

// TestNPathFormIsReplaced: the path form /n/<challenge>/ — what live DASH
// segment URLs and HLS manifest URLs carry — gets its answer in place, the
// rest of the URL untouched, and a URL carrying both forms has each replaced
// with its own answer. In the query both the challenge and its answer are
// percent-encoded.
//
// Mutants: the path form skipped (the first row keeps its challenge); its
// answer written into the query form's place (the second row's query keeps
// its challenge); the raw n handed to the solver (it does not know that one).
func TestNPathFormIsReplaced(t *testing.T) {
	routed := &staticSolver{n: map[string]string{nChallenge: nAnswer, "qq+qq": "Q+ANSWER"}}
	for _, tc := range []struct{ in, want string }{
		{
			"https://r4---sn.googlevideo.com/videoplayback/id/abc.1/itag/299/n/" + nChallenge + "/sq/1",
			"https://r4---sn.googlevideo.com/videoplayback/id/abc.1/itag/299/n/" + nAnswer + "/sq/1",
		},
		{
			"https://manifest.googlevideo.com/api/manifest/hls_variant/n/" + nChallenge + "/file/index.m3u8?n=qq%2Bqq&x=1",
			"https://manifest.googlevideo.com/api/manifest/hls_variant/n/" + nAnswer + "/file/index.m3u8?n=Q%2BANSWER&x=1",
		},
	} {
		got, err := RoutedDecryptNInURL(context.Background(), routed, nTestPlayerURL, tc.in)
		if err != nil {
			t.Errorf("RoutedDecryptNInURL(%q): %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("RoutedDecryptNInURL(%q)\n got %q\nwant %q", tc.in, got, tc.want)
		}
	}
}

// TestNThatDoesNotDecodeIsUnsolved: a query n whose raw value does not
// percent-decode is an n present with no challenge to hand a solver
// (RawQueryParam reads it as ""). Both entry points used to skip it and
// hand the URL back as it came, err nil — the n left as YouTube sent it, as
// refused as one no solver answered. Now each fails it with ErrNUnsolved and
// no URL, without quoting the value. And no solver is asked: every way fails on
// an empty challenge, and then the player counts as one that nobody can solve,
// for all other jobs as well.
//
// Mutants: the undecodable check dropped in RoutedResolveURL or in
// RoutedDecryptNInURL (that row asks the solver).
func TestNThatDoesNotDecodeIsUnsolved(t *testing.T) {
	const raw = "ab%zzcdefghij"
	const withN = "https://r1.googlevideo.com/videoplayback?itag=18&n=" + raw + "&c=TVHTML5"
	routed := &fakeRoutedSolver{NFn: func(string) (string, error) {
		t.Error("the solver is asked, although there is no challenge")
		return nAnswer, nil
	}}
	for _, entry := range []struct {
		name string
		call func() (string, error)
	}{
		{"ResolveFormatURL", func() (string, error) {
			return ResolveFormatURL(context.Background(), routed, nTestPlayerURL, ResolveFormatRequest{URL: withN})
		}},
		{"RoutedDecryptNInURL", func() (string, error) {
			return RoutedDecryptNInURL(context.Background(), routed, nTestPlayerURL, withN)
		}},
	} {
		got, err := entry.call()
		if !errors.Is(err, ErrNUnsolved) || got != "" {
			t.Errorf("%s = %q, %v; want \"\" and ErrNUnsolved", entry.name, got, err)
			continue
		}
		if strings.Contains(err.Error(), raw) {
			t.Errorf("%s error quotes the n: %v", entry.name, err)
		}
	}
}
