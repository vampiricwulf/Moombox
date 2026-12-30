package main

import (
	"runtime"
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

// A target that was missed stays missed, whatever this finds. So a mistake here costs a
// session that is repeated for nothing, or a search for growth that is none.
func TestAStepThatIsNoGrowthOfItsOwn(t *testing.T) {
	for _, c := range []struct {
		name       string
		has, asked []int64
		want       int // the first look that shows it, 0 without one
	}{
		{"between two looks", []int64{25, 25, 25, 25, 57, 57, 57, 57}, nil, 4},
		{"around a look", []int64{25, 25, 25, 25, 34, 57, 57, 57, 57}, nil, 4},
		{"it asks for that much", []int64{25, 25, 25, 25, 57, 57, 57, 57}, []int64{100, 100, 100, 100, 132, 132, 132, 132}, 0},
		{"a climb", []int64{11, 11, 11, 11, 30, 43, 45, 62, 64, 64, 64, 64}, nil, 0},
		{"it does not stay", []int64{25, 25, 25, 25, 57, 57, 57, 25, 25, 25, 25}, nil, 0},

		// The script worker did this in measurements.
		{"a worker that prepares a player", []int64{11, 11, 11, 11, 15, 27, 35, 43, 54, 21, 24, 25, 30, 34, 38, 41, 45, 50, 53, 52, 53, 38, 28, 28, 28, 28},
			[]int64{100, 100, 100, 100, 106, 117, 126, 134, 144, 116, 116, 117, 122, 127, 131, 134, 139, 144, 146, 145, 147, 130, 120, 120, 120, 120}, 0},
		{"a worker that opens a page", []int64{11, 11, 11, 11, 13, 21, 27, 31, 33, 35, 34, 34, 34, 34}, []int64{100, 100, 100, 100, 109, 113, 121, 125, 126, 129, 127, 127, 127, 127}, 0},
	} {
		if got, _ := jump(looksAt(c.has, c.asked)); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
	// What the program has asked for meanwhile is its own.
	if _, by := jump(looksAt([]int64{25, 25, 25, 25, 60, 60, 60, 60}, []int64{100, 100, 100, 100, 103, 103, 103, 103})); by != 32<<20 {
		t.Errorf("of 35 MB, 3 of them asked for, %d came on top, want 32", by>>20)
	}
}

// After such a step a session has to be repeated only if the targets would pass without it,
// and until then they are missed.
func TestASessionWithAStep(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("nobody knows such a step there")
	}
	for later, want := range map[int64]struct{ says, not string }{
		57:  {"Idle would pass without these MB, with 25.0 MB.\nThis session has to be repeated.\n", "even without"},
		180: {"Peak is missed even without these MB, with 148.0 MB.\n", "repeated"},
	} {
		r := &report{whole: true, noPlayer: "there is none"}
		now := time.Now()
		for _, part := range []struct {
			name string
			has  []int64 // in MB, for five looks each
		}{{"idle", []int64{25, 57, 57}}, {"later", []int64{later}}} {
			var samples []sample
			for _, mb := range part.has {
				for range 5 {
					one := newSample(1, []member{{1, "moombox", mb << 20, 200 << 20}})
					one.at, now = now, now.Add(50*time.Millisecond)
					samples = append(samples, one)
				}
			}
			r.add(phase{name: part.name, took: time.Second}, samples)
		}
		var out strings.Builder
		good := r.print(&out)
		if good || !strings.Contains(out.String(), want.says) || strings.Contains(out.String(), want.not) {
			t.Errorf("with %d MB later the report is good: %v, and says\n%s\nwant it to say %q and nothing of %q", later, good, out.String(), want.says, want.not)
		}
	}
}
