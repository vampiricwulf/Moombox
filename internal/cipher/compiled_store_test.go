package cipher

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// aPlayer returns a compiled player with this code. A store does not care what the code
// is.
func aPlayer(code string) *CompiledPlayer {
	return &CompiledPlayer{
		By: wire.ByPort,
		Body: PlayerBody{
			URL:          "https://www.youtube.com/s/player/abcdef12/player_ias.vflset/en_US/base.js",
			LastModified: "Mon, 23 Nov 2026 05:32:19 GMT",
			SHA256:       strings.Repeat("0123456789abcdef", 4),
		},
		Checked: time.Date(2026, 12, 29, 8, 30, 0, 123456789, time.UTC),
		Code:    []byte(code),
	}
}

// wantPlayer checks that the store has exactly this player.
func wantPlayer(t *testing.T, c *CompiledStore, playerID, variant string, want *CompiledPlayer) {
	t.Helper()
	got, ok := c.Get(playerID, variant)
	if !ok {
		t.Errorf("%s, %s is not there", playerID, variant)
	} else if !reflect.DeepEqual(got, want) {
		t.Errorf("%s, %s came back as %+v, want %+v", playerID, variant, got, want)
	}
}

// wantNone checks that the store has no such player.
func wantNone(t *testing.T, c *CompiledStore, playerID, variant string) {
	t.Helper()
	if got, ok := c.Get(playerID, variant); ok || got != nil {
		t.Errorf("%s, %s came back as %+v, %v, want nothing", playerID, variant, got, ok)
	}
}

