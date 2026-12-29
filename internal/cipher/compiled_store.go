package cipher

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jsassets"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
	"github.com/vampiricwulf/Moombox/internal/utils"
)

// CompiledPlayer is a player as the script worker loads it.
type CompiledPlayer struct {
	By      string     // who prepared it: wire.ByPort or wire.ByEjs
	Body    PlayerBody // what it was made from, without JS
	Checked time.Time  // when YouTube last said that Body is the current script
	Code    []byte     `json:"-"`
}

// madeWith is what compiled code depends on besides the player.
type madeWith struct {
	Format int    // wire.PlayerFormat
	Engine string // the version of the engine
	Port   string // PortVersion
	Ejs    string // the version of yt-dlp's ejs
}

// CompiledStore keeps compiled players in a folder, because the worker needs half a second
// or more to prepare one.
//
// The engine believes what it loads: damaged code can crash the worker, or make it read
// memory at random. So a file that is not exactly what Put wrote is not there. It has
// three parts: the SHA-256 in hex of everything after this first line, a line of JSON
// (compiledHeader), and the code.
//
// This is against damage only. Whoever can write into the folder can also write a digest
// that is right. What keeps others out is the folder's permissions: it is created for its
// owner alone. One that is there already is used as it is.
//
// The methods share nothing but the files, and each file is put into its place whole. So
// they need no lock, neither for several goroutines nor for two Moomboxes with one folder,
// as during an update. At worst a file is deleted that somebody has just put there, and
// the player is prepared once more.
type CompiledStore struct {
	dir    string
	made   madeWith
	tag    string // made, as it is in the names of the files
	logger interface {
		Debug(msg string, args ...any)
		Info(msg string, args ...any)
		Warn(msg string, args ...any)
		Error(msg string, args ...any)
	}
	complained sync.Once
}

type compiledHeader struct {
	madeWith
	CompiledPlayer
}

// CompiledDir is the folder for a CompiledStore. It is in the user's own cache folder and
// not in the temporary one, which can belong to all users. "" means that there is none.
func CompiledDir() string {
	cache, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(cache, "Moombox", "players")
}

// NewCompiledStore returns a store for the folder dir, which the first Put creates if it is
// not there. With "" it keeps nothing.
func NewCompiledStore(dir string, logger interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}) *CompiledStore {
	scripts := jsassets.Manifest()
	return newCompiledStore(dir, madeWith{wire.PlayerFormat, scripts.Engine, PortVersion(), scripts.Ejs}, logger)
}

func newCompiledStore(dir string, made madeWith, logger interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}) *CompiledStore {
	text, _ := json.Marshal(made)
	return &CompiledStore{dir: dir, made: made, tag: sha256Hex(text)[:8], logger: logger}
}

// fileNameIDRe matches the player IDs that can be part of a file name. They come from an
// address on YouTube's pages.
var fileNameIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// path is the file of a player, or "" for one that is not kept. Each version has a file of
// its own, so that two Moomboxes do not take turns in making the same player.
func (c *CompiledStore) path(playerID, variant string) string {
	if c.dir == "" || !fileNameIDRe.MatchString(playerID) {
		return ""
	}
	return filepath.Join(c.dir, playerID+"-"+variant+"-"+c.tag+".qjs")
}

// Get returns a player that Put has kept, and notes that it was used.
func (c *CompiledStore) Get(playerID, variant string) (*CompiledPlayer, bool) {
	path := c.path(playerID, variant)
	text, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	p, ok := c.decode(text)
	if !ok {
		c.logger.Debug("cipher: removing a damaged compiled player", "playerID", playerID, "variant", variant)
		_ = os.Remove(path)
		return nil, false
	}
	now := time.Now()
	_ = os.Chtimes(path, now, now) // for Sweep
	return p, true
}

// Put keeps a player. If that fails, it will only have to be prepared again.
func (c *CompiledStore) Put(playerID, variant string, p *CompiledPlayer) {
	if err := c.put(playerID, variant, p); err != nil {
		c.complained.Do(func() {
			c.logger.Debug("cipher: cannot keep a compiled player on disk (logged once)", "err", err)
		})
	}
}

func (c *CompiledStore) put(playerID, variant string, p *CompiledPlayer) error {
	if c.dir == "" {
		return errors.New("there is no cache folder")
	}
	path := c.path(playerID, variant)
	if path == "" {
		return nil
	}
	text, err := c.encode(p)
	if err != nil {
		return err
	}
	if err := utils.MkdirOwnerOnly(c.dir); err != nil {
		return err
	}
	return utils.WriteFileAtomic(path, text, 0o600)
}

// Remove forgets a player. On Windows that can take a second, because a file that somebody
// has open cannot be deleted.
func (c *CompiledStore) Remove(playerID, variant string) {
	if err := utils.RemoveFile(c.path(playerID, variant)); err != nil {
		c.logger.Debug("cipher: failed to remove a compiled player", "playerID", playerID, "variant", variant, "err", err)
	}
}

// keepUnused is how long a player stays that nobody asks for.
const keepUnused = 7 * 24 * time.Hour

// Sweep deletes the players that nobody has asked for in that time, those of other
// versions too. It looks at nothing else in the folder.
func (c *CompiledStore) Sweep(now time.Time) {
	files, _ := os.ReadDir(c.dir)
	for _, file := range files {
		player, _ := filepath.Match("*.qjs", file.Name())
		rest, _ := filepath.Match("*.qjs.*.tmp", file.Name()) // of a Put that was killed
		if !player && !rest {
			continue
		}
		info, err := file.Info()
		if err == nil && info.Mode().IsRegular() && now.Sub(info.ModTime()) >= keepUnused {
			_ = os.Remove(filepath.Join(c.dir, file.Name()))
		}
	}
}

// encode returns the file for a player.
func (c *CompiledStore) encode(p *CompiledPlayer) ([]byte, error) {
	header, err := json.Marshal(compiledHeader{c.made, *p})
	if err != nil {
		return nil, err
	}
	text := bytes.Join([][]byte{header, p.Code}, []byte("\n"))
	return bytes.Join([][]byte{[]byte(sha256Hex(text)), text}, []byte("\n")), nil
}

// decode is the reverse of encode. It returns false for a file that encode did not write,
// or did for another version.
func (c *CompiledStore) decode(text []byte) (*CompiledPlayer, bool) {
	sum, text, _ := bytes.Cut(text, []byte("\n"))
	if string(sum) != sha256Hex(text) {
		return nil, false
	}
	line, code, _ := bytes.Cut(text, []byte("\n"))
	var header compiledHeader
	if json.Unmarshal(line, &header) != nil || header.madeWith != c.made {
		return nil, false
	}
	header.Code = code
	return &header.CompiledPlayer, true
}
