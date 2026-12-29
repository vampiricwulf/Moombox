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
		{"a space where it is cut", strings.Repeat("a", 299) + " b", strings.Repeat("a", 299)},
		{"what a terminal obeys", "\x1b[2Jgone\x00\u202e\u2028end", "[2Jgone end"},
		{"bytes that are no text", "a\xffb", "a\uFFFDb"},
		{"nothing", " \n", ""},
	} {
		if got := NewError(KindScript, c.text); got.Kind != KindScript || got.Text != c.want {
			t.Errorf("%s: %+q of kind %q, want %+q", c.name, got.Text, got.Kind, c.want)
		}
	}
}
