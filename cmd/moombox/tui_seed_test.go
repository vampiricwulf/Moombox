package main

import (
	"go/token"
	"testing"
)

// wantSeededBeforeRun pins an order in runTUI, which no test can run: it needs the whole
// program and a terminal. The App drops what it is sent before tui.Run has started it, and
// a subscription says nothing of what has happened before it. So runTUI has to subscribe,
// then to ask source what stands by now and give that to the App, and only then to run it.
func wantSeededBeforeRun(t *testing.T, source, subscribe, ask, seed string) {
	t.Helper()
	calls, fset := callsInFunc(t, "tui_wiring.go", "runTUI")
	subscribed, asked := firstCall(calls, source, subscribe), firstCall(calls, source, ask)
	seeded, run := firstCall(calls, "app", seed), firstCall(calls, "tui", "Run")
	if run == token.NoPos {
		t.Fatal("runTUI does not call tui.Run any more, so this test describes nothing")
	}
	if subscribed == token.NoPos || asked < subscribed || seeded < subscribed || run < asked || run < seeded {
		t.Errorf("runTUI subscribes with %s.%s (%v), asks with %s (%v), tells the App with %s (%v) and runs it (%v), want this order",
			source, subscribe, fset.Position(subscribed), ask, fset.Position(asked), seed, fset.Position(seeded), fset.Position(run))
	}
}

// TestConnectivityIsSeededBeforeRun: the monitor probes when it starts, so a boot without a
// network goes offline before the terminal is there. The terminal would show nothing of it
// until the network is back. What the App does with it is TestSetOfflineSeedsTheBarBeforeRun
// in internal/tui.
func TestConnectivityIsSeededBeforeRun(t *testing.T) {
	wantSeededBeforeRun(t, "s.connMon", "OnStateChange", "IsOnline", "SetOffline")
}

// TestHelperWarningIsSeededBeforeRun: the same for the warning that YouTube tokens or
// signatures fail, and TestSetHelperWarningSeedsTheBarBeforeRun.
func TestHelperWarningIsSeededBeforeRun(t *testing.T) {
	wantSeededBeforeRun(t, "s.youtubeChecks.watch", "OnChange", "Status", "SetHelperWarning")
}
