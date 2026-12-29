package main

import (
	"fmt"
	"io"
	"iter"
	"runtime"
	"slices"
	"strings"
	"time"
)

// On Windows 32 to 34 MB of a program in Go can become its own all at once, although it
// has not asked for any memory. They were set aside at its start, and nobody had touched
// them: nearly all of it is a buffer of Go's crypto library for its FIPS mode. A reader
// from outside does that, such as a virus scanner. What a program takes for its own work
// looks different. It has to ask Windows for it, so both figures grow together.

// own is how far that work can move the two figures apart: Go asks for its heap ahead of
// its need, in pieces of 4 MB.
const own = 5 << 20

// look is what a process has at one moment.
type look struct {
	at                time.Time
	memory, committed int64 // as in member
}

// jump returns the first look that shows such a step, and how much came on top, or 0.
func jump(looks []look) (first int, by int64) {
	const least, most, atOnce = 31 << 20, 36 << 20, 125 * time.Millisecond
	for first = 1; first+1 < len(looks); first++ {
		before, top := looks[first-1], looks[first:]
		if top[0].memory-before.memory < least && top[1].memory-top[0].memory < least {
			top = top[1:] // It takes 20 ms, and this look can have fallen into it.
		}
		more, asked := top[0].memory-before.memory, top[0].committed-before.committed
		if least <= more && more <= most && asked <= own && top[0].at.Sub(before.at) <= atOnce &&
			calm(slices.Backward(looks[:first])) && calm(slices.All(top)) {
			return first, more - max(asked, 0)
		}
	}
	return 0, 0
}

// calm reports whether a process has, from the first of these looks on, only what it asks
// for: for a while, and in at least three more of them. Who has not looked for so long does
// not know.
func calm(looks iter.Seq2[int, look]) bool {
	const while = 150 * time.Millisecond
	n := 0
	var begin look
	for _, l := range looks {
		if n == 0 {
			begin = l
		}
		apart := (l.memory - l.committed) - (begin.memory - begin.committed)
		if max(apart, -apart) > own {
			return false
		}
		if d := l.at.Sub(begin.at); n >= 3 && max(d, -d) >= while {
			return true
		}
		n++
	}
	return false
}

// step is a jump of a process in the session.
type step struct {
	process    int
	who, phase string // for the report
	from       time.Time
	by         int64
}

// steps returns them for Moombox and for the script workers, which are the same program.
// Node has nothing of Go's.
func (r *report) steps() (steps []step) {
	if runtime.GOOS != "windows" { // Elsewhere a reader leaves the memory as it is.
		return nil
	}
	type process struct {
		id     int
		who    string
		looks  []look
		phases []string // of the looks
	}
	var processes []*process
	for _, p := range r.phases {
		for _, s := range p.samples {
			name := ""
			for _, m := range s.members {
				if m.id == s.program {
					name = m.name
				}
			}
			for _, m := range s.members {
				if m.name != name {
					continue
				}
				i := slices.IndexFunc(processes, func(p *process) bool { return p.id == m.id })
				if i < 0 {
					i = len(processes)
					processes = append(processes, &process{id: m.id, who: "The helper"})
				}
				one := processes[i]
				if m.id == s.program {
					one.who = "Moombox"
				}
				one.looks = append(one.looks, look{s.at, m.memory, m.committed})
				one.phases = append(one.phases, p.name)
			}
		}
	}
	for _, p := range processes {
		if first, by := jump(p.looks); by > 0 {
			steps = append(steps, step{p.id, p.who, p.phases[first], p.looks[first].at, by})
		}
	}
	return steps
}

// without returns the report as it would be without these steps: a process that has made
// one has less from then on, for as long as it lives.
func (r *report) without(steps []step) *report {
	other := *r
	other.phases = nil
	for _, p := range r.phases {
		var samples []sample
		for _, s := range p.samples {
			members := slices.Clone(s.members)
			for i := range members {
				for _, st := range steps {
					if members[i].id == st.process && !s.at.Before(st.from) {
						members[i].memory -= st.by
					}
				}
			}
			samples = append(samples, newSample(s.program, members))
		}
		p.figures = summarize(samples)
		other.phases = append(other.phases, p)
	}
	return &other
}

// printSteps says who has made such a step in the session, and what idle and peak are
// worth then.
func (r *report) printSteps(out io.Writer) {
	steps := r.steps()
	if len(steps) == 0 {
		return
	}
	fmt.Fprintln(out)
	for _, s := range steps {
		fmt.Fprintf(out, "%s grew at once, during %q, by %s MB that it had not just asked Windows for.\n", s.who, s.phase, memoryMB.text(s.by, 0))
	}
	// A scanner can come again as well: it reads a program that has just started another
	// one, and that is at the same place in each session. On Linux it leaves no trace.
	fmt.Fprintln(out, "This looks like something outside that has read the program in memory, such as a virus scanner, and with it 32 MB of Go's crypto library that nobody uses. If it comes again in the same part of a new session, and a session on Linux has these MB as well, it is the program's own.")

	passed, wouldPass, missed := 0, 0, 0
	then := r.without(steps).targets()
	for i, t := range r.targets() {
		name, _, _ := strings.Cut(t.name, ",")
		switch {
		case t.unit != memoryMB || t.verdict() == notMeasured:
		case t.verdict() == pass:
			passed++
		case then[i].verdict() == pass:
			wouldPass++
			fmt.Fprintf(out, "%s would pass without these MB, with %s.\n", name, then[i].figure())
		default:
			missed++
			fmt.Fprintf(out, "%s is missed even without these MB, with %s.\n", name, then[i].figure())
		}
	}
	switch {
	case missed > 0:
	case wouldPass > 0:
		fmt.Fprintln(out, "This session has to be repeated.")
	case passed > 0:
		fmt.Fprintln(out, "Idle and peak pass all the same.")
	}
}
