package cipher

import (
	"errors"
	"testing"
)

// TestSentinelsAreDistinct sanity-checks that each sentinel only matches
// itself — guards against accidental aliasing if a future refactor
// collapses two sentinels into one.
func TestCipherSentinelsAreDistinct(t *testing.T) {
	all := []error{
		ErrExtractorMismatch,
		ErrPlayerJSFetch,
		ErrInputRequired,
	}
	for i, a := range all {
		for j, b := range all {
			if i == j {
				continue
			}
			if errors.Is(a, b) {
				t.Errorf("sentinel aliasing: %v should not match %v", a, b)
			}
		}
	}
}
