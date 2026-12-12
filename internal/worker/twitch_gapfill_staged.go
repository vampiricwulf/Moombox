package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/vampiricwulf/Moombox/internal/utils"
)

// Footage of a live Twitch capture's missed stretches, fetched from the archive
// VOD while the stream is live, waits in <staging>/gapfill/ until the finished
// job takes it. It can be the only copy: the streamer may delete the VOD at any
// time. So every doubt here is answered by keeping the files.
//
// Each stretch has a directory of its own, gapfill/<n>/, with its media and a
// record of what the media holds. The directory is neither a seg_N part nor
// root media, so part discovery, Mux and Resume do not see it.
const (
	gapFillDir   = "gapfill"
	gapMediaFile = "media.bin"
	gapSpanFile  = "span.json"
	// gapDoneFile in gapfill/ says no unadded footage was left there, so what
	// remains is only waiting to be removed.
	gapDoneFile = "done"
)

// gapFillMinRemainder is the smallest remainder of a partly staged hole worth a
// stretch of its own.
const gapFillMinRemainder = 2 * time.Second

// stagedSpan is one stretch's record (gapSpanFile).
type stagedSpan struct {
	Span        gapSpan `json:"span"`
	StreamStart string  `json:"streamStart"` // RFC3339: which broadcast this is
	VodID       string  `json:"vodId"`
	Variant     string  `json:"variant"`
	Width       int     `json:"width,omitempty"`
	Height      int     `json:"height,omitempty"`
	FPS         float64 `json:"fps,omitempty"`
	VodFromSec  float64 `json:"vodFromSec"`
	VodToSec    float64 `json:"vodToSec"`
	NextSec     float64 `json:"nextSec"`          // VOD offset of the next segment to fetch
	MapURI      string  `json:"mapUri,omitempty"` // init segment last written
	Bytes       int64   `json:"bytes"`            // media length this record vouches for
	Duration    float64 `json:"duration"`
	RefusedSec  float64 `json:"refusedSec,omitempty"`
	// Refused are the VOD ranges [from, to) of the segments left out of the
	// media because the VOD refuses them, adjacent ones merged (fetchSpan).
	// The stretch's chat drops the comments inside them and closes those the
	// mux closes (placeStretchChat).
	Refused [][2]float64 `json:"refused,omitempty"`
	// MediaFromSec is the VOD offset of the first segment written to the
	// media, time 0 of the part it becomes (mediaBase). 0 in a record staged
	// before it was kept, or with no media yet.
	MediaFromSec float64 `json:"mediaFromSec,omitempty"`
	// ChatToSec is the VOD offset the stretch's chat file (stagedChatName)
	// covers to; 0 when it has none.
	ChatToSec float64 `json:"chatToSec,omitempty"`
	Muted     int     `json:"muted,omitempty"`
	MuxFails  int     `json:"muxFails,omitempty"`
	Complete  bool    `json:"complete,omitempty"`
	// Added: the job has this footage; what is left here only waits to be
	// removed (removeAddedSpans).
	Added bool `json:"added,omitempty"`
	// Checked is the trust checks' result: VOD length, time since the
	// broadcast's start, timestamp difference.
	Checked string `json:"checked,omitempty"`

	dir string
}

// createStagedSpan makes a new directory for s and writes its record.
//
// A done marker still here is from a removal that was cut short. Left in place
// it would mark the new stretch as already added, so the removal is finished
// first, plan files included, and no stretch is made if it cannot be.
func createStagedSpan(stagingDir string, s stagedSpan) (*stagedSpan, error) {
	root := filepath.Join(stagingDir, gapFillDir)
	if gapFillDone(stagingDir) {
		if err := finishGapRemoval(stagingDir); err != nil {
			return nil, fmt.Errorf("clear added gap footage: %w", err)
		}
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	dirs, err := gapSpanDirs(stagingDir)
	if err != nil {
		return nil, err
	}
	n := 0
	for _, d := range dirs {
		if i, err := strconv.Atoi(filepath.Base(d)); err == nil {
			n = max(n, i)
		}
	}
	s.dir = filepath.Join(root, strconv.Itoa(n+1))
	// Mkdir, not MkdirAll: a directory already there is someone's footage.
	if err := os.Mkdir(s.dir, 0o755); err != nil {
		return nil, err
	}
	if err := s.save(); err != nil {
		_ = os.Remove(s.dir)
		return nil, err
	}
	return &s, nil
}

// gapSpanDirs lists the stretches' directories. No gapfill/ is none.
func gapSpanDirs(stagingDir string) ([]string, error) {
	root := filepath.Join(stagingDir, gapFillDir)
	entries, err := readGapDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, filepath.Join(root, e.Name()))
		}
	}
	return dirs, nil
}

