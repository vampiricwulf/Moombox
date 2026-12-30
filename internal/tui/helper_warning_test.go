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
// The runs are compared with their neighbours and colours, since the chip's
// place and its red are part of that.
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
			red("OFF") + " " + red("HLP") + " " + green("D:45%"),
			"OFF HLP "},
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
// this message, the beginning of a warning and its end. It goes through
// SetHelperWarning, which gives the bar what stands already at the start.
//
// Mutant: no case for the message in Update.
func TestHelperWarningMsgReachesTheBar(t *testing.T) {
	a := NewApp()
	a.statusBar.SetWidth(200)
	a.Update(HelperWarningMsg{Warning: ythelper.WarnTokens})
	if got := stripANSI(a.statusBar.View()); !strings.Contains(got, "TOKENS FAILING") {
		t.Errorf("the message did not raise the warning: %q", got)
	}
	a.Update(HelperWarningMsg{Warning: ythelper.WarnNone})
	if got := stripANSI(a.statusBar.View()); strings.Contains(got, "FAILING") {
		t.Errorf("the message did not clear the warning: %q", got)
	}
}

// TestSetOfflineSeedsTheBarBeforeRun: being offline at the start is drawn in
// the first frame. Monitor.Start probes synchronously inside initServices, so a
// boot with no network goes offline before cmd/moombox subscribes; OnStateChange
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
