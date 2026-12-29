package main

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/vampiricwulf/Moombox/internal/cipher"
)

// leftoverLog keeps every line that is logged, with its level.
type leftoverLog struct{ lines []string }

func (l *leftoverLog) Debug(msg string, args ...any) { l.add("DEBUG", msg, args) }
func (l *leftoverLog) Info(msg string, args ...any)  { l.add("INFO", msg, args) }
func (l *leftoverLog) Warn(msg string, args ...any)  { l.add("WARN", msg, args) }
func (l *leftoverLog) Error(msg string, args ...any) { l.add("ERROR", msg, args) }
func (l *leftoverLog) add(level, msg string, args []any) {
	l.lines = append(l.lines, fmt.Sprintln(append([]any{level, msg}, args...)...))
}

// leftoverTree returns a folder in which "cache" stands for the user's cache folder and
// "temp" for the system's temporary one, with the given files in it, and folders where the
// name ends with a slash.
func leftoverTree(t *testing.T, files []string) string {
	t.Helper()
	root := t.TempDir()
	temp := filepath.Join(root, "temp")
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} { // see os.TempDir
		t.Setenv(name, temp)
	}
	if os.TempDir() != temp { // a Moombox that runs on this PC can have its players in the real one
		t.Fatalf("the temporary folder is still %s", os.TempDir())
	}
	for _, file := range files {
		path := filepath.Join(root, file)
		if strings.HasSuffix(file, "/") {
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// filesBelow lists the files below root, and the folders that are empty with a slash at the
// end.
func filesBelow(t *testing.T, root string) (found []string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		name, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		name = filepath.ToSlash(name)
		if entry.IsDir() {
			inside, err := os.ReadDir(path)
			if err != nil || len(inside) > 0 {
				return err
			}
			name += "/"
		}
		found = append(found, name)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(found)
	return found
}

// makeUndeletable sees to it that the file cannot be deleted until the test ends.
func makeUndeletable(t *testing.T, path string) {
	t.Helper()
	if runtime.GOOS == "windows" { // it lets nobody delete an open file
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { file.Close() })
		return
	}
	if os.Getuid() == 0 {
		t.Skip("root can delete everything")
	}
	folder := filepath.Dir(path)
	if err := os.Chmod(folder, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(folder, 0o755) })
}

