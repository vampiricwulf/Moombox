package wire

import (
	"os"
	"strings"
	"testing"

	"github.com/vampiricwulf/Moombox/internal/treeguard"
)

// TestMain runs the package's tests through treeguard.Run, which fails the
// run when they leave a file in this directory.
func TestMain(m *testing.M) { os.Exit(treeguard.Run(m)) }

// A script puts into its error text what it likes, and as much as it likes.
func TestTheTextOfAnErrorIsOneShortLine(t *testing.T) {
	for _, c := range []struct{ name, text, want string }{
		{"short", "no token function", "no token function"},
		{"several lines", "TypeError: no\r\n    at f (<eval>:1:2)\n\tat g\n", "TypeError: no at f (<eval>:1:2) at g"},
		{"too long", strings.Repeat("ü", 100_000), strings.Repeat("ü", 300)},
		{"a space where it is cut", strings.Repeat("ü", 299) + " b", strings.Repeat("ü", 299)},
		{"what a terminal obeys", "\x1b[2Jgone\x00\u202e\u2028end", "[2Jgone end"},
		{"bytes that are no text", "a\xffb", "a\uFFFDb"},
		{"nothing", " \n", ""},
		{"nothing for a megabyte", strings.Repeat("\n", 1<<20) + "too late", ""},
	} {
		if got := NewError(KindScript, c.text); got.Kind != KindScript || got.Text != c.want {
			t.Errorf("%s: %+q of kind %q, want %+q", c.name, got.Text, got.Kind, c.want)
		}
	}
}

// The text goes into the log, which must not hold a token, a challenge or what
// YouTube knows about the visitor. Those here are made up.
func TestTheTextOfAnErrorHoldsNoSecret(t *testing.T) {
	const visitor, token = "CgtNYWRlVXAxMjM0NSj-_7q8BjIKCgJERRIEEgAgSA%3D%3D", "MnRoaXMvaXMrbWFkZS91cCthbmQvb25seS9hL3Rlc3Q+Lz8/Lz4="
	for _, c := range []struct{ text, want string }{
		{"CanvasRenderingContext2D is not defined", "CanvasRenderingContext2D is not defined"},
		{strings.Repeat("a", 31) + " " + strings.Repeat("b", 32) + ".", strings.Repeat("a", 31) + " …."},
		{"no '" + visitor + "' in\n" + token, "no '…' in …"},
		{strings.Repeat(token, 1000) + " is long", "… is long"},
	} {
		if got := NewError(KindScript, c.text).Text; got != c.want {
			t.Errorf("%.80q became %q, want %q", c.text, got, c.want)
		}
	}
	// Wherever it begins, also just before the place where the text is cut.
	for before := range 310 {
		text := strings.Repeat("ü", before)
		want := []rune(text + "… and more")
		want = want[:min(len(want), 300)]
		got := NewError(KindScript, text+visitor+" and more").Text
		if got != strings.TrimSuffix(string(want), " ") {
			t.Fatalf("a secret after %d characters became %q", before, strings.TrimLeft(got, "ü"))
		}
	}
	// Also where nobody reads on.
	for before := maxRead - 100; before < maxRead+10; before++ {
		if got := NewError(KindScript, strings.Repeat("\n", before)+visitor+visitor).Text; got != "…" && got != "" {
			t.Fatalf("a secret after %d empty lines became %q", before, got)
		}
	}
}
