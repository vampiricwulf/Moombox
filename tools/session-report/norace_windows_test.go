//go:build !race

package main

// raceEnabled is false in an ordinary build, see race_windows_test.go.
const raceEnabled = false
