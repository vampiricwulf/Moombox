package jsassets

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/vampiricwulf/Moombox/internal/jsengine"
	"github.com/vampiricwulf/Moombox/internal/treeguard"
)

// TestMain runs the package's tests through treeguard.Run, which fails the
// run when they leave a file in this directory.
func TestMain(m *testing.M) { os.Exit(treeguard.Run(m)) }

func TestTheCompiledFilesMatchTheirSources(t *testing.T) {
	const rebuild = "run `npm ci --ignore-scripts && node build.mjs` in jspage/"
	info := Manifest()

	inputs, err := InputsHash(os.DirFS("../.."))
	if err != nil {
		t.Fatal(err)
	}
	if info.Inputs != inputs {
		t.Errorf("jspage/ or the vendored ejs changed after the scripts were compiled: %s", rebuild)
	}
	if info.Engine != jsengine.Version {
		t.Errorf("the scripts are compiled for %s and the engine is %s: %s", info.Engine, jsengine.Version, rebuild)
	}
	var project struct{ Dependencies map[string]string }
	text, err := os.ReadFile("../../jspage/package.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(text, &project); err != nil {
		t.Fatal(err)
	}
	if want := project.Dependencies["jsdom"]; info.Jsdom != want {
		t.Errorf("the page is jsdom %q, package.json asks for %q: %s", info.Jsdom, want, rebuild)
	}
	version, err := os.ReadFile("../../" + ejsFolder + "/VERSION")
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.TrimSpace(string(version)); info.Ejs != want {
		t.Errorf("the manifest names ejs %q, the vendored one is %q: %s", info.Ejs, want, rebuild)
	}

	for _, c := range []struct {
		name string
		open func() (io.Reader, int)
		want string
	}{
		{"page.qbc.gz", Page, info.PageSHA256},
		{"ejs.qbc.gz", Ejs, info.EjsSHA256},
	} {
		r, size := c.open()
		code, err := io.ReadAll(r)
		if err != nil {
			t.Errorf("%s: %v: %s", c.name, err, rebuild)
			continue
		}
		if sum := sha256.Sum256(code); hex.EncodeToString(sum[:]) != c.want {
			t.Errorf("%s holds code with SHA-256 %x, the manifest says %s: %s", c.name, sum, c.want, rebuild)
		}
		if len(code) != size {
			t.Errorf("%s holds %d bytes of code and is said to hold %d", c.name, len(code), size)
		}
	}
}

// A folder or a file that the hash forgets could change, and nobody would compile the
// scripts again.
func TestInputsHash(t *testing.T) {
	const readme = "jspage/README.md" // nothing is made from it
	file := func(text string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(text)} }
	tree := fstest.MapFS{
		"jspage/package.json":      file("{}\n"),
		"jspage/package-lock.json": file("{}\n"),
		"jspage/build.mjs":         file("build()\n"),
		"jspage/bundle/cuts.mjs":   file("one\ntwo\n"),
		"jspage/bundle/cuts/a.js":  file("a"),
		ejsFolder + "/VERSION":     file("1\n"),
		ejsFolder + "/src/main.ts": file("main"),
		readme:                     file("# How\n"),
	}
	hash := func(tree fstest.MapFS) string {
		t.Helper()
		sum, err := InputsHash(tree)
		if err != nil {
			t.Fatal(err)
		}
		return sum
	}
	before := hash(tree)
	for name := range tree {
		changed := maps.Clone(tree)
		changed[name] = file("other")
		if differs := hash(changed) != before; differs == (name == readme) {
			t.Errorf("%s has another text, and the hash differs: %t", name, differs)
		}
	}
}
