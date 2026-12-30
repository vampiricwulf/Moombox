//go:build !linux

package jshost

import (
	"errors"
	"io/fs"
	"os"
	"time"
)

// SelfPath returns the path of the program that runs. An update renames that before it
// puts the new one there, so for a moment there is none.
func SelfPath() (string, error) {
	path, err := executable()
	if errors.Is(err, fs.ErrNotExist) {
		time.Sleep(250 * time.Millisecond)
		path, err = executable()
	}
	return path, err
}

func executable() (string, error) {
	path, err := os.Executable()
	if err == nil {
		_, err = os.Stat(path)
	}
	return path, err
}
