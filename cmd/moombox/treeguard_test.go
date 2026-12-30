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
// refuses it at once.
func TestMain(m *testing.M) {
	if jsworker.Requested(os.Args) {
		os.Exit(jsworker.Main("test", os.Args))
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
	os.Exit(treeguard.Run(m))
}
