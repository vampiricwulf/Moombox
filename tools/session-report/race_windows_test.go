//go:build race

package main

// raceEnabled is true in a `go test -race` build, which has more memory that nobody has
// touched: that of the detector.
const raceEnabled = true
