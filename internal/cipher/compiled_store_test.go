package cipher

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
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
		wantNone(t, c, id, VariantMain)
		if fileExists(dir) {
			t.Error("the folder is there before anything was put into it")
		}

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

	t.Run("without the script", func(t *testing.T) {
		dir := t.TempDir()
		c := NewCompiledStore(dir, testLogger{})
		p := aPlayer("code")
		p.Body.JS = "var three = 'megabytes';"
		c.Put(id, VariantMain, p)
		if bytes.Contains(mustRead(t, onlyFile(t, dir)), []byte("megabytes")) {
			t.Error("the file holds the script")
		}
		wantPlayer(t, c, id, VariantMain, aPlayer("code"))
		if p.Body.JS == "" {
			t.Error("Put took the script from its caller's player")
		}
	})

	t.Run("a new one takes the place of the old", func(t *testing.T) {
		dir := t.TempDir()
		c := NewCompiledStore(dir, testLogger{})
		c.Put(id, VariantMain, aPlayer("old"))
		path := onlyFile(t, dir)
		old := mustRead(t, path)
		// A second name for the old file shows whether anybody writes into it. A Put that
		// did would leave half a player behind when it is killed.
		second := filepath.Join(t.TempDir(), "second")
		if err := os.Link(path, second); err != nil {
			t.Fatal(err)
		}
		c.Put(id, VariantMain, aPlayer("new"))
		wantPlayer(t, c, id, VariantMain, aPlayer("new"))
		if !bytes.Equal(mustRead(t, second), old) {
			t.Error("the new player was written into the old one's file")
		}
		onlyFile(t, dir)
	})

	// What the worker loads it believes. So a file that is not exactly what Put wrote is
	// not there, wherever the difference is.
	t.Run("damaged", func(t *testing.T) {
		dir := t.TempDir()
		c := NewCompiledStore(dir, testLogger{})
		c.Put(id, VariantMain, aPlayer("\x05\ncompiled code\n\x00"))
		path := onlyFile(t, dir)
		whole := mustRead(t, path)
		check := func(what string, text []byte) {
			t.Helper()
			mustWrite(t, path, text)
			if got, ok := c.Get(id, VariantMain); ok {
				t.Errorf("%s: it came back as %+v", what, got)
			}
			if fileExists(path) {
				t.Errorf("%s: the file is still there", what)
			}
		}
		header := bytes.IndexByte(whole, '\n') + 1
		code := header + bytes.IndexByte(whole[header:], '\n') + 1
		places := []int{bytes.IndexAny(whole, "abcdef"), header - 1, header, code - 1, code, len(whole) - 1}
		for i := 0; i < len(whole); i += 10 {
			places = append(places, i)
		}
		for _, i := range places {
			text := bytes.Clone(whole)
			text[i] ^= 0x20 // makes a letter of the digest large, which is no other number
			check("one byte flipped after "+string(whole[:i]), text)
			check("cut after "+string(whole[:i]), whole[:i])
		}
		check("one byte more", append(bytes.Clone(whole), 0))
		mustWrite(t, path, whole)
		wantPlayer(t, c, id, VariantMain, aPlayer("\x05\ncompiled code\n\x00"))
	})
}

func TestTwoVersionsShareTheFolder(t *testing.T) {
	const id = "abcdef12"
	mine := madeWith{Format: 1, Engine: "engine 1", Port: "port 1", Ejs: "ejs 1"}
	for _, c := range []struct {
		name   string
		theirs madeWith
	}{
		{"format", madeWith{2, "engine 1", "port 1", "ejs 1"}},
		{"engine", madeWith{1, "engine 2", "port 1", "ejs 1"}},
		{"port", madeWith{1, "engine 1", "port 2", "ejs 1"}},
		{"ejs", madeWith{1, "engine 1", "port 1", "ejs 2"}},
		{"where one ends and the next begins", madeWith{1, "engine 1p", "ort 1", "ejs 1"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			a, b := newCompiledStore(dir, mine, testLogger{}), newCompiledStore(dir, c.theirs, testLogger{})
			a.Put(id, VariantMain, aPlayer("mine"))
			wantNone(t, b, id, VariantMain)
			b.Put(id, VariantMain, aPlayer("theirs"))
			wantPlayer(t, a, id, VariantMain, aPlayer("mine"))
			wantPlayer(t, b, id, VariantMain, aPlayer("theirs"))
			b.Remove(id, VariantMain)
			wantPlayer(t, a, id, VariantMain, aPlayer("mine"))

			// The name of a file has only a part of the hash. What is in it has to be right
			// as well.
			if err := os.Rename(a.path(id, VariantMain), b.path(id, VariantMain)); err != nil {
				t.Fatal(err)
			}
			wantNone(t, b, id, VariantMain)
		})
	}
}

