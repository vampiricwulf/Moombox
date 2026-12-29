//go:build unix

package main

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

// TestNodeLeftoversDoNotWaitForAPipe: in a temporary folder that belongs to all users,
// anybody can put a pipe where the players' folder is looked for. Whoever opens a pipe to
// read it waits for somebody who writes into it, and that can be forever.
//
// Mutant: the check that it is a folder removed.
func TestNodeLeftoversDoNotWaitForAPipe(t *testing.T) {
	for _, place := range []string{"temp/yt-cipher", "temp/yt-cipher/player_cache"} {
		t.Run(place, func(t *testing.T) {
			root := leftoverTree(t, []string{"cache/Moombox/players/player_cache/", filepath.Dir(place) + "/"})
			pipe := filepath.Join(root, place)
			if err := syscall.Mkfifo(pipe, 0o600); err != nil {
				t.Fatal(err)
			}
			log := &leftoverLog{}
			done := make(chan struct{})
			go func() {
				defer close(done)
				removeNodeLeftovers(filepath.Join(root, "cache"), log)
			}()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Error("it waits for somebody who writes into the pipe")
				if writer, err := os.OpenFile(pipe, os.O_WRONLY, 0); err == nil { // now it goes on
					writer.Close()
				}
				<-done
			}
			if want := []string{"cache/Moombox/players/player_cache/", place}; !slices.Equal(filesBelow(t, root), want) {
				t.Errorf("left are %q and not %q", filesBelow(t, root), want)
			}
			if len(log.lines) != 1 {
				t.Errorf("logged %q, want one line", log.lines)
			}
		})
	}
}
