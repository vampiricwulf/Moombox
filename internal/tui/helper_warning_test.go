package tui

import (
	"cmp"
	"strings"
	"testing"

	"github.com/vampiricwulf/Moombox/internal/ythelper"
)

// TestStatusBarWarnsOfTheYouTubeHelper: the bar says whether YouTube tokens,
// signatures or both cannot be made, right after OFFLINE, and nothing while
// all is well. It is an alert, so where the bar runs out of room it
// abbreviates and the counters go (the rule TestStatusBarAlertsOutliveCounters
// pins for OFFLINE), and the compact layout's status line shows it too.
//
// The runs are compared with their neighbours and colours: a cookie badge
// reads "YT" as well, so that text alone would not tell which one is drawn.
//
// Mutants: a chip dropped when narrow, or drawn while all is well; two of the
// labels swapped; the full label kept at tierTight.
func TestStatusBarWarnsOfTheYouTubeHelper(t *testing.T) {
	red, yellow, green := statusBarRedStyle.Render, statusBarYelStyle.Render, statusBarGrnStyle.Render
	for _, tc := range []struct {
		warning               ythelper.Warning
		wide, narrow, compact string
	}{
		{ythelper.WarnNone,
			red("OFFLINE") + " " + yellow("12 selected"),
			red("OFF") + " " + green("D:45%"),
			"OFF "},
		{ythelper.WarnTokens,
			red("OFFLINE") + " " + red("TOKENS FAILING") + " " + yellow("12 selected"),
			red("OFF") + " " + red("POT") + " " + green("D:45%"),
			"OFF POT "},
		{ythelper.WarnSignatures,
			red("OFFLINE") + " " + red("SIGS FAILING") + " " + yellow("12 selected"),
			red("OFF") + " " + red("SIG") + " " + green("D:45%"),
			"OFF SIG "},
		{ythelper.WarnBoth,
			red("OFFLINE") + " " + red("HELPER DOWN") + " " + yellow("12 selected"),
			red("OFF") + " " + red("YT") + " " + green("D:45%"),
			"OFF YT "},
	} {
		t.Run(cmp.Or(string(tc.warning), "none"), func(t *testing.T) {
			m := busyStatusBar()
			m.offline = true
			m.helperWarning = tc.warning

			m.SetWidth(200)
			if got := m.View(); !strings.Contains(got, tc.wide) {
				t.Errorf("200 columns: %q, want %q in it", got, tc.wide)
			}
			m.SetWidth(46)
			if got := m.View(); !strings.Contains(got, tc.narrow) {
				t.Errorf("46 columns: %q, want %q in it", got, tc.narrow)
			}
			if got := stripANSI(m.alerts()); got != tc.compact {
				t.Errorf("the compact layout's alerts = %q, want %q", got, tc.compact)
			}
		})
	}
}

// TestHelperWarningMsgReachesTheBar: every change after the start arrives as
// this message: one warning, another in its place, and the end of it.
//
// Mutants: no case for the message in Update; a cache key that only knows
// whether there is a warning, so that the second of two is never drawn.
func TestHelperWarningMsgReachesTheBar(t *testing.T) {
	a := NewApp()
	a.statusBar.SetWidth(200)

	for _, step := range []struct {
		warning ythelper.Warning
		want    string
	}{
		{ythelper.WarnSignatures, "SIGS FAILING"},
		{ythelper.WarnBoth, "HELPER DOWN"},
		{ythelper.WarnTokens, "TOKENS FAILING"},
	} {
		a.Update(HelperWarningMsg{Warning: step.warning})
		if got := stripANSI(a.statusBar.View()); !strings.Contains(got, step.want) {
			t.Errorf("after the message %q the bar reads %q, want %q in it", step.warning, got, step.want)
		}
	}
	a.Update(HelperWarningMsg{Warning: ythelper.WarnNone})
	if got := stripANSI(a.statusBar.View()); strings.Contains(got, "FAILING") || strings.Contains(got, "DOWN") {
		t.Errorf("the message did not clear the warning: %q", got)
	}
}

// TestSetHelperWarningSeedsTheBarBeforeRun: a warning that already stands when
// the terminal interface starts is drawn in its first frame. Send does nothing
// before Run, which the first assertion shows, so a message cannot carry it.
//
// Mutant: SetHelperWarning made a no-op.
func TestSetHelperWarningSeedsTheBarBeforeRun(t *testing.T) {
	a := NewApp()
	a.statusBar.SetWidth(200)

	a.Send(HelperWarningMsg{Warning: ythelper.WarnTokens})
	if got := stripANSI(a.statusBar.View()); strings.Contains(got, "FAILING") {
		t.Fatalf("Send before Run reached the model, so the seed is not needed: %q", got)
	}

	a.SetHelperWarning(ythelper.WarnTokens)
	if got := stripANSI(a.statusBar.View()); !strings.Contains(got, "TOKENS FAILING") {
		t.Errorf("a warning seeded before Run never reached the bar: %q", got)
	}
}

// TestSetOfflineSeedsTheBarBeforeRun is the connectivity twin of the seed
// above. Monitor.Start probes synchronously inside initServices, so a boot
// with no network goes offline before cmd/moombox subscribes; OnStateChange
// replays nothing, and the monitor fires nothing more until the network
// returns. Before the seed the bar showed no OFFLINE for the whole outage
// while the dashboard's initial_state showed its banner.
//
// Mutants this kills:
//   - SetOffline made a no-op (the seed dropped) → the bar stays quiet
//   - SetOffline writing the negation → the online case draws the alert
func TestSetOfflineSeedsTheBarBeforeRun(t *testing.T) {
	a := NewApp()

	a.Send(ConnectivityMsg{Online: false})
	if a.statusBar.offline {
		t.Fatal("Send before Run reached the model — if that ever becomes true, this seeding path is unnecessary and the subscription alone would do")
	}

	a.SetOffline(true)
	a.statusBar.SetWidth(200)
	if got := stripANSI(a.statusBar.View()); !strings.Contains(got, "OFFLINE") {
		t.Errorf("an offline state seeded before Run never reached the bar: %q", got)
	}

	a.SetOffline(false)
	if got := stripANSI(a.statusBar.View()); strings.Contains(got, "OFFLINE") {
		t.Errorf("seeding an online state drew the alert anyway: %q", got)
	}
}