// filesIn lists what is in a folder and in the folders below it.
func filesIn(t *testing.T, dir string) []string {
	t.Helper()
	names := []string{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			name, _ := filepath.Rel(dir, path)
			names = append(names, name)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// onlyFile returns the path of the one file in a folder.
func onlyFile(t *testing.T, dir string) string {
	t.Helper()
	names := filesIn(t, dir)
	if len(names) != 1 {
		t.Fatalf("the folder holds %q, want one file", names)
	}
	return filepath.Join(dir, names[0])
}

func mustWrite(t *testing.T, path string, text []byte) {
	t.Helper()
	if err := os.WriteFile(path, text, 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return text
}

func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestTheCompiledStore(t *testing.T) {
	const id = "abcdef12"

	t.Run("what is put comes back", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "players")
		c := NewCompiledStore(dir, testLogger{})
		main, tv, tcl := aPlayer("\x05\n\x00main\n\xff"), aPlayer("tv"), aPlayer("tcl")
		tv.By, tcl.Body.LastModified = wire.ByEjs, ""
		c.Put(id, VariantMain, main)
		c.Put(id, VariantTV, tv)
		c.Put(id+tclIDSuffix, VariantMain, tcl)
		for _, c := range []*CompiledStore{c, NewCompiledStore(dir, testLogger{})} { // also after a restart
			wantPlayer(t, c, id, VariantMain, main)
			wantPlayer(t, c, id, VariantTV, tv)
			wantPlayer(t, c, id+tclIDSuffix, VariantMain, tcl)
			wantNone(t, c, id+tclIDSuffix, VariantTV)
		}

		c.Remove(id, VariantMain)
		wantNone(t, c, id, VariantMain)
		wantPlayer(t, c, id, VariantTV, tv)
		wantPlayer(t, c, id+tclIDSuffix, VariantMain, tcl)
	})

	// What the worker loads it believes. So a file that is not exactly what Put wrote is
	// not there, wherever the difference is.
	t.Run("damaged", func(t *testing.T) {
		dir := t.TempDir()
		c := NewCompiledStore(dir, testLogger{})
		c.Put(id, VariantMain, aPlayer("\x05\ncompiled code\n\x00"))
		path := onlyFile(t, dir)
		whole := mustRead(t, path)
		flipped := func(at int) []byte {
			text := bytes.Clone(whole)
			text[at] ^= 0x20
			return text
		}
		for what, text := range map[string][]byte{
			"one byte flipped in what it says about the player": flipped(bytes.Index(whole, []byte("Mon, 23 Nov"))),
			"one byte of the code flipped":                      flipped(len(whole) - 1),
			"cut":                                               whole[:len(whole)-5],
		} {
			mustWrite(t, path, text)
			if got, ok := c.Get(id, VariantMain); ok {
				t.Errorf("%s: it came back as %+v", what, got)
			}
			if fileExists(path) {
				t.Errorf("%s: the file is still there", what)
			}
		}
		mustWrite(t, path, whole)
		wantPlayer(t, c, id, VariantMain, aPlayer("\x05\ncompiled code\n\x00"))
	})
}

// The engine can crash on code that another version has compiled.
func TestTwoVersionsShareTheFolder(t *testing.T) {
	const id = "abcdef12"
	dir := t.TempDir()
	a := newCompiledStore(dir, madeWith{Format: 1, Engine: "engine 1", Port: "port 1", Ejs: "ejs 1"}, testLogger{})
	b := newCompiledStore(dir, madeWith{Format: 1, Engine: "engine 2", Port: "port 1", Ejs: "ejs 1"}, testLogger{})
	a.Put(id, VariantMain, aPlayer("mine"))
	wantNone(t, b, id, VariantMain)
	b.Put(id, VariantMain, aPlayer("theirs"))
	wantPlayer(t, a, id, VariantMain, aPlayer("mine"))
	wantPlayer(t, b, id, VariantMain, aPlayer("theirs"))
	b.Remove(id, VariantMain)
	wantPlayer(t, a, id, VariantMain, aPlayer("mine"))
}

func TestSweep(t *testing.T) {
	const day = 24 * time.Hour
	dir := t.TempDir()
	now := time.Now()
	age := func(path string, d time.Duration) {
		t.Helper()
		if err := os.Chtimes(path, now.Add(-d), now.Add(-d)); err != nil {
			t.Fatal(err)
		}
	}
	c := NewCompiledStore(dir, testLogger{})
	other := newCompiledStore(dir, madeWith{Engine: "of another version"}, testLogger{})
	want := map[string]bool{} // by path: whether it stays
	put := func(c *CompiledStore, playerID string, unused time.Duration, stays bool) {
		t.Helper()
		c.Put(playerID, VariantMain, aPlayer(playerID))
		age(c.path(playerID, VariantMain), unused)
		want[c.path(playerID, VariantMain)] = stays
	}
	put(c, "aweek", 7*day, false)
	put(other, "aweek", 7*day, false)
	put(c, "almost", 7*day-time.Minute, true)
	put(c, "usedagain", 30*day, true)
	wantPlayer(t, c, "usedagain", VariantMain, aPlayer("usedagain"))

	for name, stays := range map[string]bool{
		"abcdef12-main-01234567.qjs.123456789.tmp": false, // what a Put that was killed leaves behind
		"README.txt": true, // what is not the store's
	} {
		path := filepath.Join(dir, name)
		mustWrite(t, path, nil)
		age(path, 30*day)
		want[path] = stays
	}
	// The same of a Put that is still at it.
	running := filepath.Join(dir, "abcdef12-tv-01234567.qjs.987654321.tmp")
	mustWrite(t, running, nil)
	want[running] = true

	c.Sweep(now)
	for path, stays := range want {
		if fileExists(path) != stays {
			t.Errorf("%s: it is still there: %t, want %t", filepath.Base(path), !stays, stays)
		}
	}
}

// A solver that has found a player to be bad relies on Remove: the next start would begin
// with that player again. Windows does not delete a file that somebody has open.
func TestRemove(t *testing.T) {
	const id = "abcdef12"
	dir := t.TempDir()
	c := NewCompiledStore(dir, testLogger{})
	c.Put(id, VariantMain, aPlayer("bad"))
	reader, err := os.Open(onlyFile(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	synctest.Test(t, func(t *testing.T) {
		time.AfterFunc(100*time.Millisecond, func() { reader.Close() })
		c.Remove(id, VariantMain)
		time.Sleep(time.Second)
	})
	wantNone(t, c, id, VariantMain)
}

// The ID comes from an address on YouTube's pages and becomes the name of a file.
func TestAPlayerIDThatIsNoFileName(t *testing.T) {
	root := t.TempDir()
	c := NewCompiledStore(filepath.Join(root, "players"), testLogger{})
	for _, id := range []string{"", "../abcdef12", `..\abcdef12`, "a:b"} {
		c.Put(id, VariantMain, aPlayer("code"))
		if got := filesIn(t, root); len(got) != 0 {
			t.Fatalf("%q is kept as %q, want no file", id, got)
		}
	}
}

// The folder's permissions are what keeps others from putting code there. They are set
// when the store creates it. One that is there already is its owner's to decide on.
func TestWhoMayUseTheFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("modes mean nothing here, and a new folder has the permissions of the one above it")
	}
	mode := func(path string) os.FileMode {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info.Mode().Perm()
	}
	created := filepath.Join(t.TempDir(), "Moombox", "players")
	c := NewCompiledStore(created, testLogger{})
	c.Put("abcdef12", VariantMain, aPlayer("code"))
	if got := mode(created); got != 0o700 {
		t.Errorf("the store created its folder with mode %o, want 700", got)
	}
	if got := mode(onlyFile(t, created)); got != 0o600 {
		t.Errorf("the file has mode %o, want 600", got)
	}

	shared := t.TempDir()
	if err := os.Chmod(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	c = NewCompiledStore(shared, testLogger{})
	c.Put("abcdef12", VariantMain, aPlayer("code"))
	wantPlayer(t, c, "abcdef12", VariantMain, aPlayer("code"))
	if got := mode(shared); got != 0o755 {
		t.Errorf("a folder that was there has mode %o now, want 755 as before", got)
	}

	// The worker also runs the raw players. They are in a folder below, and both are there
	// before there is anything to put into them.
	both := filepath.Join(t.TempDir(), "Moombox", "players")
	for _, dir := range []string{both, shared} {
		if _, err := NewPlayerCache(dir, testLogger{}); err != nil {
			t.Fatal(err)
		}
		if got := mode(filepath.Join(dir, "player_cache")); got != 0o700 {
			t.Errorf("the folder of the raw players has mode %o, want 700", got)
		}
	}
	if got := mode(both); got != 0o700 {
		t.Errorf("the one above it was created with mode %o, want 700", got)
	}
	if got := mode(shared); got != 0o755 {
		t.Errorf("a folder that was there has mode %o now, want 755 as before", got)
	}
}

func TestCompiledDir(t *testing.T) {
	cache := t.TempDir()
	set := func(value string) {
		for _, name := range []string{"LocalAppData", "XDG_CACHE_HOME", "HOME"} { // see os.UserCacheDir
			t.Setenv(name, value)
		}
	}
	set(cache)
	if got, want := CompiledDir(), filepath.Join(cache, "Moombox", "players"); got != want {
		t.Errorf("the folder is %q, want %q", got, want)
	}
	set("")
	if got := CompiledDir(); got != "" {
		t.Errorf("without a cache folder it is %q, want none", got)
	}
}