// readSpanRecord reads the record in dir. One that decodes to no span is an
// error too: createStagedSpan never writes it, so the file is damaged.
func readSpanRecord(dir string) (*stagedSpan, error) {
	data, err := os.ReadFile(filepath.Join(dir, gapSpanFile))
	if err != nil {
		return nil, err
	}
	s := &stagedSpan{}
	if err := json.Unmarshal(data, s); err != nil {
		return nil, err
	}
	if s.Span == (gapSpan{}) || s.Bytes < 0 {
		return nil, errors.New("the record names no span")
	}
	s.dir = dir
	return s, nil
}

// stagedGapRead is what readStagedSpans found.
type stagedGapRead struct {
	Spans []*stagedSpan // usable and not yet added, by FromMs
	// Unread are directories whose media may be footage but whose record is
	// missing, damaged, or vouches for media that is not there or cannot be
	// checked. The cause may pass, so they are neither added nor deleted.
	Unread []string
	// Foreign are directories of another broadcast's footage, left out on
	// purpose.
	Foreign []string
	Err     error // gapfill/ could not be listed: the rest is empty, not complete
}

// readStagedSpans reads the stretches waiting to be added to the broadcast that
// began at streamStart, and reports what it left out. One marked added, and all
// of them once the done marker is there, are no longer waiting.
func readStagedSpans(stagingDir, streamStart string) stagedGapRead {
	var out stagedGapRead
	if gapFillDone(stagingDir) {
		return out
	}
	dirs, err := gapSpanDirs(stagingDir)
	if err != nil {
		out.Err = err
		return out
	}
	for _, dir := range dirs {
		s, footage := inspectSpanDir(dir)
		switch {
		case s == nil && footage:
			out.Unread = append(out.Unread, dir)
		case s == nil || s.Added:
		case !sameInstant(s.StreamStart, streamStart):
			out.Foreign = append(out.Foreign, dir)
		default:
			out.Spans = append(out.Spans, s)
		}
	}
	sortStagedSpans(out.Spans)
	return out
}

// inspectSpanDir judges one stretch's directory, for the reader and the keep
// alike. s is its record, nil when that or the media it vouches for cannot be
// relied on. footage says the directory holds media not yet added to the job,
// or may: whatever cannot be read counts, since a no here gets it deleted.
func inspectSpanDir(dir string) (s *stagedSpan, footage bool) {
	s, err := readSpanRecord(dir)
	if err == nil && (s.Added || s.Bytes == 0) {
		return s, false
	}
	fi, statErr := statGapMedia(filepath.Join(dir, gapMediaFile))
	if err == nil {
		if statErr != nil || fi.Size() < s.Bytes {
			return nil, true
		}
		return s, true
	}
	if os.IsNotExist(statErr) || statErr == nil && fi.Size() == 0 {
		return nil, false // a directory killed before its first segment
	}
	return nil, true
}

func sortStagedSpans(spans []*stagedSpan) {
	slices.SortStableFunc(spans, func(a, b *stagedSpan) int { return int(a.Span.FromMs - b.Span.FromMs) })
}

// appendMedia adds data after the media the record vouches for, cutting off
// what a kill left beyond it, and flushes it. The record on disk vouches for
// data only once save has run. The file is closed again each time, so that no
// handle keeps a Reinitialize from deleting it on Windows.
func (s *stagedSpan) appendMedia(data []byte) (err error) {
	f, err := os.OpenFile(filepath.Join(s.dir, gapMediaFile), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err == nil {
			s.Bytes += int64(len(data))
		}
	}()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if fi.Size() < s.Bytes {
		// Truncate would fill the difference with zeros.
		return fmt.Errorf("the staged media holds %d bytes, its record says %d", fi.Size(), s.Bytes)
	}
	if err := f.Truncate(s.Bytes); err != nil {
		return err
	}
	if _, err := io.NewOffsetWriter(f, s.Bytes).Write(data); err != nil {
		return err
	}
	return f.Sync()
}

// save writes the record.
func (s *stagedSpan) save() error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return utils.WriteFileAtomic(filepath.Join(s.dir, gapSpanFile), data, 0o644)
}

// coveredToMs is how far into its span the stretch's media reaches. It is
// measured back from the span's end, which is the next part's exact start: the
// cut begins some seconds ahead of the span (spanRange), so measuring from the
// start would claim footage that is not there. Only an open end (ToMs 0) has
// nothing to measure from.
func (s *stagedSpan) coveredToMs() int64 {
	if s.Complete {
		return s.Span.ToMs
	}
	if s.Span.ToMs == 0 {
		return s.Span.FromMs + int64(math.Round(max(0, s.NextSec-s.VodFromSec)*1000))
	}
	at := s.Span.ToMs - int64(math.Round((s.VodToSec-s.NextSec)*1000))
	return min(max(at, s.Span.FromMs), s.Span.ToMs)
}

// spanWork is one stretch to fetch.
type spanWork struct {
	Span   gapSpan
	Resume *stagedSpan // nil: a new directory
}

