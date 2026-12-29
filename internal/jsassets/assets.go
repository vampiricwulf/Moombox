// Package jsassets holds the two scripts of its own that Moombox runs for
// YouTube: the page that BotGuard runs in, which is jsdom, and the half of
// yt-dlp's ejs that prepares a player. Both are compiled for jsengine.
//
// jspage/build.mjs makes the files. A build of Moombox only embeds them.
package jsassets

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
)

//go:embed page.qbc.gz
var page string

//go:embed ejs.qbc.gz
var ejs string

//go:embed manifest.json
var manifest []byte

// Info says what the two scripts were made from.
type Info struct {
	Engine string `json:"engine"` // jsengine.Version at build time
	Jsdom  string `json:"jsdom"`
	Ejs    string `json:"ejs"`    // the vendored ejs VERSION
	Inputs string `json:"inputs"` // InputsHash at build time

	PageSHA256, EjsSHA256 string // of the compiled code, unpacked
}

// Manifest returns the record that was written with the scripts.
func Manifest() Info {
	var info Info
	if err := json.Unmarshal(manifest, &info); err != nil {
		panic("jsassets: manifest.json: " + err.Error())
	}
	return info
}

// Page returns the compiled code of the page and its size, for
// jsengine.Engine.RunCompiled. It needs globalThis.__host, which the worker's
// host.js defines, and defines __JSDOM and __VC, the JSDOM and VirtualConsole
// of jsdom.
func Page() (r io.Reader, size int) { return unpack(page) }

// Ejs returns the compiled code of the solver and its size. It defines
// ejsPrepare(player), which returns the text of a player changed so that the
// player leaves its solvers in _result when it runs. It does without Date, so
// jsengine.NewWithoutDates serves.
func Ejs() (r io.Reader, size int) { return unpack(ejs) }

// unpack takes the size from the end of the gzip file, where the format has it.
func unpack(file string) (io.Reader, int) {
	r, err := gzip.NewReader(strings.NewReader(file))
	if err != nil {
		panic("jsassets: " + err.Error())
	}
	return r, int(binary.LittleEndian.Uint32([]byte(file[len(file)-4:])))
}

// ejsFolder is where ejs is in the repository. jspage/bundle/build-ejs.mjs names
// it too.
const ejsFolder = "bgutil-sidecar/vendor/ejs"

// InputsHash identifies everything that the two scripts are made from, in the
// repository whose root is given. The build records it, and a test compares it
// with the files as they are now.
//
// It is the SHA-256 over path, NUL, text, NUL of every file in the order of
// their paths. Line ends count as LF, because Git may have changed them.
func InputsHash(root fs.FS) (string, error) {
	files := []string{"jspage/package.json", "jspage/package-lock.json", "jspage/build.mjs", ejsFolder + "/VERSION"}
	for _, folder := range []string{"jspage/bundle", ejsFolder + "/src"} {
		err := fs.WalkDir(root, folder, func(path string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				files = append(files, path)
			}
			return err
		})
		if err != nil {
			return "", err
		}
	}
	slices.Sort(files)
	h := sha256.New()
	for _, path := range files {
		text, err := fs.ReadFile(root, path)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s\x00%s\x00", path, bytes.ReplaceAll(text, []byte("\r\n"), []byte("\n")))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
