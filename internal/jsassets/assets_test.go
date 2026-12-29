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
	hash := func(change func(fstest.MapFS)) string {
		t.Helper()
		changed := maps.Clone(tree)
		change(changed)
		sum, err := InputsHash(changed)
		if err != nil {
			t.Fatal(err)
		}
		return sum
	}
	before := hash(func(fstest.MapFS) {})

	for name := range tree {
		differs := hash(func(tree fstest.MapFS) { tree[name] = file("other") }) != before
		if want := name != readme; differs != want {
			t.Errorf("%s has another text: the hash differs: %t, want %t", name, differs, want)
		}
	}
	if hash(func(tree fstest.MapFS) {
		tree["jspage/bundle/cuts/b.js"] = tree["jspage/bundle/cuts/a.js"]
		delete(tree, "jspage/bundle/cuts/a.js")
	}) == before {
		t.Error("a file has another name and the hash is the same")
	}
	if hash(func(tree fstest.MapFS) { tree["jspage/bundle/cuts.mjs"] = file("one\r\ntwo\r\n") }) != before {
		t.Error("the line ends of Windows give another hash")
	}
	delete(tree, "jspage/build.mjs")
	if sum, err := InputsHash(tree); err == nil {
		t.Errorf("without build.mjs the hash is %s, want an error", sum)
	}
}

// open returns an engine that is closed when the test ends.
func open(t *testing.T, create func(int) (*jsengine.Engine, error), memoryLimit int) *jsengine.Engine {
	t.Helper()
	e, err := create(memoryLimit)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	return e
}

// eval runs a script that must not fail.
func eval(t *testing.T, e *jsengine.Engine, src string) string {
	t.Helper()
	out, err := e.Eval(src)
	if err != nil {
		t.Fatalf("Eval(%.80q): %v", src, err)
	}
	return out
}

func TestThePageOpens(t *testing.T) {
	if raceEnabled {
		t.Skip("the page is too slow under the race detector")
	}
	e := open(t, jsengine.New, 128<<20)
	// As much of a host as it takes to open a document.
	eval(t, e, `globalThis.__host = {
		TextEncoder: class { encode() { return new Uint8Array() } },
		TextDecoder: class { decode() { return "" } },
		performance: { now: () => 0 },
		setTimeout() {},
	}`)
	if err := e.RunCompiled(Page()); err != nil {
		t.Fatal(err)
	}
	eval(t, e, `var p = new __JSDOM("<p>hello", {virtualConsole: new __VC()}).window.document.querySelector("p")`)
	if got := eval(t, e, "p.textContent"); got != "hello" {
		t.Errorf("the page reads %q, want hello", got)
	}
	// Bundling shortens names. A script on the page would notice.
	if got := eval(t, e, "p.constructor.name"); got != "HTMLParagraphElement" {
		t.Errorf("the paragraph is a %s, want an HTMLParagraphElement", got)
	}
}

// ejsPrepare has to do without Date, and the player that it returns has to answer
// like the one that YouTube sends. The answers are from
// internal/cipher/ejs_vectors.json.
func TestEjsPreparesARealPlayer(t *testing.T) {
	if raceEnabled {
		t.Skip("takes minutes under the race detector")
	}
	player, err := os.ReadFile("../cipher/testdata/player_cb017549.js")
	if err != nil {
		const fetch = "bash .github/scripts/fetch-cipher-fixture.sh downloads it"
		if os.Getenv("MOOMBOX_REQUIRE_CIPHER_FIXTURE") == "1" {
			t.Fatalf("%v (%s)", err, fetch)
		}
		t.Skipf("%v (%s)", err, fetch)
	}

	preparing := open(t, jsengine.NewWithoutDates, 256<<20)
	if err := preparing.RunCompiled(Ejs()); err != nil {
		t.Fatal(err)
	}
	if err := preparing.Define("player", func(string) string { return string(player) }); err != nil {
		t.Fatal(err)
	}
	prepared := eval(t, preparing, "ejsPrepare(player())")

	solving := open(t, jsengine.New, 128<<20)
	eval(t, solving, "var _result = {}; (function () {"+prepared+"\n})()")
	for call, want := range map[string]string{
		`n("IlLiA21ny7gqA2m4p37")`: "7S2XOnWZx_OXkLEVE",
		`sig("AOq0QJ8wRAIgX%2Fu7DlT%3D=Zk-HmAf%9cQ_ebd%dRsFtYvQyAiB0eIyc8E9zVbn2xL%0")`: "0%Lx2nbVz9E8cyIe0BiAyQvYtFsRd%dbe_Qc9%fAmH-kZ=A3%TlD7uF2%XDIARw8JQ0qOg",
	} {
		if got := eval(t, solving, "_result."+call); got != want {
			t.Errorf("%s = %q, want %q", call, got, want)
		}
	}
}