// remainingSpans is what is left to fetch of wanted, by FromMs: each wanted
// span less what staged holds of it, and the unfinished staged spans a wanted
// one still covers. A hole that grew gets a new span for the part it grew by;
// the staged one is never changed. An unfinished span counts here as holding
// all of its own, since resuming it fetches the rest.
func remainingSpans(wanted []gapSpan, staged []*stagedSpan) []spanWork {
	staged = slices.Clone(staged)
	sortStagedSpans(staged)
	var out []spanWork
	for _, s := range staged {
		if !s.Complete && slices.ContainsFunc(wanted, func(w gapSpan) bool {
			return s.Span.FromMs < w.endMs() && w.FromMs < s.Span.endMs()
		}) {
			out = append(out, spanWork{Span: s.Span, Resume: s})
		}
	}
	for _, w := range wanted {
		from := w.FromMs
		add := func(to int64) {
			whole := from == w.FromMs && to == w.endMs()
			if to <= from || (!whole && to-from < gapFillMinRemainder.Milliseconds()) {
				return
			}
			piece := w
			piece.FromMs = from
			if to != w.endMs() {
				piece.ToMs = to
			}
			out = append(out, spanWork{Span: piece})
		}
		for _, s := range staged {
			if s.Span.endMs() <= from || s.Span.FromMs >= w.endMs() {
				continue
			}
			add(s.Span.FromMs)
			from = max(from, s.Span.endMs())
		}
		add(w.endMs())
	}
	slices.SortStableFunc(out, func(a, b spanWork) int { return int(a.Span.FromMs - b.Span.FromMs) })
	return out
}

// endMs is ToMs, with an open end past every time.
func (g gapSpan) endMs() int64 {
	if g.ToMs == 0 {
		return math.MaxInt64
	}
	return g.ToMs
}

// gapFillDone reports the done marker. One that cannot be read is not there,
// which keeps the footage.
func gapFillDone(stagingDir string) bool {
	_, err := os.Stat(filepath.Join(stagingDir, gapFillDir, gapDoneFile))
	return err == nil
}

// stagedGapFootage reports whether staging holds fetched footage that was not
// yet added to the job: the staging cleanup's keep (keepStagingForGapFill).
// What cannot be read counts (inspectSpanDir), and so does a gapfill/ that
// cannot be listed.
func stagedGapFootage(stagingDir string) bool {
	if gapFillDone(stagingDir) {
		return false
	}
	dirs, err := gapSpanDirs(stagingDir)
	if err != nil {
		return true
	}
	return slices.ContainsFunc(dirs, func(dir string) bool {
		_, footage := inspectSpanDir(dir)
		return footage
	})
}

// pruneToGapFill deletes everything in a staging dir but gapfill/ and, with
// keepChat, the chat capture. pruned reports whether anything went.
func pruneToGapFill(stagingDir string, keepChat bool) (pruned bool, err error) {
	return pruneStaging(stagingDir, true, keepChat)
}

// removeGapEntry is os.RemoveAll, readGapDir lists gapfill/ and statGapMedia
// reads its media's size: variables so a test can make each fail the way a
// Windows handle does.
var (
	removeGapEntry = os.RemoveAll
	readGapDir     = os.ReadDir
	statGapMedia   = os.Stat
)

// removeAddedSpans deletes the stretches that were added to the job, and no
// other. Each is marked added in its own record first, so that one whose
// removal is cut short is never read as footage again. When no unadded footage
// is left, readable or not, the rest of gapfill/ goes too, plan files included.
//
// Footage left behind is not an error: stagedGapFootage tells the caller. An
// error means a mark or a removal failed; the other stretches are still done.
func removeAddedSpans(stagingDir string, added []*stagedSpan) error {
	var errs []error
	for _, s := range added {
		errs = append(errs, s.removeAdded())
	}
	if !stagedGapFootage(stagingDir) {
		errs = append(errs, finishGapRemoval(stagingDir))
	}
	return errors.Join(errs...)
}

// removeAdded marks s added and deletes its directory, the record last: media
// that outlived it (a locked file) would read as footage without a record.
func (s *stagedSpan) removeAdded() error {
	s.Added = true
	if err := s.save(); err != nil {
		s.Added = false
		return fmt.Errorf("mark the staged stretch added: %w", err)
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Name() != gapSpanFile {
			if err := removeGapEntry(filepath.Join(s.dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return os.RemoveAll(s.dir)
}

// finishGapRemoval deletes gapfill/ when none of it is needed any more. The
// done marker is written first and goes last, so a removal cut short is not
// read as footage still to add.
func finishGapRemoval(stagingDir string) error {
	root := filepath.Join(stagingDir, gapFillDir)
	if _, err := os.Stat(root); os.IsNotExist(err) {
		return nil
	}
	done := filepath.Join(root, gapDoneFile)
	if err := utils.WriteFileAtomic(done, nil, 0o644); err != nil {
		return err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		if e.Name() != gapDoneFile {
			errs = append(errs, removeGapEntry(filepath.Join(root, e.Name())))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if err := os.Remove(done); err != nil {
		return err
	}
	return os.Remove(root)
}
