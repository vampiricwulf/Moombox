package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/connectivity"
	"github.com/vampiricwulf/Moombox/internal/notifications/notificationtest"
)

// fakeTimer is the injected clock. It records the delay it was asked for and
// fires only when the test says so, which is what makes a window of minutes
// testable without waiting it out: the assertion is that nothing fired, and
// the delay the alerter ASKED for is asserted separately.
type fakeTimer struct {
	d       time.Duration
	f       func()
	stopped bool
}

func (t *fakeTimer) Stop() bool {
	was := t.stopped
	t.stopped = true
	return !was
}

func (t *fakeTimer) fire() {
	if !t.stopped {
		t.f()
	}
}

type fakeClock struct{ timers []*fakeTimer }

func (c *fakeClock) after(d time.Duration, f func()) stoppableTimer {
	t := &fakeTimer{d: d, f: f}
	c.timers = append(c.timers, t)
	return t
}

func (c *fakeClock) last(t *testing.T) *fakeTimer {
	t.Helper()
	if len(c.timers) == 0 {
		t.Fatal("no timer was scheduled — the alerter fired (or did nothing) instead of debouncing")
	}
	return c.timers[len(c.timers)-1]
}

// outageHarness drives an outageAlerts with a clock the test sets and the
// fakeClock for the coalescing window, so "the link stayed up
// for two minutes" is one fire() rather than two minutes.
type outageHarness struct {
	a   *outageAlerts
	rec *notificationtest.Recorder
	clk *fakeClock
	now time.Time
}

func newOutageHarness(t *testing.T) *outageHarness {
	t.Helper()
	h := &outageHarness{rec: notificationtest.New(), clk: &fakeClock{}, now: time.Date(2026, 10, 10, 9, 0, 0, 0, time.UTC)}
	h.a = newOutageAlerts(h.rec, &nopLogger{}, h.clk.after, func() time.Time { return h.now })
	return h
}

// down and up advance the clock by d and then report the transition.
func (h *outageHarness) down(d time.Duration) { h.now = h.now.Add(d); h.a.onState(false) }
func (h *outageHarness) up(d time.Duration)   { h.now = h.now.Add(d); h.a.onState(true) }

func (h *outageHarness) alerts() int { return len(h.rec.ByEvent("connectivity_restored")) }

// TestShortOutageSendsNoAlert: an outage under connectivity.MinOutage is a
// blip — the engines rode it out and the monitors re-checked on the restore —
// and sends nothing, however long the link then stays up.
//
// Mutant: report sending whatever the time offline.
func TestShortOutageSendsNoAlert(t *testing.T) {
	h := newOutageHarness(t)
	h.down(0)
	h.up(connectivity.MinOutage - time.Second)
	h.clk.last(t).fire()
	if n := h.alerts(); n != 0 {
		t.Fatalf("%d Outage Alerts for a %v outage, want none under the %v minimum", n, connectivity.MinOutage-time.Second, connectivity.MinOutage)
	}
}

