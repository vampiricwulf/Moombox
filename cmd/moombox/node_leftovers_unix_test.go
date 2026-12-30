//go:build unix

package main

import (
	"os"
	"path/filepath"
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
	root := leftoverTree(t, []string{"cache/", "temp/yt-cipher/"})
	pipe := filepath.Join(root, "temp", "yt-cipher", "player_cache")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		removeNodeLeftovers(filepath.Join(root, "cache"), false, &leftoverLog{})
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
}
