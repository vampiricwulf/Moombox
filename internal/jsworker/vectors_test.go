package jsworker

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// ejsVectorsFile holds the answers that a prepared player has to give, whether
// the Go port of ejs prepared it or ejs itself (owner ruling RV-12): upstream
// ejs's own test pairs (its src/yt/solver/test/tests.ts at the vendored pin
// c47fb1b; at 6f8587b, whose players the newer file no longer lists; and the two
// players e03e4a2 added, 509ace55 and 52198420, a commit that changed no solver
// code), and pairs recorded from ejs on the cb017549 fixture, which no upstream
// file covers. It is committed; the player bodies are not (YouTube's code): they
// are fetched by .github/scripts/fetch-ejs-vector-players.sh into
// ejsVectorPlayersDir.
var ejsVectorsFile = filepath.Join("..", "cipher", "ejs_vectors.json")

// ejsVectorPlayersDir is where fetch-ejs-vector-players.sh puts the bodies,
// player_<id>_<variant>.js; MOOMBOX_EJS_VECTOR_PLAYERS names another
// directory. internal/cipher/testdata is gitignored.
var ejsVectorPlayersDir = filepath.Join("..", "cipher", "testdata", "ejsvectors")

type ejsVectorStep struct {
	In   string `json:"in"`
	Want string `json:"want"`
}

type ejsVectorTest struct {
	Source   string          `json:"source"`
	Player   string          `json:"player"`
	Variants []string        `json:"variants"`
	N        []ejsVectorStep `json:"n"`
	Sig      []ejsVectorStep `json:"sig"`
}

type ejsVectors struct {
	// Variants maps a variant name to its path below /s/player/<id>/, as
	// upstream's tests.ts names them.
	Variants map[string]string `json:"variants"`
	Tests    []ejsVectorTest   `json:"tests"`
}

func readEjsVectors(t *testing.T) ejsVectors {
	t.Helper()
	b, err := os.ReadFile(ejsVectorsFile)
	if err != nil {
		t.Fatalf("read %s: %v", ejsVectorsFile, err)
	}
	var v ejsVectors
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("parse %s: %v", ejsVectorsFile, err)
	}
	return v
}

// ejsVectorBody returns the body of one variant of a player: from the vector
// players directory, or for the main variant from testdata/player_<id>.js,
// the fixtures the cipher tests read (cb017549 is fetched by
// fetch-cipher-fixture.sh). ok is false when neither is there.
func ejsVectorBody(dir, player, variant string) (string, bool) {
	paths := []string{filepath.Join(dir, "player_"+player+"_"+variant+".js")}
	if variant == "main" {
		paths = append(paths, filepath.Join("..", "cipher", "testdata", "player_"+player+".js"))
	}
	for _, p := range paths {
		if b, err := os.ReadFile(p); err == nil {
			return string(b), true
		}
	}
	return "", false
}

// ejsVariantGroup is the row of the tally a variant is counted in.
func ejsVariantGroup(variant string) string {
	switch {
	case strings.HasSuffix(variant, "tcl"):
		return "tcl"
	case strings.HasPrefix(variant, "tv"):
		return "tv"
	case strings.Contains(variant, "es6"):
		return "es6"
	case variant == "main":
		return "main"
	}
	return "other"
}

// checkEjsVectors has every player body that is there and that wanted takes
// prepared, loaded and asked for every expected n and sig answer in
// ejs_vectors.json, the variants upstream marks as failing left out as
// upstream leaves them out. A body that is not there is skipped; with none
// at all the test skips, unless MOOMBOX_REQUIRE_CIPHER_FIXTURE=1 (CI's
// switch, set once fetch-cipher-fixture.sh succeeded), when the cb017549
// fixture must be there.
//
// It logs a tally per variant group and how long each body took.
func checkEjsVectors(t *testing.T, by wire.Preparer, wanted func(player string) bool) {
	if raceEnabled {
		t.Skip("a player takes half a minute under the race detector, and ejs many times that")
	}
	dir := ejsVectorPlayersDir
	if d := os.Getenv("MOOMBOX_EJS_VECTOR_PLAYERS"); d != "" {
		dir = d
	}
	type tally struct{ bodies, passed int }
	groups := map[string]*tally{}
	var prepareMax, loadMax time.Duration
	for _, tc := range readEjsVectors(t).Tests {
		for _, variant := range tc.Variants {
			if !wanted(tc.Player) {
				continue
			}
			js, ok := ejsVectorBody(dir, tc.Player, variant)
			if !ok {
				continue
			}
			group := groups[ejsVariantGroup(variant)]
			if group == nil {
				group = new(tally)
				groups[ejsVariantGroup(variant)] = group
			}
			group.bodies++
			name := tc.Player + "_" + variant
			prepare, load, err := checkEjsVector(t, by, js, tc)
			prepareMax, loadMax = max(prepareMax, prepare), max(loadMax, load)
			if err != nil {
				t.Errorf("%s (%s): %v", name, tc.Source, err)
				continue
			}
			group.passed++
			t.Logf("%-20s prepare=%s load=%s", name, prepare.Round(time.Millisecond), load.Round(time.Millisecond))
		}
	}
	if len(groups) == 0 {
		if os.Getenv("MOOMBOX_REQUIRE_CIPHER_FIXTURE") == "1" {
			t.Fatal("no vector player body found with MOOMBOX_REQUIRE_CIPHER_FIXTURE=1: internal/cipher/testdata/player_cb017549.js should be there (bash .github/scripts/fetch-cipher-fixture.sh)")
		}
		t.Skip("no vector player bodies: bash .github/scripts/fetch-cipher-fixture.sh fetches the cb017549 one, fetch-ejs-vector-players.sh the rest")
	}
	var line []string
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		line = append(line, fmt.Sprintf("%s %d/%d", name, groups[name].passed, groups[name].bodies))
	}
	t.Logf("bodies solved, every pair right: %s; slowest prepare %s, slowest load %s",
		strings.Join(line, ", "), prepareMax.Round(time.Millisecond), loadMax.Round(time.Millisecond))
}

