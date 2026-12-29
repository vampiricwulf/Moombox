package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/vampiricwulf/Moombox/internal/bgutils"
	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/youtube"
)

// challengeSolver is a routed cipher solver whose signature answer is sigErr
// (or "SIGNED") and whose n answer is n(challenge), counting every question.
type challengeSolver struct {
	sigErr error
	n      func(challenge string) string
	asked  atomic.Int32
}

func (s *challengeSolver) Sig(context.Context, string, string) (string, error) {
	s.asked.Add(1)
	if s.sigErr != nil {
		return "", s.sigErr
	}
	return "SIGNED", nil
}

func (s *challengeSolver) N(_ context.Context, _, c string) (string, error) {
	s.asked.Add(1)
	if s.n == nil {
		return nSolved, nil
	}
	return s.n(c), nil
}

func (s *challengeSolver) Batch(context.Context, string, []string, []string) (map[string]string, map[string]string, error) {
	return nil, nil, errors.New("challengeSolver: Batch not used")
}

// tvChallengeInfo is a VOD pool as the public cascade leaves it when TV was
// adequate: tv_public's 302 video and 251 audio, the only copies, each
// needing the player JS — an n in its URL, and with signed a signatureCipher
// signature too — and no cookieless copy at all (the cascade asked no
// cookieless client).
func tvChallengeInfo(signed bool) *youtube.VideoInfo {
	info := vodPotInfo("tv_public", "tv_public")
	for i := range info.Formats {
		f := &info.Formats[i]
		f.URL += "&n=" + nChal
		if signed {
			f.EncryptedSig = "ENCRYPTEDSIG"
		}
		*f = withLevel(*f, youtube.AuthLevelTVPublic)
	}
	return info
}

// visionosCopies are the cookieless chain's copies of info's formats: same
// streams, URLs with no n and no signature.
func visionosCopies(info *youtube.VideoInfo) []youtube.Format {
	out := make([]youtube.Format, 0, len(info.Formats))
	for _, f := range info.Formats {
		c := cookielessCopy(f)
		c.URL, c.EncryptedSig = strings.TrimSuffix(c.URL, "&n="+nChal), ""
		out = append(out, c)
	}
	return out
}

