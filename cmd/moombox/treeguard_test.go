package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vampiricwulf/Moombox/internal/jsworker"
	"github.com/vampiricwulf/Moombox/internal/treeguard"
)

// youTubeAsked is how often a test has tried to reach YouTube.
var youTubeAsked atomic.Int32

// TestMain runs the package's tests through treeguard.Run, which fails the
// run when they leave a file in this directory. Before that it sets GORACE so
// the helper processes these tests re-run this binary as skip the race
// runtime's sleep at exit (atexit_sleep_ms, 1000 by default): under -race
// each one cost over a second for that sleep alone. A race a helper hits is
// still reported as it happens and still fails it; only the second's wait
// for a report from another goroutine still running at exit goes.
//
// Started the way Moombox starts a script worker, this program is a real one.
//
// The tests are kept off the network: every request to another computer goes to a proxy that
// refuses it at once. And they are kept out of the user's folders (ownFolders).
func TestMain(m *testing.M) {
	if jsworker.Requested(os.Args) {
		os.Exit(jsworker.Main("test", os.Args))
	}
	removeFolders, err := ownFolders()
	if err != nil {
		fmt.Fprintln(os.Stderr, "keeping the tests out of the user's folders:", err)
		os.Exit(1)
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "www.youtube.com:443" {
			youTubeAsked.Add(1)
		}
		http.Error(w, "the tests do not reach the network", http.StatusBadGateway)
	}))
	for name, value := range map[string]string{"HTTPS_PROXY": proxy.URL, "HTTP_PROXY": proxy.URL, "NO_PROXY": "", "REQUEST_METHOD": ""} {
		if err := os.Setenv(name, value); err != nil {
			fmt.Fprintln(os.Stderr, "keeping the tests off the network:", err)
			os.Exit(1)
		}
	}
	if g := os.Getenv("GORACE"); !strings.Contains(g, "atexit_sleep_ms") {
		os.Setenv("GORACE", strings.TrimSpace(g+" atexit_sleep_ms=0"))
	}
	code := treeguard.Run(m)
	removeFolders()
	os.Exit(code)
}

// ownFolders gives the tests, and every program that they start, one empty folder in place
// of all of the user's. A test that starts main() gets the whole program when something is
// wrong, and whoever runs the tests may have a Moombox of their own: the program would
// delete what an older version of it uses.
func ownFolders() (remove func(), err error) {
	const marker = "MOOMBOX_TEST_FOLDER"
	if os.Getenv(marker) != "" { // a program that a test has started has them already
		return func() {}, nil
	}
	folder, err := os.MkdirTemp(os.Getenv("GOTMPDIR"), "moombox-test-")
	if err != nil {
		return nil, err
	}
	for _, name := range []string{marker, "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CACHE_HOME", "TMPDIR", "TMP", "TEMP"} {
		if err := os.Setenv(name, folder); err != nil {
			return nil, err
		}
	}
	return func() { _ = os.RemoveAll(folder) }, nil
}