// checkEjsVector does it for one body.
func checkEjsVector(t *testing.T, by wire.Preparer, js string, tc ejsVectorTest) (prepare, load time.Duration, err error) {
	start := time.Now()
	code, err := preparePlayer(t.Context(), by, js)
	prepare = time.Since(start)
	if err != nil {
		return prepare, 0, fmt.Errorf("preparing: %w", err)
	}
	p := new(players)
	start = time.Now()
	err = p.load(tc.Player, code)
	load = time.Since(start)
	if err != nil {
		return prepare, load, fmt.Errorf("loading: %w", err)
	}
	defer func() {
		if l := p.take(tc.Player); l != nil {
			l.engine.Close()
		}
	}()
	in := wire.SolveIn{Player: tc.Player}
	want := wire.SolveOut{Sigs: map[string]string{}, Ns: map[string]string{}}
	for _, s := range tc.Sig {
		in.Sigs = append(in.Sigs, s.In)
		want.Sigs[s.In] = s.Want
	}
	for _, s := range tc.N {
		in.Ns = append(in.Ns, s.In)
		want.Ns[s.In] = s.Want
	}
	got, err := p.solve(t.Context(), in)
	if err != nil {
		return prepare, load, fmt.Errorf("solving: %w", err)
	}
	if !maps.Equal(got.Sigs, want.Sigs) || !maps.Equal(got.Ns, want.Ns) {
		return prepare, load, fmt.Errorf("the answers are %q, want %q", got, want)
	}
	return prepare, load, nil
}

// TestEjsPortVectors is the gate for the Go port of ejs
// (internal/cipher/extractor.go), over every player body present. The tally of
// ejs on the same vectors is ejs's own; the port must equal it, which on the
// bodies upstream marks as passing means every pair.
func TestEjsPortVectors(t *testing.T) {
	checkEjsVectors(t, wire.ByPort, func(string) bool { return true })
}

// TestEjsVectors is the same gate for ejs itself on this engine. It takes about
// 10 s for each body, so it checks cb017549 only; MOOMBOX_EJS_VECTORS_ALL=1 has
// it check every body present.
func TestEjsVectors(t *testing.T) {
	all := os.Getenv("MOOMBOX_EJS_VECTORS_ALL") == "1"
	checkEjsVectors(t, wire.ByEjs, func(player string) bool { return all || player == "cb017549" })
}

// TestEjsVectorsAreWellFormed: every test names a player, known variants and
// at least one pair, so a hand edit or a regeneration that drops something
// fails here rather than silently testing less. It also holds the one entry
// CI can always run, cb017549's main variant.
func TestEjsVectorsAreWellFormed(t *testing.T) {
	vec := readEjsVectors(t)
	haveFixture := false
	for i, tc := range vec.Tests {
		if len(tc.Player) < 8 || len(tc.Variants) == 0 || len(tc.N)+len(tc.Sig) == 0 || tc.Source == "" {
			t.Errorf("test %d (%s): player, source, variants or pairs missing", i, tc.Player)
		}
		for _, v := range tc.Variants {
			if vec.Variants[v] == "" {
				t.Errorf("test %d (%s): variant %q has no path", i, tc.Player, v)
			}
		}
		if tc.Player == "cb017549" && len(tc.Sig) > 0 && len(tc.N) > 0 {
			haveFixture = true
		}
	}
	if !haveFixture {
		t.Error("no n and sig pairs for cb017549, the fixture CI fetches")
	}
}
