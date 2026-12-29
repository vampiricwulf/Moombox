//go:build forced403

package engine

import (
	"net/http"
	"sync"
)

// forced403At says which of the segments that a downloader is served counts as refused.
// With segments of 5 s it comes after 25 minutes at the live edge, when the recording has
// long settled.
const forced403At = 300

// forced403 reads one served segment as refused, in the whole life of the program: the
// 300th of the first downloader that gets so far. A capture has to go on recording
// after that. Only the proof of this before a release is built with the tag.
//
// Whatever looks at the answer from here on sees what it sees of a real 403. doRequest is
// before this: after a real one it asks once more, with the session's cookies, if there
// are any.
func (d *SegmentDownloader) forced403(segURL string, resp *http.Response) {
	playlist := d.opts.IsHls && segURL == applyPoTokenQuery(d.getBaseURL(), d.getPoToken())
	if resp.StatusCode >= 300 || playlist || !forced.isDue(d) {
		return
	}
	// The only trace: a capture says nothing of a single refusal at the live edge.
	d.logger.Warn("[Downloader] forced 403: a segment that was served counts as refused", "segment", forced403At)
	resp.Body.Close()
	resp.Body = http.NoBody // or the media would be taken for the server's reason
	resp.StatusCode = http.StatusForbidden
}

// forcedCount is what forced403 knows of all downloaders.
type forcedCount struct {
	mu     sync.Mutex
	done   bool
	served map[*SegmentDownloader]int
}

var forced forcedCount

// isDue counts a segment that d was served and reports whether it is the one.
func (c *forcedCount) isDue(d *SegmentDownloader) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done {
		return false
	}
	if c.served == nil {
		c.served = map[*SegmentDownloader]int{}
	}
	c.served[d]++
	if c.served[d] < forced403At {
		return false
	}
	c.done, c.served = true, nil
	return true
}