// TestDownloadVodFallsBackToChallengeFreeFormats is audit G10's VOD half.
// When the chosen format's URL fails to resolve for a reason every format
// needing the player JS shares — the sidecar down (cipher.ErrSidecarUnavailable),
// a player ejs cannot solve (cipher.ErrPlayerJSStale) or nothing could fetch
// (cipher.ErrPlayerJSFetch), an n no solver answered (cipher.ErrNUnsolved),
// no player URL — the job used to re-select
// once with that one itag excluded, fail again on the next tv format, and end
// in Error ("video URL resolve failed for primary and alternate"), where
// yt-dlp downloads visionos's copy: it skips each format whose challenge
// fails before recording the stream (_video.py:3509-3511, 3557-3580,
// 3587-3589). Now every challenge-bearing format is dropped, the cookieless
// chain is asked once, its copies are merged (MergeFormatPool) and the
// selection runs again: each systemic row downloads visionos's 302 and 251,
// from their own URLs, the solver asked about the first failure only.
//
// A resolve failure that is not systemic (a sidecar that is up failing one
// request) keeps the single-itag re-selection and asks no cookieless client.
// A failed re-extract with nothing left is a clear error carrying the cause.
// One re-extract serves both degrades: a missing_pot degrade after the
// challenge-free one reuses its answer.
//
// Mutants: resolveVodURLs' systemic early return dropped (each systemic row
// asks the solver twice, re-selecting); DownloadVod's errChallengesUnsolvable
// branch dropped (each systemic row fails); the cookieless re-extract skipped
// (each systemic row fails: nothing is left); withoutChallengeFormats keeping
// challenge-bearing copies (the tv formats win again and fail); the missing
// player URL dropped from systemicResolveFailure (that row fails "primary and
// alternate"); the missing_pot block calling fetchCookielessFormats itself
// (the shared row re-extracts twice); the missing_pot merge taking the
// re-extract's challenge-bearing copies after a challenge-free degrade (the
// shared row selects android_vr's audio and fails to resolve it); the drop
// line demoted from Warn (each systemic row).
func TestDownloadVodFallsBackToChallengeFreeFormats(t *testing.T) {
	for _, tc := range []struct {
		name      string
		signed    bool
		noPlayer  bool
		solver    *challengeSolver
		wantAsked int32
		cause     error
	}{
		{"sidecar down", true, false, &challengeSolver{sigErr: fmt.Errorf("%w: the sidecar is not running", cipher.ErrSidecarUnavailable)}, 1, cipher.ErrSidecarUnavailable},
		{"player JS stale", true, false, &challengeSolver{sigErr: fmt.Errorf("%w: ejs solve sig: no solutions", cipher.ErrPlayerJSStale)}, 1, cipher.ErrPlayerJSStale},
		{"player JS unfetchable", true, false, &challengeSolver{sigErr: fmt.Errorf("player JS for cafef00d: %w: status 503", cipher.ErrPlayerJSFetch)}, 1, cipher.ErrPlayerJSFetch},
		{"n unsolved", false, false, &challengeSolver{n: sentinelOf}, 1, cipher.ErrNUnsolved},
		{"no player URL", true, true, &challengeSolver{}, 0, errChallengesUnsolvable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := tvChallengeInfo(tc.signed)
			if tc.noPlayer {
				info.PlayerURL = ""
			}
			calls := fakeCookieless(t, visionosCopies(info), nil)
			built := recordDownloaders(t)
			job, logs := reextractJob(t)
			rec := &warnRecorder{captureLogger: logs}
			job.Logger = rec
			res, err := DownloadVod(context.Background(), job, info, tc.solver, nil, nil)
			if err != nil {
				t.Fatalf("DownloadVod = %v, want the visionos copies", err)
			}
			if n := calls.Load(); n != 1 {
				t.Errorf("cookieless re-extract ran %d times, want 1", n)
			}
			if n := tc.solver.asked.Load(); n != tc.wantAsked {
				t.Errorf("solver asked %d times, want %d: one failure, then formats that need nothing solved", n, tc.wantAsked)
			}
			if v := res.VideoFormat; v == nil || v.Itag != 302 || v.Source != "visionos" {
				t.Errorf("video format = %+v, want visionos 302", v)
			}
			if a := res.AudioFormat; a == nil || a.Itag != 251 || a.Source != "visionos" {
				t.Errorf("audio format = %+v, want visionos 251", a)
			}
			if len(*built) != 2 || (*built)[0].BaseURL != "http://127.0.0.1:1/visionos/videoplayback?itag=302" ||
				(*built)[1].BaseURL != "http://127.0.0.1:1/visionos/videoplayback?itag=251" {
				t.Errorf("downloaders built on %+v, want the visionos URLs as sent", *built)
			}
			drop := logLine(logs, "[Cipher] VOD: the player's JS challenges cannot be solved")
			if drop == nil || drop["dropped"] != 2 {
				t.Errorf("drop line = %v, want dropped=2", drop)
			}
			if cause, _ := drop["err"].(error); !errors.Is(cause, tc.cause) {
				t.Errorf("drop line's err = %v, want one matching %v", drop["err"], tc.cause)
			}
			if !rec.warned("[Cipher] VOD: the player's JS challenges cannot be solved") {
				t.Error("the drop line is not a Warn")
			}
			if logLine(logs, "[Cipher] VOD: serving formats that need no player JS") == nil {
				t.Errorf("no serving line: %v", logs.lines())
			}
		})
	}

	t.Run("a failure that is not systemic re-selects as before", func(t *testing.T) {
		info := tvChallengeInfo(true)
		calls := fakeCookieless(t, visionosCopies(info), nil)
		job, _ := reextractJob(t)
		solver := &challengeSolver{sigErr: errors.New("context deadline exceeded")}
		_, err := DownloadVod(context.Background(), job, info, solver, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "primary and alternate") || errors.Is(err, errChallengesUnsolvable) {
			t.Errorf("DownloadVod = %v, want the re-selection's own failure, unmarked", err)
		}
		if n := calls.Load(); n != 0 {
			t.Errorf("cookieless re-extract ran %d times, want 0", n)
		}
	})

	t.Run("a failed re-extract with nothing left is a clear error", func(t *testing.T) {
		calls := fakeCookieless(t, nil, errors.New("visionos 403"))
		job, logs := reextractJob(t)
		solver := &challengeSolver{sigErr: fmt.Errorf("%w: the sidecar is not running", cipher.ErrSidecarUnavailable)}
		_, err := DownloadVod(context.Background(), job, tvChallengeInfo(true), solver, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "without solving the player JS") || !errors.Is(err, cipher.ErrSidecarUnavailable) {
			t.Errorf("DownloadVod = %v, want the no-format error carrying the cause", err)
		}
		if n := calls.Load(); n != 1 {
			t.Errorf("cookieless re-extract ran %d times, want 1", n)
		}
		if logLine(logs, "[Cipher] VOD: cookieless re-extract failed") == nil {
			t.Errorf("no re-extract failure line: %v", logs.lines())
		}
	})

	t.Run("one re-extract serves the missing_pot degrade too", func(t *testing.T) {
		fakeVodMint(t, "", errors.New("sidecar down"))
		info := tvChallengeInfo(false)
		// web_creator's copies need nothing solved but a GVS token none can
		// be minted: the tv video's TokenAlternate and the audio survive the
		// challenge drop, then leave with missing_pot — the video for the
		// visionos shadow the re-dedup gives it, the audio lost, which fails
		// the attempt clearly rather than archive the video alone (wave FC:
		// a real mint failure that loses a stream is errMissingPot).
		wc := func(f youtube.Format) youtube.Format {
			f = withLevel(f, youtube.AuthLevelWebCreator)
			f.Source, f.URL = "web_creator", strings.TrimSuffix(f.URL, "&n="+nChal)
			return f
		}
		alt := wc(info.Formats[0])
		info.Formats[0].TokenAlternate = &alt
		// The cookieless answer also holds an android_vr audio whose URL
		// carries an n: neither degrade may take it.
		vrAudio := withLevel(info.Formats[1], youtube.AuthLevelAndroidVR)
		vrAudio.Source, vrAudio.URL = "android_vr", "http://127.0.0.1:1/vr/videoplayback?itag=251&n="+nChal
		info.Formats[1] = wc(info.Formats[1])
		calls := fakeCookieless(t, append(visionosCopies(info)[:1], vrAudio), nil)
		job, logs := reextractJob(t)
		_, err := DownloadVod(context.Background(), job, info, &challengeSolver{n: sentinelOf}, &bgutils.PotProvider{}, nil)
		if !errors.Is(err, errMissingPot) || !strings.Contains(err.Error(), "the audio stream has no copy usable without a GVS PO token") {
			t.Fatalf("DownloadVod = %v, want the missing_pot failure naming the lost audio", err)
		}
		if n := calls.Load(); n != 1 {
			t.Errorf("cookieless re-extract ran %d times, want 1 across both degrades", n)
		}
		if logLine(logs, "[POT] missing_pot: cookieless re-extract merged") == nil {
			t.Errorf("the missing_pot degrade did not merge the shared re-extract: %v", logs.lines())
		}
		if logLine(logs, "[FormatSelector] best video: itag=302") == nil {
			t.Errorf("the degraded selection did not take visionos 302, the web_creator copy's shadow: %v", logs.lines())
		}
	})
}

