package main

import (
	"cmp"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

// report is what has been found out.
type report struct {
	size         int64           // of the program's file
	fresh, known []time.Duration // from a cold start, with a player that is new and with one that is not
	noPlayer     string          // why there are none of these

	phases []phase // of the session
	whole  bool    // whether all of it went well
	tokens []time.Duration
	helped bool // whether a helper was running when the first token was asked for

	wrong []string // what went wrong
}

// phase is a part of the session.
type phase struct {
	name   string
	took   time.Duration
	status string // of its download
	figures
}

// isIdle reports whether nothing is asked of the program, and nothing has been for a
// while. The names of these phases begin with it.
func (p *phase) isIdle() bool { return strings.HasPrefix(p.name, "idle") }

// unit is how a figure is printed.
type unit struct {
	name   string
	one    int64 // in bytes or nanoseconds
	digits int
}

// The targets were made from figures that counted memory in units of 2^20 bytes and the
// file in millions, both as MB.
var (
	memoryMB = unit{"MB", 1 << 20, 1}
	fileMB   = unit{"MB", 1e6, 1}
	seconds  = unit{"s", int64(time.Second), 2}
)

func (u unit) text(value int64, digits int) string {
	return strconv.FormatFloat(float64(value)/float64(u.one), 'f', digits, 64)
}

// target is something that a release has to keep to, and what was measured.
type target struct {
	name         string
	unit         unit
	value, limit int64
	missing      string // why there is no value
	spoiled      string // why the value does not count
}

type verdict string

const (
	pass        verdict = "PASS"
	fail        verdict = "FAIL"
	notMeasured verdict = "not measured"
)

func (t target) verdict() verdict {
	switch {
	case t.missing != "":
		return notMeasured
	case t.spoiled != "" || t.value > t.limit:
		return fail
	}
	return pass
}

// targets compares what was measured with what is wanted.
func (r *report) targets() []target {
	idle := target{name: "Idle, Moombox with its helper", unit: memoryMB, limit: 35 << 20}
	peak := target{name: "Peak, Moombox with its helper, without FFmpeg", unit: memoryMB, limit: 130 << 20}
	token := target{name: "Cold token", unit: seconds, limit: int64(1500 * time.Millisecond)}
	known := target{name: "Known player, from a cold start", unit: seconds, limit: int64(150 * time.Millisecond)}
	for _, p := range r.phases {
		if p.isIdle() { // it has to be low before a recording and after it
			idle.value = max(idle.value, p.both.median)
		}
		peak.value = max(peak.value, p.both.highest)
	}
	none := "there was no session"
	if len(r.phases) > 0 {
		none = "the session was not whole"
	}
	if !r.whole {
		idle.missing, peak.missing = none, none
	}
	if len(r.tokens) > 0 {
		token.value = int64(r.tokens[0])
	} else {
		token.missing = none
	}
	if r.helped {
		token.spoiled = "a helper was running before, so this was no cold start"
	}
	if len(r.known) == 0 {
		known.missing = r.noPlayer
	} else {
		known.value = int64(median(r.known))
	}
	targets := []target{idle, peak, token, known}
	if runtime.GOOS == "windows" {
		targets = append(targets, target{name: "The program file on Windows", unit: fileMB, value: r.size, limit: 52e6})
	}
	return targets
}

// print writes the report and reports whether everything is as it should be.
func (r *report) print(out io.Writer) (ok bool) {
	if len(r.phases) > 0 {
		fmt.Fprintf(out, "Memory in MB (%s): the median and the highest of %d samples a second\n\n", memoryKind, samplesPerSecond)
		fmt.Fprintf(out, "%-24s%8s%16s%16s%16s%16s\n", "", "seconds", "Moombox", "helper", "both", "FFmpeg")
		for _, p := range r.phases {
			fmt.Fprintf(out, "%-24s%8.1f", p.name, p.took.Seconds())
			for _, s := range []spread{p.main, p.helper, p.both, p.ffmpeg} {
				fmt.Fprintf(out, "%8s%8s", memoryMB.text(s.median, 1), memoryMB.text(s.highest, 1))
			}
			fmt.Fprintln(out, strings.TrimRight("  "+p.status, " "))
		}
		fmt.Fprintln(out)
	}

	if len(r.tokens) > 0 {
		var times []string
		for _, d := range r.tokens {
			times = append(times, seconds.text(int64(d), 2))
		}
		fmt.Fprintf(out, "%-34s%s s\n", "Three tokens, one after another", strings.Join(times, ", "))
	}
	for _, player := range []struct {
		name  string
		times []time.Duration
	}{
		{"A new player, from a cold start", r.fresh},
		{"A known player, from a cold start", r.known},
	} {
		if len(player.times) > 0 {
			fmt.Fprintf(out, "%-34s%s s (the median of %d, from %s to %s)\n", player.name, seconds.text(int64(median(player.times)), 2),
				len(player.times), seconds.text(int64(slices.Min(player.times)), 2), seconds.text(int64(slices.Max(player.times)), 2))
		}
	}
	if len(r.tokens)+len(r.known) > 0 {
		fmt.Fprintln(out)
	}

	fmt.Fprintf(out, "%-46s%10s%10s\n\n", "Target", "value", "limit")
	ok = true
	for _, t := range r.targets() {
		value, why := "-", cmp.Or(t.missing, t.spoiled)
		if t.missing == "" {
			value = t.unit.text(t.value, t.unit.digits) + " " + t.unit.name
		}
		line := fmt.Sprintf("%-46s%10s%10s  %s", t.name, value, t.unit.text(t.limit, -1)+" "+t.unit.name, t.verdict())
		if why != "" {
			line += ": " + why
		}
		fmt.Fprintln(out, line)
		ok = ok && t.verdict() != fail
	}

	if len(r.wrong) > 0 {
		fmt.Fprint(out, "\nWent wrong\n\n")
		for _, wrong := range r.wrong {
			fmt.Fprintln(out, wrong)
		}
	}
	return ok && len(r.wrong) == 0
}
