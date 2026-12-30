// Command jspage-compile compiles the two scripts that jspage/build.mjs bundles
// and writes them to internal/jsassets, with a record of what they were made
// from. build.mjs runs it in jspage/ and sends it the scripts.
//
// With the argument names it prints which global names the engine of each script
// defines. The build checks with them that a script needs no other.
package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/vampiricwulf/Moombox/internal/jsassets"
	"github.com/vampiricwulf/Moombox/internal/jsengine"
)

// bundle is one script, and the version of what is in it.
type bundle struct{ Version, Script string }

func main() {
	var err error
	if len(os.Args) == 2 && os.Args[1] == "names" {
		err = names(os.Stdout)
	} else {
		err = run("..", os.Stdin, os.Stdout)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "jspage-compile:", err)
		os.Exit(1)
	}
}

// run reads the scripts from in, as JSON, and writes to the repository at root.
func run(root string, in io.Reader, out io.Writer) error {
	var scripts struct{ Page, Ejs bundle }
	if err := json.NewDecoder(in).Decode(&scripts); err != nil {
		return fmt.Errorf("reading the scripts: %w", err)
	}
	for _, b := range []bundle{scripts.Page, scripts.Ejs} {
		if b.Version == "" || b.Script == "" {
			return errors.New("a script or its version is missing")
		}
	}
	inputs, err := jsassets.InputsHash(os.DirFS(root))
	if err != nil {
		return err
	}
	info := jsassets.Info{Engine: jsengine.Version, Jsdom: scripts.Page.Version, Ejs: scripts.Ejs.Version, Inputs: inputs}
	folder := filepath.Join(root, "internal", "jsassets")
	for _, s := range []struct {
		file   string
		script string
		sum    *string
	}{
		{"page.qbc.gz", scripts.Page.Script, &info.PageSHA256},
		{"ejs.qbc.gz", scripts.Ejs.Script, &info.EjsSHA256},
	} {
		// Without the text of its functions the page takes a quarter of the space.
		// BotGuard's own script is compiled elsewhere and keeps its text, which it
		// reads.
		code, err := jsengine.Compile(s.script, jsengine.StripSource)
		if err != nil {
			return fmt.Errorf("%s: %w", s.file, err)
		}
		sum := sha256.Sum256(code)
		*s.sum = hex.EncodeToString(sum[:])
		fmt.Fprintf(out, "%s: %d bytes of code, SHA-256 %s\n", s.file, len(code), *s.sum)
		if err := pack(filepath.Join(folder, s.file), code); err != nil {
			return err
		}
	}
	record, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(folder, "manifest.json"), append(record, '\n'), 0o644)
}

// names writes the global names that each script finds in its engine, as JSON.
func names(out io.Writer) error {
	all := map[string][]string{}
	for script, create := range map[string]func(int) (*jsengine.Engine, error){
		"page": jsengine.New,
		"ejs":  jsengine.NewWithoutDates,
	} {
		e, err := create(16 << 20)
		if err != nil {
			return err
		}
		defer e.Close()
		list, err := e.Eval(`(function () {
			var names = [];
			for (var o = globalThis; o; o = Object.getPrototypeOf(o)) names.push(...Object.getOwnPropertyNames(o));
			return names.join();
		})()`)
		if err != nil {
			return err
		}
		all[script] = strings.Split(list, ",")
	}
	return json.NewEncoder(out).Encode(all)
}

// pack writes code to a gzip file, unless the file holds that code already: the
// next release of Go may pack it differently, and the file is under version
// control.
func pack(path string, code []byte) error {
	if old, err := unpack(path); err == nil && bytes.Equal(old, code) {
		return nil
	}
	var b bytes.Buffer
	w, err := gzip.NewWriterLevel(&b, gzip.BestCompression) // names no file and no time
	if err != nil {
		return err
	}
	if _, err := w.Write(code); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return os.WriteFile(path, b.Bytes(), 0o644)
}

func unpack(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}
