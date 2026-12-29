package worker

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/vampiricwulf/Moombox/internal/database"
	"github.com/vampiricwulf/Moombox/internal/notifications/notificationtest"
)

// TestRateLimitHeldReadsTheBacklogHold pins the read the feed walk asks
// (monitor.FeedMonitor.RateLimitHeld, wave FC): true while a rate-limit
// hold stands, false before one is placed and once it has run out — and the
// read clears nothing, so the sweep that finds the hold run out still saves
// and logs it (rateLimitGateClosed).
//
// Mutants: answering rateHeld alone fails the run-out row (true past the
// hour); answering the instant alone fails the restored-then-cleared row;
// clearing the hold on the read fails the sweep's run-out report.
func TestRateLimitHeldReadsTheBacklogHold(t *testing.T) {
	var saved []time.Time
	s := &Scheduler{log: discardLogger{}}
	s.RecordRateLimitHold(func(until time.Time) { saved = append(saved, until) })
	t0 := time.Now()
	if s.RateLimitHeld(t0) {
		t.Fatal("held before any hold was placed")
	}
	s.holdForRateLimit(t0, time.Hour)
	if !s.RateLimitHeld(t0.Add(59 * time.Minute)) {
		t.Error("not held inside the hour")
	}
	if s.RateLimitHeld(t0.Add(time.Hour)) {
		t.Error("held once the hour has run out")
	}
	if s.rateLimitGateClosed(t0.Add(time.Hour)) || len(saved) != 2 || !saved[1].IsZero() {
		t.Errorf("the sweep after the read saved %v, want the run-out (zero) report after the hold's", saved)
	}
	s.rateMu.Lock()
	s.rateLimitedUntil = t0.Add(2 * time.Hour) // a stale instant, the hold cleared
	s.rateMu.Unlock()
	if s.RateLimitHeld(t0.Add(time.Hour + time.Minute)) {
		t.Error("held by an instant whose hold the sweep cleared")
	}
}

// TestYouTubeHeld: YouTube holds Moombox off while the rate-limit hold stands, and
// while a captcha spell is open. Asking changes nothing: the sweep after it still
// finds the hold run out and saves that, and nobody is told anything.
//
// Mutants: ask only one of the two; clear the hold or the spell when asked.
func TestYouTubeHeld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var saved []time.Time
		rec := notificationtest.New()
		w := &DownloadWorker{scheduler: &Scheduler{log: discardLogger{}}, captcha: newCaptchaAlert(rec, discardLogger{})}
		w.scheduler.RecordRateLimitHold(func(until time.Time) { saved = append(saved, until) })
		want := func(when string, held bool) {
			t.Helper()
			for range 2 {
				if got := w.YouTubeHeld(); got != held {
					t.Errorf("%s: YouTubeHeld = %v, want %v", when, got, held)
				}
			}
		}
		want("before anything", false)
		w.scheduler.holdForRateLimit(time.Now(), time.Hour)
		want("in the hour of a rate limit", true)
		w.captcha.raise(&database.Job{ID: "c1", VideoID: "vid1"})
		want("with a captcha in it", true)
		time.Sleep(time.Hour)
		want("with the captcha alone", true)
		w.captcha.clear()
		want("after both", false)

		if len(saved) != 1 || w.scheduler.rateLimitGateClosed(time.Now()) || len(saved) != 2 || !saved[1].IsZero() {
			t.Errorf("the hold was saved as %v, want when it runs out, and that it has once a sweep finds that", saved)
		}
		if n := len(rec.Calls()); n != 2 {
			t.Errorf("%d messages, want the captcha's two", n)
		}
	})
}