// TestSystemicResolveFailure pins which resolve failures are systemic: the
// cipher's four sentinels and a missing player URL, for a format that needs
// the player JS, and nothing for one that does not — its URL needs nothing
// any of them is about.
//
// Mutants: any sentinel dropped (its row); the NeedsPlayerJS gate dropped
// (the direct-URL rows); the empty-player arm dropped (its row).
func TestSystemicResolveFailure(t *testing.T) {
	challenged := &youtube.Format{Itag: 1, URL: "https://x/videoplayback?n=" + nChal}
	direct := &youtube.Format{Itag: 2, URL: "https://x/videoplayback?itag=2"}
	plain := errors.New("context deadline exceeded")
	for _, tc := range []struct {
		name   string
		err    error
		f      *youtube.Format
		player string
		want   bool
	}{
		{"sidecar unavailable", fmt.Errorf("x: %w", cipher.ErrSidecarUnavailable), challenged, nPlayer, true},
		{"player JS stale", fmt.Errorf("x: %w", cipher.ErrPlayerJSStale), challenged, nPlayer, true},
		{"player JS unfetchable", fmt.Errorf("player JS for cafef00d: %w: status 503", cipher.ErrPlayerJSFetch), challenged, nPlayer, true},
		{"n unsolved", fmt.Errorf("x: %w", cipher.ErrNUnsolved), challenged, nPlayer, true},
		{"no player URL", plain, challenged, "", true},
		{"a request's own failure", plain, challenged, nPlayer, false},
		{"a direct URL, sentinel", fmt.Errorf("x: %w", cipher.ErrNUnsolved), direct, nPlayer, false},
		{"a direct URL, no player", plain, direct, "", false},
		{"no error", nil, challenged, "", false},
	} {
		if got := systemicResolveFailure(tc.err, tc.f, tc.player); got != tc.want {
			t.Errorf("%s: systemicResolveFailure = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestNoSolverWiredIsTheSidecarUnavailable: a signatureCipher format resolved
// with no solver wired at all fails with cipher.ErrSidecarUnavailable wrapped,
// so it is the systemic failure it is and the setup falls back to the formats
// that need no player JS. It used to be an untyped "requires sig but no solver
// wired", which the fallback could not tell from one URL's own failure.
//
// Mutants: either wrap reverted to the untyped error (its row).
func TestNoSolverWiredIsTheSidecarUnavailable(t *testing.T) {
	signed := youtube.Format{Itag: 299, URL: "https://x/videoplayback?itag=299", EncryptedSig: "ENCSIG", SigKey: "sig"}
	logs := &captureLogger{}
	for _, tc := range []struct {
		name    string
		resolve func() (string, error)
	}{
		{"resolveFormatURL", func() (string, error) {
			return resolveFormatURL(context.Background(), &signed, nil, nPlayer, logs)
		}},
		{"resolveFormatURLByItag", func() (string, error) {
			return resolveFormatURLByItag(context.Background(), []youtube.Format{signed}, 299, nil, nPlayer, logs)
		}},
	} {
		_, err := tc.resolve()
		if !errors.Is(err, cipher.ErrSidecarUnavailable) {
			t.Errorf("%s = %v, want cipher.ErrSidecarUnavailable wrapped", tc.name, err)
		}
		if !systemicResolveFailure(err, &signed, nPlayer) {
			t.Errorf("%s: %v is not a systemic resolve failure", tc.name, err)
		}
	}
}

// errSolver is a cipher.Solver that fails everything it is asked with err(ctx).
type errSolver func(ctx context.Context) error

func (e errSolver) Sig(ctx context.Context, _, _ string) (string, error) { return "", e(ctx) }
func (e errSolver) N(ctx context.Context, _, _ string) (string, error)   { return "", e(ctx) }
func (e errSolver) Batch(ctx context.Context, _ string, _, _ []string) (map[string]string, map[string]string, error) {
	return nil, nil, e(ctx)
}

// TestAWaitingWorkerChangesNoPath: a solve that ends because its caller's own
// context has ended is not a failure that every format of the player shares
// (systemicResolveFailure), whatever the solver says at that point. It has shown
// nothing about the player, and a live capture leaves its path on such a
// failure, so neither do the predicates that decide about a path take it for one
// (setupFailedOnChallenges, liveSwitchWanted). That goes for a signature, for an
// n in the query, and for one in the path, as manifests carry it.
//
// For a caller that still has time each of the cipher package's sentinels is
// systemic, and so is an n that merely got no answer (cipher.ErrNUnsolved). A
// signature that one request failed for a reason of its own is not.
//
// Mutants: cipher handing on ErrNUnsolved, or the solver's error, when the
// caller's context has ended (the rows of a caller out of time); a sentinel
// dropped from systemicResolveFailure (its rows of a caller with time).
func TestAWaitingWorkerChangesNoPath(t *testing.T) {
	format := func(ctx context.Context, f *youtube.Format, s cipher.Solver) error {
		_, err := resolveFormatURL(ctx, f, s, nPlayer, nil)
		return err
	}
	manifest := func(ctx context.Context, f *youtube.Format, s cipher.Solver) error {
		_, err := cipher.RoutedDecryptNInURL(ctx, s, nPlayer, f.URL)
		return err
	}
	ofItsOwn := errors.New("a failure of its own")
	for _, tc := range []struct {
		name  string
		f     youtube.Format
		isN   bool
		solve func(context.Context, *youtube.Format, cipher.Solver) error
	}{
		{"a signature", youtube.Format{Itag: 299, URL: "https://x/videoplayback?itag=299", EncryptedSig: "ENCSIG", SigKey: "sig"}, false, format},
		{"a query n", youtube.Format{Itag: 299, URL: "https://x/videoplayback?itag=299&n=" + nChal}, true, format},
		{"a path n", youtube.Format{Itag: 299, URL: "https://x/videoplayback/itag/299/n/" + nChal + "/sq/1"}, true, manifest},
	} {
		info := &youtube.VideoInfo{StreamStatus: youtube.StreamLive, Formats: []youtube.Format{tc.f}}
		for _, said := range []error{cipher.ErrSidecarUnavailable, cipher.ErrPlayerJSStale, cipher.ErrPlayerJSFetch, ofItsOwn} {
			failure := fmt.Errorf("player cafef00d: %w", said)
			t.Run(tc.name+"/"+said.Error(), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithTimeout(t.Context(), credentialRefreshTimeout)
					defer cancel()
					err := tc.solve(ctx, &tc.f, errSolver(func(ctx context.Context) error {
						<-ctx.Done()
						return failure
					}))
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("out of time: %v, want the context's own error", err)
					}
					if systemicResolveFailure(err, &tc.f, nPlayer) || setupFailedOnChallenges(err) || liveSwitchWanted(info, err, false) {
						t.Errorf("out of time: %v reads as a player that cannot be solved", err)
					}
				})

				err := tc.solve(t.Context(), &tc.f, errSolver(func(context.Context) error { return failure }))
				if want := tc.isN || said != ofItsOwn; systemicResolveFailure(err, &tc.f, nPlayer) != want ||
					setupFailedOnChallenges(err) != want || liveSwitchWanted(info, err, false) != want {
					t.Errorf("with time left: systemic must be %v for %v", want, err)
				}
			})
		}
	}
}

