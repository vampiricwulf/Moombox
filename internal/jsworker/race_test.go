//go:build race

package jsworker

// raceEnabled is true in a `go test -race` build, where the script engine is
// about 30 times slower.
const raceEnabled = true
