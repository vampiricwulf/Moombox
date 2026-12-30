//go:build !forced403

package engine

import "net/http"

// forced403 does nothing. A build with the tag of that name makes a capture meet one
// 403, see forced403_on.go.
func (*SegmentDownloader) forced403(string, *http.Response) {}
