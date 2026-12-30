package main

import (
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// looksAt makes looks at a process, 50 ms apart. has and asked are in MB, and without
// asked the process has asked for all of it long before.
func looksAt(has, asked []int64) (looks []look) {
	begin := time.Now()
	for i, mb := range has {
		l := look{at: begin.Add(time.Duration(i) * 50 * time.Millisecond), memory: mb << 20, committed: 200 << 20}
		if asked != nil {
			l.committed = asked[i] << 20
		}
		looks = append(looks, l)
	}
	return looks
}

func TestAStepThatIsNoGrowthOfItsOwn(t *testing.T) {
	for _, c := range []struct {
		name       string
		has, asked []int64
		want       int // the first look that shows it, 0 without one
	}{
		{"between two looks", []int64{25, 25, 25, 25, 57, 57, 57, 57}, nil, 4},
		{"after a longer time", []int64{25, 25, 26, 25, 25, 25, 26, 58, 57, 57, 57}, nil, 7},
		{"around a look", []int64{25, 25, 25, 25, 34, 57, 57, 57, 57}, nil, 4},
		{"half and half around a look", []int64{25, 25, 25, 25, 41, 57, 57, 57, 57}, nil, 4},
		{"in the image of the real program", []int64{11, 11, 11, 11, 45, 45, 45, 45}, nil, 4},
		{"while the program takes some for itself", []int64{25, 28, 31, 34, 69, 72, 75, 78, 81}, []int64{100, 103, 106, 109, 112, 115, 118, 121, 124}, 4},
		{"while the program asks for more ahead", []int64{5, 5, 5, 5, 38, 38, 38, 38}, []int64{51, 51, 51, 51, 54, 54, 54, 54}, 4},
		{"after it gave some back", []int64{38, 38, 38, 22, 43, 54, 54, 54, 54}, []int64{100, 100, 100, 84, 84, 84, 84, 84, 84}, 4},

		{"it asks for that much", []int64{25, 25, 25, 25, 57, 57, 57, 57}, []int64{100, 100, 100, 100, 132, 132, 132, 132}, 0},
		{"it asks for a third of that", []int64{25, 25, 25, 25, 57, 57, 57, 57}, []int64{100, 100, 100, 100, 111, 111, 111, 111}, 0},
		{"it asks for one half and then the other", []int64{25, 25, 25, 25, 41, 57, 57, 57, 57}, []int64{100, 100, 100, 100, 116, 132, 132, 132, 132}, 0},
		{"it asks for that much, and uses it a moment later", []int64{25, 25, 25, 25, 25, 57, 57, 57, 57}, []int64{100, 100, 100, 100, 132, 132, 132, 132, 132}, 0},
		{"it gives back what it never used", []int64{25, 25, 25, 25, 25, 25, 25, 25}, []int64{132, 132, 132, 132, 100, 100, 100, 100}, 0},

		{"a climb", []int64{11, 11, 30, 43, 45, 62, 64, 64}, nil, 0},
		{"a climb after a while", []int64{11, 11, 11, 11, 30, 43, 45, 62, 64, 64, 64, 64}, nil, 0},
		{"a climb that pauses", []int64{27, 27, 43, 59, 61, 80, 90}, nil, 0},
		{"a climb that pauses, after a while", []int64{27, 27, 27, 27, 43, 59, 61, 80, 90, 90, 90, 90}, nil, 0},
		{"a climb that slows down", []int64{11, 11, 11, 11, 27, 43, 48, 50, 51, 51, 51}, nil, 0},
		{"two halves, and then nobody looks", []int64{25, 25, 41, 57, 57, 57}, nil, 0},
		{"two halves with a pause", []int64{25, 25, 25, 25, 41, 41, 57, 57, 57, 57}, nil, 0},
		{"a step, and then more", []int64{25, 25, 57, 57, 80, 100}, nil, 0},
		{"a step after a while, and then more", []int64{25, 25, 25, 25, 57, 57, 80, 100, 100, 100, 100}, nil, 0},

		// The script worker did this in measurements.
		{"a worker that prepares a player", []int64{11, 11, 11, 11, 15, 27, 35, 43, 54, 21, 24, 25, 30, 34, 38, 41, 45, 50, 53, 52, 53, 38, 28, 28, 28, 28},
			[]int64{100, 100, 100, 100, 106, 117, 126, 134, 144, 116, 116, 117, 122, 127, 131, 134, 139, 144, 146, 145, 147, 130, 120, 120, 120, 120}, 0},
		{"a worker that opens a page", []int64{11, 11, 11, 11, 13, 21, 27, 31, 33, 35, 34, 34, 34, 34}, []int64{100, 100, 100, 100, 109, 113, 121, 125, 126, 129, 127, 127, 127, 127}, 0},

		{"nothing special", []int64{25, 25, 26, 25, 25, 26, 25, 25}, nil, 0},
		{"half as much", []int64{25, 25, 25, 25, 41, 41, 41, 41}, nil, 0},
		{"twice as much", []int64{25, 25, 25, 25, 89, 89, 89, 89}, nil, 0},
		{"as much less", []int64{57, 57, 57, 57, 25, 25, 25, 25}, nil, 0},
		{"it does not stay", []int64{25, 25, 25, 25, 57, 57, 57, 25, 25, 25, 25}, nil, 0},
		{"a new program", []int64{25, 25, 25, 57, 57, 57, 57}, nil, 0},
		{"the end comes too soon", []int64{25, 25, 25, 25, 57, 57, 57}, nil, 0},
		{"nothing", nil, nil, 0},
	} {
		if got, _ := jump(looksAt(c.has, c.asked)); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
	// What the program has asked for meanwhile is its own.
	if _, by := jump(looksAt([]int64{25, 25, 25, 25, 60, 60, 60, 60}, []int64{100, 100, 100, 100, 103, 103, 103, 103})); by != 32<<20 {
		t.Errorf("of 35 MB, 3 of them asked for, %d came on top, want 32", by>>20)
	}
	if _, by := jump(looksAt([]int64{25, 25, 25, 25, 57, 57, 57, 57}, []int64{100, 100, 100, 100, 98, 98, 98, 98})); by != 32<<20 {
		t.Errorf("of 32 MB, while 2 others were given back, %d came on top, want 32", by>>20)
	}
}

// How many looks there are says little: one more comes at the end of each part of the
// session, and on a busy PC they come late.
func TestAStepTakesTime(t *testing.T) {
	const ms = time.Millisecond
	calm, after := []time.Duration{0, 50 * ms, 100 * ms, 150 * ms}, []time.Duration{200 * ms, 250 * ms, 300 * ms, 350 * ms}
	for _, c := range []struct {
		name          string
		before, after []time.Duration
		want          int
	}{
		{"as it should be", calm, after, 4},
		{"a part ends meanwhile", append(calm[:4:4], 151*ms), append([]time.Duration{200 * ms, 201 * ms}, after[1:]...), 5},
		{"nobody knows what came before", []time.Duration{147 * ms, 148 * ms, 149 * ms, 150 * ms}, after, 0},
		{"nobody knows what came after", calm, []time.Duration{200 * ms, 201 * ms, 202 * ms, 203 * ms, 204 * ms}, 0},
		{"too few looks after it", calm, []time.Duration{200 * ms, 600 * ms, 1000 * ms}, 0},
		{"too long between two looks", calm, []time.Duration{1150 * ms, 1200 * ms, 1250 * ms, 1300 * ms, 1350 * ms}, 0},
	} {
		var looks []look
		begin := time.Now()
		for _, d := range c.before {
			looks = append(looks, look{at: begin.Add(d), memory: 25 << 20})
		}
		for _, d := range c.after {
			looks = append(looks, look{at: begin.Add(d), memory: 57 << 20})
		}
		if got, _ := jump(looks); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}

// What a session is worth after such a step.
func TestASessionWithAStep(t *testing.T) {
	type state struct{ main, worker, second, node int64 } // what they have for five looks, in MB; 0 is not there
	const like = "This looks like something outside that has read the program in memory, such as a virus scanner, and with it 32 MB of Go's crypto library that nobody uses. If it comes again in the same part of a new session, and a session on Linux has these MB as well, it is the program's own.\n"
	const repeat = "This session has to be repeated.\n"
	for _, c := range []struct {
		name        string
		idle, later []state
		half        bool // whether something went wrong with the session
		want        string
	}{
		{"idle would pass", []state{{main: 25}, {main: 57}, {main: 57}}, []state{{main: 57}}, false,
			"Moombox grew at once, during \"idle\", by 32 MB that it had not just asked Windows for.\n" + like +
				"Idle would pass without these MB, with 25.0 MB.\n" + repeat},
		{"idle was missed before", []state{{main: 40}}, []state{{main: 72}}, false,
			"Moombox grew at once, during \"later\", by 32 MB that it had not just asked Windows for.\n" + like +
				"Idle is missed even without these MB, with 40.0 MB.\n"},
		{"the peak is missed by more", []state{{main: 25}, {main: 57}, {main: 57}}, []state{{main: 180}}, false,
			"Moombox grew at once, during \"idle\", by 32 MB that it had not just asked Windows for.\n" + like +
				"Idle would pass without these MB, with 25.0 MB.\nPeak is missed even without these MB, with 148.0 MB.\n"},
		{"the helper", []state{{main: 25}}, []state{{main: 25, worker: 90}, {main: 25, worker: 124}}, false,
			"The helper grew at once, during \"later\", by 34 MB that it had not just asked Windows for.\n" + like +
				"Peak would pass without these MB, with 115.0 MB.\n" + repeat},
		{"a helper that has ended", []state{{main: 25}}, []state{{main: 25, worker: 20}, {main: 25, worker: 54}, {main: 25, second: 110}}, false,
			"The helper grew at once, during \"later\", by 34 MB that it had not just asked Windows for.\n" + like +
				"Peak is missed even without these MB, with 135.0 MB.\n"},
		{"both", []state{{main: 25}}, []state{{main: 25, worker: 90}, {main: 57, worker: 90}, {main: 57, worker: 123}}, false,
			"Moombox grew at once, during \"later\", by 32 MB that it had not just asked Windows for.\n" +
				"The helper grew at once, during \"later\", by 33 MB that it had not just asked Windows for.\n" + like +
				"Peak would pass without these MB, with 115.0 MB.\n" + repeat},
		{"no harm done", []state{{main: 25}}, []state{{main: 57}}, false,
			"Moombox grew at once, during \"later\", by 32 MB that it had not just asked Windows for.\n" + like +
				"Idle and peak pass all the same.\n"},
		{"half a session", []state{{main: 25}}, []state{{main: 57}}, true,
			"Moombox grew at once, during \"later\", by 32 MB that it had not just asked Windows for.\n" + like},
		{"Node, which has nothing of Go's", []state{{main: 25, node: 50}}, []state{{main: 25, node: 82}}, false, ""},
		{"nothing", []state{{main: 25}}, []state{{main: 27}}, false, ""},
	} {
		r := &report{whole: !c.half, noPlayer: "there is none"}
		now := time.Now()
		for _, part := range []struct {
			name   string
			states []state
		}{{"idle", c.idle}, {"later", c.later}} {
			var samples []sample
			for _, s := range part.states {
				for range 5 {
					members := slices.DeleteFunc([]member{
						{1, "moombox", s.main << 20, 200 << 20}, {2, "moombox", s.worker << 20, 200 << 20},
						{3, "moombox", s.second << 20, 200 << 20}, {4, "node", s.node << 20, 200 << 20},
					}, func(m member) bool { return m.memory == 0 })
					one := newSample(1, members)
					one.at = now
					samples = append(samples, one)
					now = now.Add(50 * time.Millisecond)
				}
			}
			r.add(phase{name: part.name, took: time.Second}, samples)
		}
		want := c.want
		if runtime.GOOS != "windows" { // where nobody knows such a step
			want = ""
		}
		var out, all strings.Builder
		if r.printSteps(&out); strings.TrimPrefix(out.String(), "\n") != want {
			t.Errorf("%s: got\n%s\nwant\n%s", c.name, out.String(), want)
		}
		verdicts := ""
		for _, target := range r.targets()[:2] {
			verdicts += string(target.verdict())
		}
		if good := r.print(&all); good == strings.Contains(verdicts, "FAIL") || !strings.Contains(all.String(), out.String()) {
			t.Errorf("%s: with the verdicts %s the report is good: %v\n%s", c.name, verdicts, good, all.String())
		}
	}
}