// TestOutageReportedOnceTheLinkStaysUp: an outage past the minimum is
// reported, once, when the link has stayed up for the coalescing window — not
// at the restore — with its start, end and time offline.
//
// Mutants: sending at the restore (no window); arming the window with the
// wrong delay; a single outage carrying a Flaps field.
func TestOutageReportedOnceTheLinkStaysUp(t *testing.T) {
	h := newOutageHarness(t)
	h.down(0)
	start := h.now
	h.up(90 * time.Second)
	end := h.now
	if n := h.alerts(); n != 0 {
		t.Fatalf("%d Outage Alerts at the restore itself, want none until the link has stayed up", n)
	}
	if d := h.clk.last(t).d; d != outageCoalesceWindow {
		t.Errorf("coalescing window = %v, want %v", d, outageCoalesceWindow)
	}
	h.clk.last(t).fire()
	calls := h.rec.ByEvent("connectivity_restored")
	if len(calls) != 1 {
		t.Fatalf("%d Outage Alerts, want 1", len(calls))
	}
	c := calls[0]
	for name, want := range map[string]string{
		"Started":  "<t:" + strconv.FormatInt(start.Unix(), 10) + ":f>",
		"Ended":    "<t:" + strconv.FormatInt(end.Unix(), 10) + ":f>",
		"Duration": "1m30s",
	} {
		if got, _ := c.Field(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if v, ok := c.Field("Flaps"); ok {
		t.Errorf("a single outage carries Flaps = %q", v)
	}
}

// TestFlappingLinkCoalescesIntoOneAlert is W27-11: a link that drops two
// polls in three cycled the monitor every ~15 s, and every restore sent an
// Outage Alert. Restores each followed by a loss inside the window are one
// episode, reported once the link settles, with the flap count and the time
// offline summed — and a window armed by an earlier restore that runs out
// while the link is down again reports nothing mid-outage.
//
// Mutants: a restore reporting its own outage (twelve alerts, or a report
// mid-episode); a loss not disarming the window an earlier restore armed (the
// stale window reports the episode while the link is down); the flap count
// or the summed duration wrong.
func TestFlappingLinkCoalescesIntoOneAlert(t *testing.T) {
	h := newOutageHarness(t)
	start := h.now
	for i := range 12 {
		if i > 0 {
			h.down(10 * time.Second)
		} else {
			h.down(0)
		}
		h.up(5 * time.Second)
	}
	// The link drops again and stays down past every window armed so far.
	h.down(10 * time.Second)
	for _, tm := range h.clk.timers {
		tm.fire()
	}
	if n := h.alerts(); n != 0 {
		t.Fatalf("%d Outage Alerts while the link is still flapping, want none until it settles", n)
	}
	h.up(5 * time.Second)
	end := h.now
	h.clk.last(t).fire()

	calls := h.rec.ByEvent("connectivity_restored")
	if len(calls) != 1 {
		t.Fatalf("%d Outage Alerts for one flapping episode, want 1", len(calls))
	}
	c := calls[0]
	for name, want := range map[string]string{
		"Started":  "<t:" + strconv.FormatInt(start.Unix(), 10) + ":f>",
		"Ended":    "<t:" + strconv.FormatInt(end.Unix(), 10) + ":f>",
		"Duration": "1m5s",
		"Flaps":    "13",
	} {
		if got, _ := c.Field(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

// TestFlappingUnderTheMinimumSendsNoAlert: the minimum is on the time offline
// summed over the episode, so a burst of blips that adds up to less than a
// minute is no outage either.
//
// Mutant: report comparing the episode's span (Ended minus Started, 130 s
// here) instead of the time offline summed over it (50 s).
func TestFlappingUnderTheMinimumSendsNoAlert(t *testing.T) {
	h := newOutageHarness(t)
	h.down(0)
	h.up(10 * time.Second)
	for range 4 {
		h.down(20 * time.Second)
		h.up(10 * time.Second)
	}
	h.clk.last(t).fire()
	if n := h.alerts(); n != 0 {
		t.Fatalf("%d Outage Alerts for 50 s offline in all, want none", n)
	}
}

// TestLinkThatNeverSettlesIsStillReported: the window starts again at every
// restore, so without a bound a link flapping all afternoon would never be
// reported; an episode whose first restore is outageReportMaxWait old is
// reported at its next restore, and the next loss starts a new one.
//
// Mutants: the outageReportMaxWait arm removed, or the episode's first
// restore taken again at every restore (either way nothing is ever sent).
func TestLinkThatNeverSettlesIsStillReported(t *testing.T) {
	h := newOutageHarness(t)
	h.down(0)
	h.up(10 * time.Second)
	for h.alerts() == 0 && h.now.Sub(time.Date(2026, 10, 10, 9, 0, 0, 0, time.UTC)) < 2*outageReportMaxWait {
		h.down(5 * time.Second)
		h.up(10 * time.Second)
	}
	if n := h.alerts(); n != 1 {
		t.Fatalf("%d Outage Alerts for a link flapping %v, want 1 once the episode passed %v",
			n, h.now.Sub(time.Date(2026, 10, 10, 9, 0, 0, 0, time.UTC)), outageReportMaxWait)
	}
	if el := h.now.Sub(time.Date(2026, 10, 10, 9, 0, 0, 0, time.UTC)); el > outageReportMaxWait+time.Minute {
		t.Errorf("reported after %v, want at the first restore past %v", el, outageReportMaxWait)
	}
	// The next loss opens a fresh episode rather than extending the reported one.
	h.down(5 * time.Second)
	h.up(2 * time.Minute)
	h.clk.last(t).fire()
	if n := h.alerts(); n != 2 {
		t.Errorf("%d Outage Alerts after a fresh two-minute outage, want 2", n)
	}
}

// TestLongOutageWaitsOutTheWindowAndTakesItsBounce: outageReportMaxWait
// bounds a link that never settles, so it runs from the episode's first
// restore. Run from its first loss, it caught every single outage of half an
// hour or more at its own restore: the alert went out on the spot with no
// window armed, and the bounce that so often follows a long outage opened an
// episode of its own and sent a second alert minutes later. A 45-minute
// outage waits out the window like any other, and the bounce inside it is
// the same episode: one alert, its time offline summed, its flaps counted.
//
// Mutants: the bound measured from the episode's first loss (an alert at the
// 45-minute restore, then a second for the bounce); the bound taken only once
// the episode has flapped, still from its first loss (the alert goes at the
// bounce's restore, with no window for the next one).
func TestLongOutageWaitsOutTheWindowAndTakesItsBounce(t *testing.T) {
	h := newOutageHarness(t)
	h.down(0)
	start := h.now
	h.up(45 * time.Minute)
	if n := h.alerts(); n != 0 {
		t.Fatalf("%d Outage Alerts at the 45-minute outage's restore, want none until the link has stayed up for %v", n, outageCoalesceWindow)
	}
	if w := h.clk.last(t); w.stopped || w.d != outageCoalesceWindow {
		t.Fatalf("the restore armed window (%v, stopped %v), want an armed %v", w.d, w.stopped, outageCoalesceWindow)
	}
	h.down(20 * time.Second) // the link bounces inside the window
	h.up(90 * time.Second)
	end := h.now
	if n := h.alerts(); n != 0 {
		t.Fatalf("%d Outage Alerts at the bounce's restore, want none until the link has stayed up for %v", n, outageCoalesceWindow)
	}
	for _, tm := range h.clk.timers {
		tm.fire()
	}
	calls := h.rec.ByEvent("connectivity_restored")
	if len(calls) != 1 {
		t.Fatalf("%d Outage Alerts for a long outage and the bounce inside its window, want 1", len(calls))
	}
	c := calls[0]
	for name, want := range map[string]string{
		"Started":  "<t:" + strconv.FormatInt(start.Unix(), 10) + ":f>",
		"Ended":    "<t:" + strconv.FormatInt(end.Unix(), 10) + ":f>",
		"Duration": "46m30s",
		"Flaps":    "2",
	} {
		if got, _ := c.Field(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

// TestWindowThatEscapedItsStopReportsNothing: time.AfterFunc can enter its
// callback before the loss that stops it, so a window armed by one restore
// can run after the link dropped and came back again — with the next window
// armed. That stale callback must not report the episode early; only the
// current window does, once.
//
// Mutant: fire not checking the epoch it was armed under (the stale callback
// reports the episode the moment it runs, a window before it settles).
func TestWindowThatEscapedItsStopReportsNothing(t *testing.T) {
	h := newOutageHarness(t)
	h.down(0)
	h.up(2 * time.Minute)
	stale := h.clk.last(t)
	h.down(30 * time.Second)
	h.up(time.Minute)
	stale.f() // entered its callback before the loss stopped it
	if n := h.alerts(); n != 0 {
		t.Fatalf("%d Outage Alerts from a window the next loss had disarmed, want none until the current one runs", n)
	}
	h.clk.last(t).fire()
	if n := h.alerts(); n != 1 {
		t.Errorf("%d Outage Alerts once the current window ran, want 1", n)
	}
}

// TestStartupOnlineReportsNothing: the monitor's first word, and a repeat of
// online, end no outage.
func TestStartupOnlineReportsNothing(t *testing.T) {
	h := newOutageHarness(t)
	h.up(0)
	h.up(time.Minute)
	if len(h.clk.timers) != 0 || h.alerts() != 0 {
		t.Fatalf("online with no outage before it armed %d windows and sent %d alerts", len(h.clk.timers), h.alerts())
	}
}

// TestStopReportsAnOutageWaitingOutItsWindow: an outage that ended just before
// a shutdown is reported by the shutdown rather than never; one still running
// is not, and nothing is sent after stop — not even for an outage that, had
// the alerter been running, its restore would have reported on the spot.
//
// Mutants: stop dropping the pending episode instead of reporting it; onState
// not refusing a transition after stop (the post-stop episode, whose last
// restore comes outageReportMaxWait after its first, is reported at it).
func TestStopReportsAnOutageWaitingOutItsWindow(t *testing.T) {
	h := newOutageHarness(t)
	h.down(0)
	h.up(2 * time.Minute)
	window := h.clk.last(t)
	h.a.stop()
	if n := h.alerts(); n != 1 {
		t.Fatalf("%d Outage Alerts at shutdown with an ended outage pending, want 1", n)
	}
	window.fire()
	// Two outages, the second ending outageReportMaxWait after the episode's
	// first restore: had the alerter been running, it would report at it.
	h.down(time.Minute)
	h.up(time.Minute)
	h.down(10 * time.Second)
	h.up(outageReportMaxWait)
	for _, tm := range h.clk.timers {
		tm.fire()
	}
	if n := h.alerts(); n != 1 {
		t.Errorf("%d Outage Alerts — the alerter sent after it was stopped", n)
	}

	running := newOutageHarness(t)
	running.down(0)
	running.now = running.now.Add(5 * time.Minute)
	running.a.stop()
	if n := running.alerts(); n != 0 {
		t.Errorf("%d Outage Alerts at shutdown during an outage, want none — it has no end yet", n)
	}
}

// TestOutageAlertIsTheDebouncedOne pins the wiring: the connectivity
// subscriber hands every transition to outageAlerts, monitor_callbacks.go no
// longer sends connectivity_restored itself (the per-restore send this
// finding was about), and the shutdown stops the alerter before the
// notification drain, so the episode it reports rides it.
//
// Mutants killed: the closure sending the alert on the restore again; the
// onState subscription removed, or made through plain OnStateChange (K60); the shutdown stop removed, or moved after Wait.
func TestOutageAlertIsTheDebouncedOne(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "monitor_callbacks.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	handsOver, wired := false, false
	ast.Inspect(f, func(n ast.Node) bool {
		if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING && lit.Value == `"connectivity_restored"` {
			t.Errorf("monitor_callbacks.go sends connectivity_restored itself at %s — the Outage Alert is outageAlerts'", fset.Position(lit.Pos()))
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "subscribeOutageAlerts" {
			wired = true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || len(call.Args) != 1 {
			return true
		}
		// The alerter subscribes with the current state replayed (K60): a
		// plain OnStateChange misses an outage that began at boot.
		if sel.Sel.Name == "OnStateChangeWithCurrent" {
			if s, ok := call.Args[0].(*ast.SelectorExpr); ok && s.Sel.Name == "onState" {
				handsOver = true
			}
		}
		if lit, ok := call.Args[0].(*ast.FuncLit); ok && sel.Sel.Name == "OnStateChange" {
			ast.Inspect(lit.Body, func(m ast.Node) bool {
				if c, ok := m.(*ast.CallExpr); ok {
					if s, ok := c.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "onState" {
						t.Errorf("an OnStateChange subscriber hands transitions to onState at %s — the alerter subscribes through subscribeOutageAlerts, which replays the boot state", fset.Position(s.Pos()))
					}
				}
				return true
			})
		}
		return true
	})
	if !handsOver || !wired {
		t.Errorf("monitor_callbacks.go no longer subscribes outageAlerts.onState with OnStateChangeWithCurrent through subscribeOutageAlerts (subscribes=%v, wired=%v)", handsOver, wired)
	}

	sf, err := parser.ParseFile(fset, "shutdown.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	stopAt, waitAt := token.NoPos, token.NoPos
	ast.Inspect(sf, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if x, ok := sel.X.(*ast.SelectorExpr); ok {
			switch {
			case x.Sel.Name == "outageAlerts" && sel.Sel.Name == "stop" && stopAt == token.NoPos:
				stopAt = sel.Pos()
			case x.Sel.Name == "notifyMgr" && sel.Sel.Name == "Wait" && waitAt == token.NoPos:
				waitAt = sel.Pos()
			}
		}
		return true
	})
	if stopAt == token.NoPos {
		t.Fatal("shutdown.go no longer stops the outage alerter — an outage that ended just before a restart is never reported")
	}
	if waitAt == token.NoPos || stopAt > waitAt {
		t.Errorf("the outage alerter is stopped at %s, after the notification drain at %s — its report would be dropped",
			fset.Position(stopAt), fset.Position(waitAt))
	}
}

// TestBootOutageIsDatedFromTheLoss: the alerter subscribes some way into
// startup, after connMon.Start went offline; the replayed offline dated the
// outage from the subscription, understating it — a short boot outage could
// drop under the minimum and never be reported. The alerter now dates a new
// outage by the monitor's OfflineFor.
//
// Mutant: ignore offlineFor — the 90 s boot outage reads as 0 s and sends
// nothing.
func TestBootOutageIsDatedFromTheLoss(t *testing.T) {
	h := newOutageHarness(t)
	h.a.offlineFor = func() time.Duration { return 90 * time.Second }
	h.a.onState(false) // the replay at subscription
	start := h.now.Add(-90 * time.Second)
	h.a.offlineFor = func() time.Duration { return 0 }
	h.up(0)
	h.clk.last(t).fire()
	calls := h.rec.ByEvent("connectivity_restored")
	if len(calls) != 1 {
		t.Fatalf("%d Outage Alerts, want 1", len(calls))
	}
	for name, want := range map[string]string{
		"Started":  "<t:" + strconv.FormatInt(start.Unix(), 10) + ":f>",
		"Duration": "1m30s",
	} {
		if got, _ := calls[0].Field(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}