func TestSweep(t *testing.T) {
	const day = 24 * time.Hour
	dir := t.TempDir()
	now := time.Now().Add(-90 * day) // only the time that Sweep is given counts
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
	put(c, "yesterday", day, true)
	put(other, "yesterday", day, true)
	put(c, "usedagain", 30*day, true)
	wantPlayer(t, c, "usedagain", VariantMain, aPlayer("usedagain"))

	for name, stays := range map[string]bool{
		// What a Put that was killed leaves behind.
		"abcdef12-main-01234567.qjs.123456789.tmp": false,
		// What is not the store's.
		"README.txt":      true,
		"player.qjs.bak":  true,
		"player.js.1.tmp": true,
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
	folder := filepath.Join(dir, "folder.qjs")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	age(folder, 30*day)
	want[folder] = true

	c.Sweep(now)
	for path, stays := range want {
		if fileExists(path) != stays {
			t.Errorf("%s: it is still there: %t, want %t", filepath.Base(path), !stays, stays)
		}
	}
}

// A solver that has found a player to be bad relies on Remove: the next start would begin
// with that player again.
func TestRemove(t *testing.T) {
	const id = "abcdef12"
	var log storeLog
	dir := t.TempDir()
	c := NewCompiledStore(dir, &log)
	wantLines := func(what string, want int32) {
		t.Helper()
		if debug, above := log.debug.Swap(0), log.above.Load(); debug != want || above != 0 {
			t.Errorf("%s: %d lines at Debug and %d above it, want %d and 0", what, debug, above, want)
		}
	}

	c.Remove(id, VariantMain)
	c.Remove("no/file name", VariantMain)
	wantLines("nothing there", 0)

	// Windows does not delete a file that somebody has open.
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
	wantLines("somebody was reading", 0)

	block(t, c.path(id, VariantMain))
	c.Remove(id, VariantMain)
	wantLines("it cannot be deleted", 1)
}

// storeLog counts the lines that a store writes.
type storeLog struct{ debug, above atomic.Int32 }

func (l *storeLog) Debug(string, ...any) { l.debug.Add(1) }
func (l *storeLog) Info(string, ...any)  { l.above.Add(1) }
func (l *storeLog) Warn(string, ...any)  { l.above.Add(1) }
func (l *storeLog) Error(string, ...any) { l.above.Add(1) }

// Without a folder everything works, and nothing is kept on disk. That is no fault: a
// container can be read-only.
func TestNoFolder(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	mustWrite(t, file, nil)
	folders := map[string]string{
		"none":                    "",
		"one that cannot be made": filepath.Join(file, "players"),
	}
	if runtime.GOOS != "windows" && os.Getuid() != 0 { // root may write everywhere
		closed := t.TempDir()
		if err := os.Chmod(closed, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(closed, 0o700) })
		folders["one that cannot be written"] = closed
	}
	for name, dir := range folders {
		t.Run(name, func(t *testing.T) {
			var log storeLog
			c := NewCompiledStore(dir, &log)
			var wg sync.WaitGroup
			for range 8 {
				wg.Go(func() {
					defer func() {
						if r := recover(); r != nil {
							t.Errorf("Put panicked: %v", r)
						}
					}()
					c.Put("abcdef12", VariantMain, aPlayer("code"))
				})
			}
			wg.Wait()
			wantNone(t, c, "abcdef12", VariantMain)
			c.Remove("abcdef12", VariantMain)
			c.Sweep(time.Now())
			if debug, above := log.debug.Load(), log.above.Load(); debug != 1 || above != 0 {
				t.Errorf("%d lines at Debug and %d above it, want 1 and 0", debug, above)
			}
		})
	}
}

// The ID comes from an address on YouTube's pages and becomes the name of a file.
func TestAPlayerIDThatIsNoFileName(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "cache", "players")
	if err := os.MkdirAll(filepath.Join(dir, "a"), 0o700); err != nil { // for a/b
		t.Fatal(err)
	}
	c := NewCompiledStore(dir, testLogger{})
	for _, id := range []string{
		"", "../abcdef12", "..", "a/b", `a\b`, "a:b", "a.b", "a b", "a\nb", "a\x00b", "a*", "ä", "abcdef12\n",
		strings.Repeat("a", 65),
	} {
		c.Put(id, VariantMain, aPlayer("code"))
		if got := filesIn(t, root); len(got) != 0 {
			t.Fatalf("%q is kept as %q, want no file", id, got)
		}
		wantNone(t, c, id, VariantMain)
		c.Remove(id, VariantMain)
	}
	for _, id := range []string{"abcdef12", "abcdef12-tcl", "Az_09-", strings.Repeat("a", 64)} {
		c.Put(id, VariantMain, aPlayer(id))
		wantPlayer(t, c, id, VariantMain, aPlayer(id))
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

// Several goroutines use one store, and during an update two Moomboxes use one folder. A
// player can be missing for a moment then, but never be another one.
func TestManyUseTheFolderAtOnce(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	for range 2 {
		c := NewCompiledStore(dir, testLogger{})
		for _, code := range []string{strings.Repeat("a", 1<<16), strings.Repeat("b", 1<<17)} {
			wg.Go(func() {
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("panic: %v", r)
					}
				}()
				for range 10 {
					c.Put("abcdef12", VariantMain, aPlayer(code))
					got, ok := c.Get("abcdef12", VariantMain)
					if ok && strings.Trim(string(got.Code), string(got.Code[:1])) != "" {
						t.Error("the code is a mixture")
					}
					c.Sweep(time.Now())
					c.Remove("abcdef12", VariantMain)
				}
			})
		}
	}
	wg.Wait()
	c := NewCompiledStore(dir, testLogger{})
	c.Put("abcdef12", VariantMain, aPlayer("code"))
	wantPlayer(t, c, "abcdef12", VariantMain, aPlayer("code"))
	onlyFile(t, dir)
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
