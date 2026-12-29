package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/vampiricwulf/Moombox/internal/jsassets"
	"github.com/vampiricwulf/Moombox/internal/jsengine"
	"github.com/vampiricwulf/Moombox/internal/treeguard"
)

// TestMain runs the package's tests through treeguard.Run, which fails the
// run when they leave a file in this directory.
func TestMain(m *testing.M) { os.Exit(treeguard.Run(m)) }

func compile(t *testing.T, script string) []byte {
	t.Helper()
	code, err := jsengine.Compile(script, jsengine.StripSource)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// repository returns the root of a small one that run can write to.
func repository(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.CopyFS(root, fstest.MapFS{
		"jspage/package.json":                {},
		"jspage/package-lock.json":           {},
		"jspage/build.mjs":                   {},
		"jspage/bundle/a.js":                 {},
		"bgutil-sidecar/vendor/ejs/VERSION":  {},
		"bgutil-sidecar/vendor/ejs/src/a.ts": {},
		"internal/jsassets/assets.go":        {},
	}); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestRunRefusesWhatIsEmpty(t *testing.T) {
	root := repository(t)
	for _, in := range []string{
		`{}`,
		`{"page": {"version": "31.3.0", "script": "1"}}`,
		`{"page": {"version": "31.3.0"}, "ejs": {"version": "c47fb1b5", "script": "1"}}`,
		`{"page": {"script": "1"}, "ejs": {"version": "c47fb1b5", "script": "1"}}`,
	} {
		if err := run(root, strings.NewReader(in), io.Discard); err == nil {
			t.Errorf("run accepts %s", in)
		}
	}
	if left, err := filepath.Glob(filepath.Join(root, "internal", "jsassets", "*")); err != nil || len(left) != 1 {
		t.Errorf("run has written %q (%v), want only assets.go", left, err)
	}
}

func TestNames(t *testing.T) {
	var out strings.Builder
	if err := names(&out); err != nil {
		t.Fatal(err)
	}
	var got map[string][]string
	if err := json.Unmarshal([]byte(out.String()), &got); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		script, name string
		want         bool
	}{
		{"page", "Date", true},
		{"ejs", "Date", false},
		{"ejs", "Array", true},
		{"page", "structuredClone", false},
		{"page", "hasOwnProperty", true}, // from the prototype of the global object
	} {
		if has := slices.Contains(got[c.script], c.name); has != c.want {
			t.Errorf("the engine of %s has %s: %t, want %t", c.script, c.name, has, c.want)
		}
	}
}

func TestRun(t *testing.T) {
	root := repository(t)
	path := func(name string) string { return filepath.Join(root, "internal", "jsassets", name) }
	read := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(path(name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	build := func(page string) {
		t.Helper()
		in := `{"page": {"version": "31.3.0", "script": "` + page + `"}, "ejs": {"version": "c47fb1b5", "script": "function ejs() {}"}}`
		if err := run(root, strings.NewReader(in), io.Discard); err != nil {
			t.Fatal(err)
		}
	}

	build("function page() {}")
	page := compile(t, "function page() {}")
	z, err := gzip.NewReader(bytes.NewReader(read("page.qbc.gz")))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(z); err != nil || !bytes.Equal(got, page) {
		t.Errorf("page.qbc.gz holds %d bytes (%v), want the %d of the compiled page", len(got), err, len(page))
	}
	if z.Name != "" || !z.ModTime.IsZero() {
		t.Errorf("page.qbc.gz carries the name %q and the time %v, want neither", z.Name, z.ModTime)
	}
	inputs, err := jsassets.InputsHash(os.DirFS(root))
	if err != nil {
		t.Fatal(err)
	}
	var got jsassets.Info
	if err := json.Unmarshal(read("manifest.json"), &got); err != nil {
		t.Fatal(err)
	}
	if want := (jsassets.Info{
		Engine: jsengine.Version, Jsdom: "31.3.0", Ejs: "c47fb1b5", Inputs: inputs,
		PageSHA256: sum(page), EjsSHA256: sum(compile(t, "function ejs() {}")),
	}); got != want {
		t.Errorf("the manifest is\n%+v, want\n%+v", got, want)
	}

	// Another release of Go may pack the same code into other bytes.
	var packed bytes.Buffer
	w, err := gzip.NewWriterLevel(&packed, gzip.NoCompression)
	if err != nil {
		t.Fatal(err)
	}
	w.Write(page)
	w.Close()
	if err := os.WriteFile(path("page.qbc.gz"), packed.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	build("function page() {}")
	if !bytes.Equal(read("page.qbc.gz"), packed.Bytes()) {
		t.Error("page.qbc.gz was packed again around the same code")
	}

	ejs := read("ejs.qbc.gz")
	build("function another() {}")
	if z, err = gzip.NewReader(bytes.NewReader(read("page.qbc.gz"))); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(z); err != nil || !bytes.Equal(got, compile(t, "function another() {}")) {
		t.Errorf("page.qbc.gz does not hold the new page (%v)", err)
	}
	if !bytes.Equal(read("ejs.qbc.gz"), ejs) {
		t.Error("ejs.qbc.gz changed with the page")
	}
}
