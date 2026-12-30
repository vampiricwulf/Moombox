package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/vampiricwulf/Moombox/internal/childproc"
)

// stage is where the program runs: a folder that holds everything it uses.
type stage struct {
	folder string
	// program is a copy, because a Moombox looks after what updates leave beside its
	// file, and deletes it.
	program string
	size    int64 // of the program's file
	env     []string
	log     *os.File // what the program prints
}

func newStage(program, folder string) (_ *stage, err error) {
	// Whatever is in the folder will be deleted, so it must not be somebody's.
	if folder == "" {
		folder, err = os.MkdirTemp("", "moombox-session-")
	} else if err = os.MkdirAll(folder, 0o755); err == nil {
		var entries []fs.DirEntry
		if entries, err = os.ReadDir(folder); err == nil && len(entries) > 0 {
			err = fmt.Errorf("%s is not empty", folder)
		}
	}
	if err == nil {
		folder, err = filepath.Abs(folder)
	}
	if err != nil {
		return nil, err
	}
	path, err := programs(folder)
	s := &stage{folder: folder, program: filepath.Join(folder, filepath.Base(program)), env: append(environment(os.Environ(), folder), "PATH="+path)}
	for _, sub := range folders {
		err = cmp.Or(err, os.MkdirAll(filepath.Join(folder, sub), 0o755))
	}
	if err == nil {
		s.size, err = copyFile(program, s.program)
	}
	if err == nil {
		s.log, err = os.Create(filepath.Join(folder, "printed.txt"))
	}
	if err != nil {
		s.leave()
		return nil, err
	}
	return s, nil
}

// openers are the programs with which a Moombox opens its dashboard in the user's browser,
// in any release and on any system. It does that at each start, and no setting keeps it
// from it. With reg it could get back the whole PATH on Windows.
var openers = []string{"explorer", "cmd", "xdg-open", "open", "reg"}

// programs returns the PATH for the program: it finds FFmpeg and ffprobe there, and none
// of the openers.
func programs(folder string) (path string, err error) {
	links := filepath.Join(folder, "programs")
	if err := os.Mkdir(links, 0o755); err != nil {
		return "", err
	}
	places := []string{links}
	for _, name := range []string{"ffmpeg", "ffprobe"} {
		file, err := exec.LookPath(name)
		if err != nil {
			continue // The program says by itself what it misses.
		}
		if runtime.GOOS == "windows" { // where a link takes a privilege
			places = append(places, filepath.Dir(file))
		} else if err := os.Symlink(file, filepath.Join(links, name)); err != nil {
			return "", err
		}
	}
	for _, place := range places {
		entries, err := os.ReadDir(place)
		if err != nil {
			return "", err
		}
		for _, e := range entries {
			if name := strings.ToLower(e.Name()); slices.Contains(openers, strings.TrimSuffix(name, filepath.Ext(name))) {
				return "", fmt.Errorf("%s is beside FFmpeg: with it the program would open its dashboard in the browser", filepath.Join(place, e.Name()))
			}
		}
	}
	return strings.Join(places, string(os.PathListSeparator)), nil
}

// folders are the variables that name a user's folders, on Windows and on Linux, and
// where in the stage's folder these are.
var folders = map[string]string{
	"HOME": "home", "USERPROFILE": "home", "APPDATA": "roaming", "LOCALAPPDATA": "local",
	"TMPDIR": "temp", "TEMP": "temp", "TMP": "temp",
}

// tuning are the variables that change how much memory and time Go and Node need.
var tuning = []string{"GOGC", "GOMEMLIMIT", "GOMAXPROCS", "GODEBUG", "NODE_OPTIONS"}

// environment returns the environment of the program, without its PATH: ours, without any
// variable that is Moombox's own or would change the figures, and with every folder inside
// of the given one.
func environment(ours []string, folder string) []string {
	env := []string{"_MOOMBOX_CHILD=1"} // without the launcher, which would take the lock of the user's Moombox
	for name, sub := range folders {
		env = append(env, name+"="+filepath.Join(folder, sub))
	}
	for _, v := range ours {
		name, _, _ := strings.Cut(strings.ToUpper(v), "=") // Windows takes them in any case
		own := strings.HasPrefix(name, "MOOMBOX") || strings.HasPrefix(name, "_MOOMBOX")
		// The XDG ones would be followed instead of HOME.
		if _, ok := folders[name]; !ok && !own && name != "PATH" && !strings.HasPrefix(name, "XDG_") && !slices.Contains(tuning, name) {
			env = append(env, v)
		}
	}
	return env
}

func copyFile(from, to string) (size int64, err error) {
	in, err := os.Open(from)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return 0, err
	}
	size, err = io.Copy(out, in)
	return size, cmp.Or(err, out.Close())
}

// command returns the program with these arguments. It ends with ctx, and with this
// tool, however that ends.
func (s *stage) command(ctx context.Context, args ...string) *childproc.Cmd {
	cmd := childproc.CommandContext(ctx, s.program, args...)
	cmd.Dir, cmd.Env, cmd.Stderr = s.folder, s.env, s.log
	hide(cmd.Cmd)
	return cmd
}

// leave deletes the folder. On Windows somebody can still hold a file for a moment after
// its program has ended, a virus scanner for one.
func (s *stage) leave() (err error) {
	s.log.Close()
	for range 100 {
		if err = os.RemoveAll(s.folder); err == nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return err
}
