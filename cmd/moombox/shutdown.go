package main

import (
	"fmt"
	"os"
	"time"

	"github.com/vampiricwulf/Moombox/internal/worker"
)

// forceExitAfter is the shutdown backstop. It must outlast the worker's whole
// Stop (worker.StopBudget: the in-flight wait, then mux cancellation and its
// grace) plus the stops ahead of it — the monitors, and the trim service's
// wait for the trims it cancels (up to worker.TrimStopWait). Its clock starts
// first, so a backstop equal to the worker's own wait fired before Stop
// reached CancelMuxes, and FFmpeg outlived the process writing into staging
// the restarted child re-muxes with -y — the very thing owner decision O-E
// cancels muxes to prevent. The margin covers the steps ahead of the worker
// and lets the ones after it start: what the trim wait and the worker leave
// of it is the notification drain's, as little as 1 s. It is not widened for
// the trim wait: the owner's ruling caps a graceful shutdown at 15 s.
const forceExitAfter = worker.StopBudget + 3*time.Second

// shutdown runs the orderly stop sequence after run()'s main event loop
// exits (either via Ctrl-C / SIGTERM, TUI quit, or triggerRestart). Order
// is consumers-first so producers keep firing into live consumers until the
// consumers drain: monitors → trims → worker → YouTube checks → notifications →
// cookie refresh → PO-token provider → web server → YouTube helper → log/DB
// unsubscribe → database. A
// force-exit timer (forceExitAfter; consoleEndBudget once Windows is ending
// the process) closes rate limiters, the database and
// the logger and exits as a backstop — with exitCodeRestart when a restart is
// pending (restartPending), else 0 (see the timer for why never 1). Every individual stop is
// isolated with panic recovery so one failing service does not block the
// others.
//
// Returns true when a restart was requested via s.triggerRestart and no stop
// signal overrode it (restartPending), so the caller (main) exits with
// exitCodeRestart and the launcher respawns.
func (s *runState) shutdown() bool {
	s.muteHungUpTerminal() // a hangup ended the run: nothing more to its terminal
	s.log.Info("Shutdown signal received, shutting down gracefully...")
	if s.stopOverrodeRestart() {
		s.log.Info("A stop signal arrived while a restart was pending: stopping instead of restarting")
	}

	// Force-exit timer (forceExitAfter). closeLimiters / closeDB / closeLog
	// must run here too because os.Exit skips remaining defers; all are
	// sync.Once-guarded so the concurrently-running deferred cleanup doesn't
	// double-close. The exit CODE must honor restartPending: this backstop
	// fires routinely (worker stop alone can legitimately take its whole
	// budget while a background segment mux drains), and exiting 1 during an
	// update/config restart makes the launcher terminate instead of
	// respawning — turning a self-update into a daemon outage with the new
	// binary already swapped on disk but never started.
	forceExitNow := func(why func()) {
		defer func() {
			if r := recover(); r != nil {
				fmt.Fprintf(os.Stderr, "force-exit handler panic: %v\n", r)
			}
		}()
		why()
		s.closeLimiters()
		s.closeDB()  // final WAL checkpoint — committed data survives either way
		s.closeLog() // flush buffered logs before force exit
		if s.restartPending() {
			os.Exit(exitCodeRestart)
		}
		// Exit 0, not 1: this backstop fires routinely on slow-but-USER-
		// INTENDED shutdowns (worker stop legitimately eats its whole budget
		// draining a segment mux). The launcher's crash supervision treats
		// abnormal codes from a long-lived child as crashes and respawns —
		// exiting 1 here would resurrect a daemon the user just quit.
		os.Exit(0)
	}
	forceExit := time.AfterFunc(forceExitAfter, func() {
		forceExitNow(func() { s.log.Error("Graceful shutdown timed out, forcing exit") })
	})
	defer forceExit.Stop()

	// Windows closing the console, logging the user off or shutting down
	// (consoleEnd, marked by stopOnSignal — before this shutdown began or
	// during it) ends the process about 5 seconds after it said so. The same
	// steps then run on consoleEndBudget: the worker cancels its muxes at
	// once (StopHurried, step 2), and when the budget runs out the database
	// and the log are closed and the process exits, exactly as the backstop
	// above does. Never marked by Ctrl+C, a Quit, a restart or any stop on
	// Linux, which keep forceExitAfter.
	shutdownDone := make(chan struct{})
	defer close(shutdownDone)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				fmt.Fprintf(os.Stderr, "console-end handler panic: %v\n", r)
			}
		}()
		s.consoleEnd.exitWhenConsoleEnds(shutdownDone,
			func() {
				s.log.Info("Windows is closing the console, logging off or shutting down: cancelling muxes and saving now")
				// A stop that finishes inside the budget waits only briefly
				// for a console that may already have stopped taking output.
				s.log.LimitCloseFlush(consoleEndLogFlush)
			},
			func() {
				// Out of time: the log is closed without waiting for the
				// console at all. moombox.log already has every line.
				s.log.LimitCloseFlush(0)
				forceExitNow(func() {
					s.log.Warn("Out of the time Windows allows a closing console: closing the database and the log and exiting")
				})
			})
	}()

	// stopService isolates each individual Stop call with panic recovery +
	// "Stopped X" debug log. Mirrors the TS stopService pattern.
	stopService := func(name string, fn func()) {
		defer func() {
			if r := recover(); r != nil {
				s.log.Error(fmt.Sprintf("[Moombox] Error stopping %s: %v", name, r))
			}
		}()
		fn()
		s.log.Debug(fmt.Sprintf("[Moombox] Stopped %s", name))
	}

	// Single-attempt notifications from here on. The force-exit above fires
	// forceExitAfter from now and routinely does (a worker stop can
	// legitimately spend most of the window draining a segment mux), so the three-attempt ladder
	// with its 2 s + 5 s backoff cannot finish — an embed emitted during the
	// stop would be retried into a process that is already gone. One attempt
	// is what fits; operations.md documents the cap rather than promising a
	// drain that cannot happen (owner ruling).
	//
	// Through stopService like every other step: it is the only thing in this
	// function with panic recovery, and a shutdown path that can panic its way
	// past the remaining teardown is exactly what that closure exists to
	// prevent — cheap here, since the call is one atomic store.
	stopService("Notifications (single-attempt mode)", s.notifyMgr.BeginShutdown)

	// The Outage Alert waits out its coalescing window after a restore
	// (outage_alerts.go); an outage that ended just before the shutdown is
	// reported now, ahead of the drain below, rather than never. Stopped
	// here too, so a transition during the teardown sends nothing.
	if s.outageAlerts != nil {
		stopService("Outage alert", s.outageAlerts.stop)
	}

	// 1. Stop monitors
	stopService("TwitchMonitor", s.twitchMon.Stop)
	stopService("DecapiMonitor", s.decapiMon.Stop)
	stopService("FeedMonitor", s.feedMon.Stop)

	// 1b. Stop the trim service: cancels the trims it runs — a dashboard's
	// detached one, a TUI's in-process one, a finished job's post-download
	// one — and waits (briefly: a killed FFmpeg exits at once) for each to
	// remove its partial file. The wait, up to worker.TrimStopWait for an
	// FFmpeg that will not die, starts the worker's budget that much later,
	// so it comes out of the force-exit margin the notification flush
	// (step 3) drains in. A stopped trim sends nothing, it did not fail;
	// a stopped post-download trim sends Trim Failed, since nobody asked
	// for it from a dialog.
	if s.trimSvc != nil {
		stopService("TrimService", s.trimSvc.Stop)
	}

	// 2. Stop worker (waits for active downloads to save state)
	// When Windows is ending the process there is no time for the 10-second
	// in-flight wait: the muxes are cancelled as soon as that is known.
	stopService("DownloadWorker", func() { s.dlWorker.StopHurried(s.consoleEnd.marked()) })

	// 2b. Nothing is capturing or muxing any more: Windows may sleep again
	// (downloader.keep_awake), and the keep-awake thread ends. The request would end
	// with the process too.
	if s.keepAwake != nil {
		stopService("KeepAwake", s.keepAwake.stop)
	}

	// 2c. The watch over the YouTube helper ends with the run context, so the
	// end of a script worker (step 6b) is no failure to it. This waits until
	// it has told what it still had to tell, and then ends its alerts: one
	// sent after the flush below would not get out, but open-alerts.json would
	// have it as sent.
	stopService("YouTubeChecks", s.stopYouTubeChecks)

	// 3. Flush in-flight notifications (may have been fired during worker stop)
	stopService("Notifications", s.notifyMgr.Wait)

	// 4. Stop cookie refresh and auto-cookie service. The auto-cookie Stop
	// cancels its periodic refresh and boot seed and waits for a pass in
	// flight to return (up to cookies.AutoCookieStopWait) — the auth
	// re-check after it included, which runs under the same context, so the
	// run ctx's cancel has already cut its round trips short. A pass that
	// observes the cancel has written cookies.txt for the last time before
	// the steps below begin; one with a step that ignores it past the bound
	// is logged and left running, and can still write after them.
	stopService("CookieRefresh", s.cookieRefresh.Stop)
	stopService("AutoCookies", s.autoCookieSvc.Stop)
	// 4b. The cookie startup goroutine (startCookieSequence), if it has not
	// finished: a quit during the first cookie check. Both services are
	// stopped above, so it can start nothing more; the Stop cut the check's
	// round trips short and it returns promptly. Waited for, so its last
	// callbacks land before the steps below, but only up to
	// cookieShutdownWait: a check that ignores the cancel must not hold the
	// shutdown, and is left to the same fate as a ticker pass in flight.
	stopService("CookieStartup", func() {
		if !awaitCookieStartup(s.cookieStartupDone, cookieShutdownWait) {
			s.log.Warn("cookie startup sequence still running after stop", "waited", cookieShutdownWait.String())
		}
	})
	// 4c. The renewals YouTube sent during a pass, an import or a setup that
	// was still running when the refresh service stopped. That stop's flush
	// stands down while one of them holds cookies.txt, and their release only
	// arms a timer this process will not live to see. They have all ended
	// now, so this write is the one that keeps those renewals.
	stopService("CookieRenewals", s.jar.FlushRenewals)

	// 5. Cleanup PO token provider
	stopService("PotProvider", s.potProvider.Cleanup)

	// 6. Stop web server
	stopService("WebServer", s.webServer.Stop)

	// 6b. End the script worker, if one runs, and start none any more. This
	// comes after everybody who could still ask for a token or a signature:
	// the monitors, the worker's jobs and the web server's routes. A worker
	// has nothing to save, and one that is still there when the process ends,
	// however that ends, goes with it.
	stopService("YouTubeHelper", s.helper.host.Close)

	// 7. Unsubscribe log forwarder and DB event subscribers (nil-safe — the
	// inline wiring that sets these happens after initServices but before the
	// main loop, so in theory they're always populated at this point. Guard
	// anyway so an early-exit shutdown path does not NPE).
	if s.logSub != nil {
		// The per-job line router goes with the forwarder it was wired beside
		// (wireLogForwarding): lines logged after this reach the file, the
		// ring and the TUI, not a database that is about to close.
		s.log.SetLineRouter(nil)
		s.log.UnsubscribeLines(s.logSub)
		if s.logSubDone != nil {
			close(s.logSubDone)
		}
	}
	if s.unsubWSJobUpdate != nil {
		s.unsubWSJobUpdate()
	}
	if s.unsubWSJobAdded != nil {
		s.unsubWSJobAdded()
	}
	if s.unsubWSJobDeleted != nil {
		s.unsubWSJobDeleted()
	}
	if s.unsubWSTrimsChanged != nil {
		s.unsubWSTrimsChanged()
	}
	if s.unsubWSJobsChange != nil {
		s.unsubWSJobsChange()
	}

	// 8. Flush database (sync.Once-guarded — also fires from defer s.closeDB)
	stopService("Database", s.closeDB)

	restart := s.restartPending()
	if restart {
		s.log.Info("Shutdown complete, restarting...")
	} else {
		s.log.Info("Shutdown complete")
	}

	return restart
}