// TestASetupOutOfTimeTriesNothingElse: a setup whose own context ends while a
// URL is being solved ends there, with the context's error. No other format is
// taken in the place of the one being solved: nothing was wrong with it, and the
// one that stands in is what the whole recording is made of. A DASH setup does
// not go on to a token and a manifest for a URL that was never solved, an HLS
// one asks no other client for a master, and a manifest-free one does not fall
// back on a token bound to a guess, as it does for a stream that has no copy
// without a token. None of these errors calls the challenge unsolved.
//
// The formats that could stand in here need nothing solved, so a re-selection
// would succeed.
//
// Mutants: the check of the context dropped from resolveVodURLs, for the video
// or for the audio, or from resolveManifestlessStream (the free format is
// taken); from DownloadManifestlessDash's last resort (a token is minted, and the
// setup succeeds); from DownloadHls (its error says "unsolved"); DownloadDash
// going on after a manifest URL that did not resolve (a token is minted), or
// calling the n of a segment's or of an init's URL unsolved.
func TestASetupOutOfTimeTriesNothingElse(t *testing.T) {
	w, h, fps := 1280, 720, 30
	video := youtube.Format{Itag: 302, URL: "https://r1.googlevideo.com/videoplayback?itag=302&n=" + nChal,
		MimeType: `video/webm; codecs="vp9"`, Bitrate: 2_000_000, Width: &w, Height: &h, Fps: &fps, Source: "tv_auth"}
	freeVideo := video
	freeVideo.Itag, freeVideo.URL = 303, "https://r1.googlevideo.com/videoplayback?itag=303"
	audio := youtube.Format{Itag: 251, URL: "https://r1.googlevideo.com/videoplayback?itag=251&n=" + nChal,
		MimeType: `audio/webm; codecs="opus"`, Bitrate: 160_000, Source: "tv_auth"}
	freeAudio := audio
	freeAudio.Itag, freeAudio.URL = 140, "https://r1.googlevideo.com/videoplayback?itag=140"
	pool := []youtube.Format{video, freeVideo, audio, freeAudio}

	for _, tc := range []struct {
		name  string
		setup func(ctx context.Context, job *JobContext, solver cipher.Solver) (nothingElse bool, err error)
	}{
		{"a file's video", func(ctx context.Context, job *JobContext, solver cipher.Solver) (bool, error) {
			res := &DownloadResult{HasVideo: true, VideoFormat: &video}
			_, _, err := resolveVodURLs(ctx, job, res, pool, nil, nil, solver, nPlayer)
			return res.VideoFormat.Itag == video.Itag, err
		}},
		{"a file's audio", func(ctx context.Context, job *JobContext, solver cipher.Solver) (bool, error) {
			res := &DownloadResult{HasVideo: true, VideoFormat: &freeVideo, HasAudio: true, AudioFormat: &audio}
			_, _, err := resolveVodURLs(ctx, job, res, pool, nil, nil, solver, nPlayer)
			return res.AudioFormat.Itag == audio.Itag, err
		}},
		{"a manifest-free stream", func(ctx context.Context, job *JobContext, solver cipher.Solver) (bool, error) {
			cands, _ := partitionManifestlessFormats(pool)
			_, retry, err := resolveManifestlessStream(ctx, pool, cands, &cands[0], 0, 0, true, "", false, true, solver, nPlayer, map[int]bool{}, job.Logger)
			return retry == nil, err
		}},
		{"a manifest-free stream's copy without a token, the binding a guess", func(ctx context.Context, job *JobContext, solver cipher.Solver) (bool, error) {
			mints := fakeVodMint(t, "tok", nil)
			info := manifestlessPotInfo("web_creator", "tv_auth") // the video needs a token, and nothing solved
			info.GvsBinding, info.GvsBindingKind, info.GvsBindingGuessed = "vd-guess", youtube.BindingVisitorData, true
			info.Formats = append(info.Formats, video)
			_, err := DownloadManifestlessDash(ctx, job, info, solver, nil, &bgutils.PotProvider{}, nil)
			return mints.Load() == 0, err
		}},
		{"a DASH manifest", func(ctx context.Context, job *JobContext, solver cipher.Solver) (bool, error) {
			mints := fakeVodMint(t, "tok", nil)
			_, err := DownloadDash(ctx, job, &youtube.VideoInfo{StreamStatus: youtube.StreamLive, PlayerURL: nPlayer, DashManifestSource: "web",
				DashManifestURL: "http://127.0.0.1:1/api/manifest/dash/id/abc?n=" + nChal}, solver, nil, &bgutils.PotProvider{}, nil)
			return mints.Load() == 0, err
		}},
		{"a DASH segment", func(ctx context.Context, job *JobContext, solver cipher.Solver) (bool, error) {
			_, err := DownloadDash(ctx, job, &youtube.VideoInfo{StreamStatus: youtube.StreamLive, PlayerURL: nPlayer, DashManifestSource: "tv_auth",
				DashManifestURL: newManifestServer(t, nMPD).URL + "/api/manifest/dash/id/abc"}, solver, nil, nil, nil)
			return true, err
		}},
		{"a DASH init", func(ctx context.Context, job *JobContext, solver cipher.Solver) (bool, error) {
			mpd := strings.Replace(nMPD, "</BaseURL>", `</BaseURL><SegmentList><Initialization sourceURL="init"/></SegmentList>`, 1)
			_, err := DownloadDash(ctx, job, &youtube.VideoInfo{StreamStatus: youtube.StreamLive, PlayerURL: nPlayer, DashManifestSource: "tv_auth",
				DashManifestURL: newManifestServer(t, mpd).URL + "/api/manifest/dash/id/abc"}, solver, nil, nil, nil)
			return true, err
		}},
		{"an HLS master", func(ctx context.Context, job *JobContext, solver cipher.Solver) (bool, error) {
			orig, asked := fetchCookielessHls, false
			fetchCookielessHls = func(*youtube.Service, context.Context, string) (string, string, error) {
				asked = true
				return "", "", errors.New("no master")
			}
			defer func() { fetchCookielessHls = orig }()
			job.YT = youtube.NewService(nil, &discardLogger{})
			_, err := DownloadHls(ctx, job, &youtube.VideoInfo{StreamStatus: youtube.StreamLive, PlayerURL: nPlayer, HlsManifestSource: "web",
				HlsManifestURL: "http://127.0.0.1:1/api/manifest/hls_variant/n/" + nChal + "/file/index.m3u8"}, solver, nil, nil, nil)
			return !asked, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			asked := 0
			job, _ := vodPotJob(t)
			nothingElse, err := tc.setup(ctx, job, errSolver(func(context.Context) error {
				asked++
				cancel()
				return errors.New("still waiting")
			}))
			if !errors.Is(err, context.Canceled) || setupFailedOnChallenges(err) || errors.Is(err, errMissingPot) ||
				strings.Contains(fmt.Sprint(err), "unsolved") {
				t.Errorf("err = %v, want the context's own error, and no claim that the challenge is unsolved", err)
			}
			if !nothingElse || asked != 1 {
				t.Errorf("nothing else tried: %v, the solver asked %d times; want true after one question", nothingElse, asked)
			}
		})
	}
}
