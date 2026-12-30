//go:build race

package jshost_test

// raceEnabled is true in a `go test -race` build, where the BotGuard page is about 30
// times slower.
const raceEnabled = true
