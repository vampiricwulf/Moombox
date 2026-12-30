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
	for _, file := range files {
		path := filepath.Join(root, file)
		folder := filepath.Dir(path)
		if strings.HasSuffix(file, "/") {
			folder = path
		}
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
		if folder == path {
			continue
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

// TestNodeLeftovers: the unpacked Node goes, and so do the players in the temporary folder,
// if they are not in use. Nothing else does, whatever lies beside or among them, and
// neither do the folders that the players were in.
//
// Mutants: more or less deleted than Moombox's own; the players deleted although they are
// in use; the stamp not deleted first, or the rest deleted although it stays; the next
// player deleted after an error with one; an error not logged, or logged above Debug.
func TestNodeLeftovers(t *testing.T) {
	const (
		key      = "0123456789abcdef"
		oldPlace = "temp/yt-cipher/player_cache/"
	)
	node := []string{
		"cache/Moombox/sidecar/moombox-sidecar.exe",
		"cache/Moombox/sidecar/node_modules/jsdom/package.json",
		"cache/Moombox/sidecar/players/" + key + ".js",
		"cache/Moombox/sidecar/src/server.js",
		"cache/Moombox/sidecar/version.txt",
	}
	players := []string{ // each kind of name that a release has given
		oldPlace + key + ".js",
		oldPlace + key + ".js.tmp",
		oldPlace + key + ".meta.json",
		oldPlace + key + ".meta.json.1234567890.tmp",
		oldPlace + key + ".prepared-ejs-c47fb1b-r1.js",
		oldPlace + key + ".preprocessed.js",
		oldPlace + key + ".sigspec.json",
		oldPlace + strings.Repeat(key, 4) + ".js",
	}
	others := []string{
		"cache/Moombox/moombox.lock", // on Windows the lock of the running Moombox
		"cache/Moombox/players/player_cache/" + key + ".js",
		"cache/sidecar/version.txt",
		"temp/yt-cipher/" + key + ".js",
		oldPlace + "fedcba9876543210.js/a folder with a player's name",
		oldPlace + key + ".js.bak",
		oldPlace + key + ".json",
		oldPlace + key + "0.js",
		oldPlace + key[1:] + ".js",
		oldPlace + "my-" + key + ".js",
		oldPlace + "notes.txt",
	}

	for name, c := range map[string]struct {
		files         []string
		playersInTemp bool
		undeletable   string
		left          []string // all that is there afterwards
		lines         int
	}{
		"everything is there": {files: slices.Concat(node, players, others), left: others},
		"nothing is there":    {files: []string{"cache/", "temp/"}, left: []string{"cache/", "temp/"}},
		"the players are in use": {
			files:         slices.Concat(node, players),
			playersInTemp: true,
			left:          append(slices.Clone(players), "cache/Moombox/"),
		},
		// A version up to 2.10.4 that comes back takes what it finds under this stamp for
		// complete.
		"the stamp cannot be deleted": {
			files:       slices.Concat(node, players),
			undeletable: "cache/Moombox/sidecar/version.txt",
			left:        append(slices.Clone(node), oldPlace),
			lines:       1,
		},
		// Without its record, an older version would take the player's age from the file.
		"a player cannot be deleted": {
			files:       []string{"cache/", oldPlace + key + ".js", oldPlace + key + ".meta.json"},
			undeletable: oldPlace + key + ".js",
			left:        []string{"cache/", oldPlace + key + ".js", oldPlace + key + ".meta.json"},
			lines:       1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := leftoverTree(t, c.files)
			if c.undeletable != "" {
				makeUndeletable(t, filepath.Join(root, c.undeletable))
			}
			log := &leftoverLog{}
			synctest.Test(t, func(*testing.T) { // Windows is asked more than once, with pauses
				removeNodeLeftovers(filepath.Join(root, "cache"), c.playersInTemp, log)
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

// TestNodeLeftoversWithoutACacheFolder: the path of the unpacked Node must not begin in the
// working directory if the user has no cache folder.
//
// Mutant: the check for the empty name removed.
func TestNodeLeftoversWithoutACacheFolder(t *testing.T) {
	files := []string{"cache/Moombox/sidecar/version.txt"}
	root := leftoverTree(t, files)
	t.Chdir(filepath.Join(root, "cache"))
	removeNodeLeftovers("", true, &leftoverLog{})
	if got := filesBelow(t, root); !slices.Equal(got, files) {
		t.Errorf("left are %q", got)
	}
}

// TestNodeLeftoversFollowNoLink: on Linux the temporary folder belongs to all users. A link
// that somebody else has put there must not lead to the players that are in use, which have
// the same names.
//
// Mutant: the players read and deleted by their paths, without the root.
func TestNodeLeftoversFollowNoLink(t *testing.T) {
	inUse := []string{"cache/Moombox/players/player_cache/0123456789abcdef.js"}
	root := leftoverTree(t, append(slices.Clone(inUse), "temp/"))
	if err := os.Symlink(filepath.Join(root, "cache", "Moombox", "players"), filepath.Join(root, "temp", "yt-cipher")); err != nil {
		t.Skipf("cannot create a link here: %v", err)
	}
	removeNodeLeftovers(filepath.Join(root, "cache"), false, &leftoverLog{})
	if _, err := os.Stat(filepath.Join(root, inUse[0])); err != nil {
		t.Errorf("a player that is in use is gone: %v", err)
	}
}
