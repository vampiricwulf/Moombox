package main

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/vampiricwulf/Moombox/internal/jsengine"
	"github.com/vampiricwulf/Moombox/internal/treeguard"
)

// TestMain runs the package's tests through treeguard.Run, which fails the
// run when they leave a file in this directory.
func TestMain(m *testing.M) { os.Exit(treeguard.Run(m)) }

// The compiled scripts are under version control, and another release of Go may
// pack the same code into other bytes. So only new code may change a file.
func TestOnlyNewCodeIsPacked(t *testing.T) {
	root := t.TempDir()
	if err := os.CopyFS(root, fstest.MapFS{
		"jspage/package.json":         {},
		"jspage/package-lock.json":    {},
		"jspage/build.mjs":            {},
		"jspage/bundle/a.js":          {},
		"jspage/vendor/ejs/VERSION":   {},
		"jspage/vendor/ejs/src/a.ts":  {},
		"internal/jsassets/assets.go": {},
	}); err != nil {
		t.Fatal(err)
	}
	page := filepath.Join(root, "internal", "jsassets", "page.qbc.gz")
	compile := func(script string) []byte {
		t.Helper()
		code, err := jsengine.Compile(script, jsengine.StripSource)
		if err != nil {
			t.Fatal(err)
		}
		return code
	}
	build := func(script string) {
		t.Helper()
		in := `{"page": {"version": "31.3.0", "script": "` + script + `"}, "ejs": {"version": "c47fb1b5", "script": "function ejs() {}"}}`
		if err := run(root, strings.NewReader(in), io.Discard); err != nil {
			t.Fatal(err)
		}
	}

	var packed bytes.Buffer
	w, err := gzip.NewWriterLevel(&packed, gzip.NoCompression)
	if err != nil {
		t.Fatal(err)
	}
	w.Write(compile("function page() {}"))
	w.Close()
	if err := os.WriteFile(page, packed.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	build("function page() {}")
	if now, err := os.ReadFile(page); err != nil || !bytes.Equal(now, packed.Bytes()) {
		t.Errorf("page.qbc.gz was packed again around the same code (%v)", err)
	}
	build("function another() {}")
	if code, err := unpack(page); err != nil || !bytes.Equal(code, compile("function another() {}")) {
		t.Errorf("page.qbc.gz does not hold the new page (%v)", err)
	}
}
