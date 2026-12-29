package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vampiricwulf/Moombox/internal/bgutils"
	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/potoken"
)

// What the parts of the helper need of each other, and the rest of the program of them.
var (
	_ cipher.PlayerRunner = (*jshost.Host)(nil)
	_ potoken.ScriptHost  = (*jshost.Host)(nil)
	_ bgutils.TokenMaker  = (*potoken.Maker)(nil)
	_ cipher.Solver       = (*cipher.WorkerSolver)(nil)
)

// aboveDebug notes the lines that an operator would see.
type aboveDebug struct {
	mu    sync.Mutex
	lines []string
}

func (l *aboveDebug) Debug(string, ...any)       {}
func (l *aboveDebug) Info(msg string, _ ...any)  { l.add("INFO " + msg) }
func (l *aboveDebug) Warn(msg string, _ ...any)  { l.add("WARN " + msg) }
func (l *aboveDebug) Error(msg string, _ ...any) { l.add("ERROR " + msg) }

func (l *aboveDebug) add(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, line)
}

func (l *aboveDebug) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.lines)
}

// The helper as the program builds it, with real workers: they are this test program
// (TestMain). YouTube cannot be reached, so the player's script comes from the folder of the
// raw ones, where it is put as if it had been fetched before.
func TestTheYouTubeHelper(t *testing.T) {
	const (
		playerID  = "abcdef12"
		playerURL = "https://www.youtube.com/s/player/abcdef12/player_ias.vflset/en_US/base.js"
	)
	script, err := os.ReadFile(filepath.Join("..", "..", "internal", "jsworker", "testdata", "synth_player.js"))
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "players")
	log := &aboveDebug{}
	var helper *youtubeHelper
	start := func() {
		t.Helper()
		asked := youTubeAsked.Load()
		if helper, err = newYouTubeHelper(dir, log); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(helper.host.Close)
		if asked = youTubeAsked.Load() - asked; helper.host.Running() || asked != 0 {
			t.Errorf("building the helper has started a worker: %v, and made %d requests, want none", helper.host.Running(), asked)
		}
		if !helper.solver.ChallengesSolvable(playerURL) {
			t.Error("a worker that is not needed yet counts as one that cannot be had")
		}
	}
	start()

	raw := filepath.Join(dir, "player_cache", cipher.CacheKey(playerURL))
	youTubeSent := func(js string) {
		t.Helper()
		if err := os.WriteFile(raw+".js", []byte(js), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(raw + ".meta.json"); err != nil { // the record is about the one before
			t.Fatal(err)
		}
	}
	wantN := func(when, want string, asksYouTube bool) {
		t.Helper()
		before := youTubeAsked.Load()
		if got, err := helper.solver.N(t.Context(), playerID, "abcdefgh"); err != nil || got != want {
			t.Errorf("%s: n = %q, %v, want %q", when, got, err, want)
		}
		if asked := youTubeAsked.Load() > before; asked != asksYouTube {
			t.Errorf("%s: YouTube was asked: %v, want %v", when, asked, asksYouTube)
		}
	}
	youTubeSent(string(script))
	wantN("a new player", "hgfedcba_n", true)
	wantN("once more", "hgfedcba_n", false)
	if !helper.host.Running() {
		t.Error("something was solved without a worker")
	}
	helper.host.Close()
	if helper.host.Running() {
		t.Error("the worker is still there after Close")
	}

	// Moombox starts again two hours later. What YouTube has said within the last minute would
	// count for a refused link, too.
	compiled, ok := helper.store.Get(playerID, cipher.VariantMain)
	if !ok {
		t.Fatal("the compiled player is not in the folder")
	}
	compiled.Checked = compiled.Checked.Add(-2 * time.Hour)
	helper.store.Put(playerID, cipher.VariantMain, compiled)
	start()
	wantN("a player that is there", "hgfedcba_n", false)
	helper.players.LinkRefused(playerURL)
	wantN("after a refused link", "hgfedcba_n", true)

	// The timestamp of a player request comes from the same scripts. If such a request finds a
	// new one, the solver must not go on with the old.
	youTubeSent(strings.ReplaceAll(string(script), "_n", "_m"))
	if _, err := helper.players.PlayerBody(t.Context(), playerID, cipher.VariantMain); err != nil {
		t.Fatal(err)
	}
	wantN("with a new script", "hgfedcba_m", true)

	if lines := log.all(); len(lines) != 0 {
		t.Errorf("an operator reads %q, want nothing: all of this is ordinary", lines)
	}
}

// The maker makes its requests through Moombox's proxy, and has its pages in the workers of
// the same host.
func TestTheHelpersTokenMaker(t *testing.T) {
	if raceEnabled {
		t.Skip("a page takes many seconds to open under the race detector")
	}
	helper, err := newYouTubeHelper(t.TempDir(), &aboveDebug{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(helper.host.Close)
	before := youTubeAsked.Load()
	if _, err := helper.maker.Mint(t.Context(), "test", false); err == nil || !strings.Contains(err.Error(), "YouTube's homepage could not be read") {
		t.Errorf("without YouTube a mint gives %v, want the reason", err)
	}
	if youTubeAsked.Load() == before {
		t.Error("the homepage was not asked for through the proxy")
	}
	if !helper.host.Running() {
		t.Error("the page for BotGuard was not opened by the host")
	}
}

// Old players go at the start and once a day: the raw ones after a day, the compiled ones
// after a week.
func TestTheHelperSweepsItsPlayers(t *testing.T) {
	dir := t.TempDir()
	helper, err := newYouTubeHelper(dir, &aboveDebug{})
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		put := func(name string, age time.Duration) (path string) {
			path = filepath.Join(dir, name)
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, start.Add(-age), start.Add(-age)); err != nil {
				t.Fatal(err)
			}
			return path
		}
		const day = 24 * time.Hour
		oldRaw, raw := put("player_cache/old.js", 25*time.Hour), put("player_cache/new.js", time.Hour)
		oldCompiled, compiled := put("old.qjs", 8*day), put("new.qjs", 6*day+time.Hour)
		want := func(when string, paths ...string) {
			t.Helper()
			synctest.Wait()
			var there []string
			for _, path := range []string{oldRaw, raw, oldCompiled, compiled} {
				if _, err := os.Stat(path); err == nil {
					there = append(there, path)
				}
			}
			if !slices.Equal(there, paths) {
				t.Errorf("%s: %q are there, want %q", when, there, paths)
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			helper.sweep(ctx)
		}()
		want("at the start", raw, compiled)
		time.Sleep(23 * time.Hour)
		want("23 hours later", raw, compiled)
		time.Sleep(time.Hour)
		want("a day later")
		cancel()
		<-done
	})
}
