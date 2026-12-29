package main

import (
	"fmt"
	"io"
	"runtime"
	"strings"
)

// On Windows a program in Go can have 32 to 34 MB more from one moment to the next, and
// keep them. Something outside reads the program in memory then, a virus scanner for one,
// and whatever nobody has touched before becomes memory of its own. Nearly all of it is a
// buffer that Go's crypto library sets aside for its FIPS mode.

// jump returns the first look at which a process has that much more, and how much it is,
// or 0. By its own work a process grows on a slope: a script worker takes 45 MB within
// 100 ms, and passes through 32 on its way. This is a step. Nothing grows before it, and
// it stays.
func jump(looks []int64) (first int, by int64) {
	const least, most, calm = 31 << 20, 36 << 20, 2 << 20
	for i := 2; i+1 < len(looks); i++ {
		before, top := looks[i-1], i
		if looks[i]-before < least && looks[i+1]-looks[i] < least {
			top++ // The step takes 20 ms, and this look can have fallen into it.
		}
		if min(looks[i-2], before) == 0 || before-looks[i-2] > calm || top+1 == len(looks) {
			continue // The process is new or grows, or nobody knows what comes next.
		}
		by, after := looks[top]-before, looks[top+1]-looks[top]
		if least <= by && by <= most && -calm <= after && after <= calm {
			return i, by
		}
	}
	return 0, 0
}

// printJumps says who has had such a step in the session, and what that means for it.
// kept is whether the memory has kept to its limits.
func (r *report) printJumps(out io.Writer, kept bool) {
	if runtime.GOOS != "windows" { // where reading leaves the memory as it is
		return
	}
	var grew []string
	for _, who := range []struct {
		name   string
		memory func(sample) int64
	}{
		{"Moombox", func(s sample) int64 { return s.main }},
		{"The helper", func(s sample) int64 { return s.worker }},
	} {
		var looks []int64
		var during []string // the phase of each look
		for _, p := range r.phases {
			for _, s := range p.samples {
				looks, during = append(looks, who.memory(s)), append(during, p.name)
			}
		}
		if first, by := jump(looks); first > 0 {
			grew = append(grew, fmt.Sprintf("%s grew by %s MB at once during %q.", who.name, memoryMB.text(by, 0), during[first]))
		}
	}
	if len(grew) == 0 {
		return
	}
	so := "This session has to be repeated."
	if kept {
		so = "Idle and peak are within their limits all the same."
	}
	fmt.Fprintf(out, "\n%s\nSomething outside, such as a virus scanner, has read the program in memory, and with it 32 MB of Go's crypto library that nobody uses.\n%s\n", strings.Join(grew, "\n"), so)
}