// TestNodeLeftovers: the unpacked Node goes, and so do the players in the temporary folder.
// Nothing else does, whatever lies beside or among them.
//
// Mutants: the cache folder "Moombox" deleted as a whole; the old players deleted while
// they are in use, with their folder, or by a pattern that lets more or fewer names
// through; the stamp not deleted first, or the rest deleted although it stays; the players
// left alone after an error with Node, or the next player deleted after an error with one;
// an error not logged, logged above Debug or once for each file; a folder that is missing,
// or one that is not empty, taken for an error.
func TestNodeLeftovers(t *testing.T) {
	const (
		key = "0123456789abcdef"
		// The player cache creates this when it is built. If it cannot, it goes on using
		// the temporary folder.
		newPlace = "cache/Moombox/players/player_cache/"
	)
	node := []string{
		"cache/Moombox/sidecar/moombox-sidecar.exe",
		"cache/Moombox/sidecar/node_modules/jsdom/package.json",
		"cache/Moombox/sidecar/players/" + key + ".js",
		"cache/Moombox/sidecar/src/server.js",
		"cache/Moombox/sidecar/version.txt",
	}
	var players []string
	for _, key := range []string{key, strings.Repeat(key, 4)} {
		for _, kind := range []string{"js", "meta.json", "sigspec.json", "preprocessed.js", "prepared-ejs-c47fb1b-r1.js"} {
			for _, unfinished := range []string{"", ".tmp", ".1234567890.tmp"} {
				players = append(players, "temp/yt-cipher/player_cache/"+key+"."+kind+unfinished)
			}
		}
	}

	for name, c := range map[string]struct {
		files       []string
		undeletable []string
		left        []string // all that is there afterwards
		lines       int
	}{
		"everything is there": {
			files: slices.Concat(node, players, []string{
				"cache/Another/sidecar/version.txt",
				"cache/Moombox/moombox.lock", // on Windows the lock of the running Moombox
				"cache/Moombox/players/0a1b2c3d-main-01234567.qjs",
				newPlace + key + ".js",
				"cache/sidecar/version.txt",
				"temp/moombox-trim-1/part.ts",
				"temp/player_cache/" + key + ".js",
			}),
			left: []string{
				"cache/Another/sidecar/version.txt",
				"cache/Moombox/moombox.lock",
				"cache/Moombox/players/0a1b2c3d-main-01234567.qjs",
				newPlace + key + ".js",
				"cache/sidecar/version.txt",
				"temp/moombox-trim-1/part.ts",
				"temp/player_cache/" + key + ".js",
			},
		},
		"only Node is there":        {files: node, left: []string{"cache/Moombox/"}},
		"only the players":          {files: append(slices.Clone(players), newPlace), left: []string{newPlace, "temp/"}},
		"nothing, not even folders": {},
		"nothing is left, as at every later start": {
			files: []string{newPlace + key + ".js", "temp/moombox-trim-1/part.ts"},
			left:  []string{newPlace + key + ".js", "temp/moombox-trim-1/part.ts"},
		},
		"there is no temporary folder": {files: []string{newPlace}, left: []string{newPlace}},
		"the players are not in the user's cache folder": {
			files: append(slices.Concat(node, players), "cache/Moombox/players/0a1b2c3d-main-01234567.qjs"),
			left:  append(slices.Clone(players), "cache/Moombox/players/0a1b2c3d-main-01234567.qjs"),
		},
		"a file is in the way of the new folder": {
			files: append(slices.Clone(players), strings.TrimSuffix(newPlace, "/")),
			left:  append(slices.Clone(players), strings.TrimSuffix(newPlace, "/")),
		},
		"somebody else's files among the players": {
			files: append(slices.Clone(players), newPlace,
				"temp/yt-cipher/player_cache/"+key+".js.bak",
				"temp/yt-cipher/player_cache/"+key+".json",
				"temp/yt-cipher/player_cache/"+key+"0.js",
				"temp/yt-cipher/player_cache/"+key[1:]+".js",
				"temp/yt-cipher/player_cache/fedcba9876543210.js/a folder with a player's name",
				"temp/yt-cipher/player_cache/my-"+key+".js",
				"temp/yt-cipher/player_cache/notes.txt",
			),
			left: []string{
				newPlace,
				"temp/yt-cipher/player_cache/" + key + ".js.bak",
				"temp/yt-cipher/player_cache/" + key + ".json",
				"temp/yt-cipher/player_cache/" + key + "0.js",
				"temp/yt-cipher/player_cache/" + key[1:] + ".js",
				"temp/yt-cipher/player_cache/fedcba9876543210.js/a folder with a player's name",
				"temp/yt-cipher/player_cache/my-" + key + ".js",
				"temp/yt-cipher/player_cache/notes.txt",
			},
		},
		"somebody else's file beside their folder": {
			files: append(slices.Clone(players), newPlace, "temp/yt-cipher/"+key+".js"),
			left:  []string{newPlace, "temp/yt-cipher/" + key + ".js"},
		},
		// A version up to 2.10.4 that comes back takes what it finds under this stamp for
		// complete.
		"the stamp cannot be deleted": {
			files:       node,
			undeletable: []string{"cache/Moombox/sidecar/version.txt"},
			left:        node,
			lines:       1,
		},
		"another file of Node's cannot be deleted": {
			files:       append(slices.Concat(node, players), newPlace),
			undeletable: []string{"cache/Moombox/sidecar/node_modules/jsdom/package.json"},
			left:        []string{"cache/Moombox/sidecar/node_modules/jsdom/package.json", newPlace, "temp/"},
			lines:       1,
		},
		// Without its record, an older version would take the player's age from the file.
		"a player cannot be deleted": {
			files:       []string{newPlace, "temp/yt-cipher/player_cache/" + key + ".js", "temp/yt-cipher/player_cache/" + key + ".meta.json"},
			undeletable: []string{"temp/yt-cipher/player_cache/" + key + ".js"},
			left:        []string{newPlace, "temp/yt-cipher/player_cache/" + key + ".js", "temp/yt-cipher/player_cache/" + key + ".meta.json"},
			lines:       1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := leftoverTree(t, c.files)
			for _, file := range c.undeletable {
				makeUndeletable(t, filepath.Join(root, file))
			}
			log := &leftoverLog{}
			synctest.Test(t, func(*testing.T) { // Windows is asked more than once, with pauses
				removeNodeLeftovers(filepath.Join(root, "cache"), log)
			})
			want := slices.Sorted(slices.Values(c.left))
			if got := filesBelow(t, root); !slices.Equal(got, want) {
				t.Errorf("left are\n%s\nand not\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
			if len(log.lines) != c.lines {
				t.Errorf("%d lines instead of %d: %q", len(log.lines), c.lines, log.lines)
			}
			for _, line := range log.lines {
				if !strings.HasPrefix(line, "DEBUG ") {
					t.Errorf("logged above Debug: %s", line)
				}
			}
		})
	}
}

// TestNodeLeftoversKnowThePlayerCache: the folder that decides about the old players is the
// one that the player cache creates, below the user's cache folder as the system names it.
//
// Mutant: another name for it in removeNodeLeftovers.
func TestNodeLeftoversKnowThePlayerCache(t *testing.T) {
	root := leftoverTree(t, []string{"temp/yt-cipher/player_cache/0123456789abcdef.js"})
	for _, name := range []string{"LocalAppData", "XDG_CACHE_HOME"} { // see os.UserCacheDir
		t.Setenv(name, filepath.Join(root, "cache"))
	}
	log := &leftoverLog{}
	if _, err := cipher.NewPlayerCache(cipher.CompiledDir(), log); err != nil {
		t.Fatal(err)
	}
	userCacheDir, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	removeNodeLeftovers(userCacheDir, log)
	want := []string{"cache/Moombox/players/player_cache/", "temp/"}
	if got := filesBelow(t, root); !slices.Equal(got, want) || len(log.lines) != 0 {
		t.Errorf("left are %q and not %q; logged %q", got, want, log.lines)
	}
}

// TestNodeLeftoversWithoutACacheFolder: if the user has no cache folder, every path would
// begin in the working directory, whatever may lie there.
//
// Mutant: the check for the empty name removed.
func TestNodeLeftoversWithoutACacheFolder(t *testing.T) {
	files := []string{
		"cache/Moombox/players/player_cache/",
		"cache/Moombox/sidecar/version.txt",
		"temp/yt-cipher/player_cache/0123456789abcdef.js",
	}
	root := leftoverTree(t, files)
	t.Chdir(filepath.Join(root, "cache"))
	log := &leftoverLog{}
	removeNodeLeftovers("", log)
	if got := filesBelow(t, root); !slices.Equal(got, files) {
		t.Errorf("left are %q", got)
	}
	if len(log.lines) != 0 {
		t.Errorf("logged %q", log.lines)
	}
}

// TestNodeLeftoversFollowNoLink: on Linux the temporary folder belongs to all users. A link
// that somebody else has put there must not lead to the players that are in use, which have
// the same names.
//
// Mutant: the players read and deleted by their paths, without the root.
func TestNodeLeftoversFollowNoLink(t *testing.T) {
	const inUse = "cache/Moombox/players/player_cache/0123456789abcdef.js"
	for _, link := range []string{"temp/yt-cipher", "temp/yt-cipher/player_cache"} {
		t.Run(link, func(t *testing.T) {
			root := leftoverTree(t, []string{inUse})
			path := filepath.Join(root, link)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(root, "cache", "Moombox", "players")
			if strings.HasSuffix(link, "player_cache") {
				target = filepath.Join(target, "player_cache")
			}
			if err := os.Symlink(target, path); err != nil {
				t.Skipf("cannot create a link here: %v", err)
			}
			removeNodeLeftovers(filepath.Join(root, "cache"), &leftoverLog{})
			if _, err := os.Stat(filepath.Join(root, inUse)); err != nil {
				t.Errorf("a player that is in use is gone: %v", err)
			}
		})
	}
}
