package cipher

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"testing/synctest"
	"time"
)

// When YouTube confirms a player, everything that is kept of it is as good as new, or Evict
// would soon delete a part of it. YouTube does that with a 304, or by sending the same script
// with another date: its servers do not always agree on that.
func TestAConfirmedPlayerIsAsGoodAsNew(t *testing.T) {
	for name, date := range map[string]string{"by a 304": monday, "by the same script": tuesday} {
		t.Run(name, func(t *testing.T) {
			script := bodyOf(mainURL, "var player;", monday)
			yt := serveScripts(t, script)
			s := newRawPlayers(t)
			wantBody(t, s, bodyID, VariantMain, script)
			s.putSigSpec(bodyID, 3, []int{2, 0, 1})
			files := []string{s.playerCache.FilePath(mainURL), s.playerCache.FilePathMeta(mainURL), s.playerCache.FilePathSigSpec(mainURL)}
			then := time.Now().Add(time.Hour - playerCacheTTL)
			for _, path := range files {
				if err := os.Chtimes(path, then, then); err != nil {
					t.Fatal(err)
				}
			}
			script.LastModified = date
			yt.serve(script)
			wantBody(t, s, bodyID, VariantMain, script)
			for _, path := range files {
				if info, err := os.Stat(path); err != nil || time.Since(info.ModTime()) > time.Hour {
					t.Errorf("%s is as old as before (%v)", filepath.Base(path), err)
				}
			}
		})
	}
}

// Two streams that go live at the same time need the same player, and it is fetched once.
func TestAPlayerIsFetchedOnceForAll(t *testing.T) {
	script := bodyOf(mainURL, "var player;", monday)
	yt := serveScripts(t, script)
	s := newRawPlayers(t)
	synctest.Test(t, func(t *testing.T) {
		ask := func() { wantBody(t, s, bodyID, VariantMain, script) }
		first, second := underWay(t, yt, ask), underWay(t, yt, ask)
		first()
		second()
	})
	wantQuestions(t, yt, question{url: mainURL})
}

// linesAbove counts the lines above Debug.
type linesAbove struct {
	testLogger
	n int
}

func (l *linesAbove) Info(string, ...any)  { l.n++ }
func (l *linesAbove) Warn(string, ...any)  { l.n++ }
func (l *linesAbove) Error(string, ...any) { l.n++ }

// The raw players are below the folder that the cache is given. Where that is none, or one
// that nobody can use, they are in the system's temporary folder, because Moombox has to
// start all the same.
func TestWhereTheRawPlayersAre(t *testing.T) {
	temp := t.TempDir()
	for _, name := range []string{"TMP", "TEMP", "TMPDIR"} { // see os.TempDir
		t.Setenv(name, temp)
	}
	const playerURL = "https://www.youtube.com/s/player/abcdef12/player_ias.vflset/en_US/base.js"
	noFolder := filepath.Join(t.TempDir(), "file")
	mustWrite(t, noFolder, nil)
	given := filepath.Join(t.TempDir(), "Moombox", "players")
	type folder struct {
		name, dir, want string
		above           int // lines above Debug
	}
	folders := []folder{
		{"a folder", given, given, 0},
		{"no folder", "", filepath.Join(temp, "yt-cipher"), 0},
		{"one that cannot be made", filepath.Join(noFolder, "players"), filepath.Join(temp, "yt-cipher"), 1},
	}
	if runtime.GOOS != "windows" && os.Getuid() != 0 { // root may write everywhere
		closed := t.TempDir()
		if err := os.Mkdir(filepath.Join(closed, "player_cache"), 0o500); err != nil {
			t.Fatal(err)
		}
		folders = append(folders, folder{"one that is there and cannot be written", closed, filepath.Join(temp, "yt-cipher"), 1})
	}
	for _, c := range folders {
		t.Run(c.name, func(t *testing.T) {
			log := &linesAbove{}
			pc, err := NewPlayerCache(c.dir, log)
			if err != nil {
				t.Fatal(err)
			}
			if log.n != c.above {
				t.Errorf("%d lines above Debug, want %d", log.n, c.above)
			}
			if want := c.want != c.dir; pc.inTemp != want {
				t.Errorf("it says that the temporary folder is in use: %v, want %v", pc.inTemp, want)
			}
			if there, err := os.ReadDir(filepath.Join(c.want, "player_cache")); err != nil || len(there) != 0 {
				t.Errorf("%v, %v is in the folder at first, want nothing", there, err)
			}
			for _, when := range []string{"at first", "after somebody has deleted the folder"} {
				if err := pc.Put(playerURL, "var player;"); err != nil {
					t.Errorf("%s: %v", when, err)
				}
				if got := filepath.Dir(pc.FilePath(playerURL)); got != filepath.Join(c.want, "player_cache") || !fileExists(pc.FilePath(playerURL)) {
					t.Errorf("%s: the player is in %s: %v, want it in %s", when, got, fileExists(pc.FilePath(playerURL)), c.want)
				}
				if err := os.RemoveAll(c.want); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
