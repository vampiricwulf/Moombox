package main

import (
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAStepThatIsNoGrowthOfItsOwn(t *testing.T) {
	for _, c := range []struct {
		name string
		mb   []int64 // one look after the other
		want int     // the first look that shows the step, 0 without one
	}{
		{"between two looks", []int64{25, 25, 57, 57}, 2},
		{"while somebody looks", []int64{25, 25, 34, 57, 57}, 2},
		{"in the image of the real program", []int64{11, 11, 45, 45}, 2},
		{"after some memory was given back", []int64{38, 38, 22, 43, 54, 54}, 3},
		{"some time after the start", []int64{0, 0, 9, 21, 21, 21, 53, 53, 40}, 6},

		// The worker has grown like this in measurements.
		{"a worker that opens a page", []int64{0, 19, 32, 35, 51, 53, 53, 53}, 0},
		{"a worker that prepares a player", []int64{0, 25, 41, 57, 23, 26, 33, 40, 51, 52, 52}, 0},
		{"a worker that loads a player", []int64{1, 26, 24, 24, 24}, 0},
		{"a worker that was idle before", []int64{11, 11, 26, 42, 57, 58, 58}, 0},

		{"a program that has it from the start", []int64{0, 32, 32, 32}, 0},
		{"a program after another one", []int64{36, 36, 0, 32, 32, 32}, 0},
		{"nothing special", []int64{25, 25, 26, 25, 25, 26}, 0},
		{"half as much", []int64{25, 25, 41, 41, 41, 41}, 0},
		{"twice as much", []int64{25, 25, 89, 89, 89, 89}, 0},
		{"as much less", []int64{57, 57, 25, 25, 25, 25}, 0},
		{"a step that does not stay", []int64{25, 25, 57, 25, 25, 25}, 0},
		{"the last look", []int64{25, 25, 57}, 0},
		{"nothing", nil, 0},
	} {
		var looks []int64
		for _, mb := range c.mb {
			looks = append(looks, mb<<20)
		}
		if got, _ := jump(looks); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}

func TestASessionThatHasToBeRepeated(t *testing.T) {
	const mb = 1 << 20
	const repeat, kept = "This session has to be repeated.", "Idle and peak are within their limits all the same."
	looks := func(main, worker, node int64) []sample {
		return slices.Repeat([]sample{{main: main * mb, worker: worker * mb, helper: (worker + node) * mb}}, 5)
	}
	for _, c := range []struct {
		name        string
		idle, later []sample
		want        []string // only on Windows does anybody know such a step
		good        bool     // whether idle and peak keep to their limits
	}{
		{"Moombox", append(looks(25, 0, 0)[:3], looks(57, 0, 0)...), looks(57, 0, 0),
			[]string{`Moombox grew by 32 MB at once during "idle"`, repeat}, false},
		{"the helper", looks(25, 0, 0), append(looks(25, 90, 0), looks(25, 124, 0)...),
			[]string{`The helper grew by 34 MB at once during "later"`, repeat}, false},
		{"both", looks(25, 80, 0), append(looks(57, 80, 0), looks(57, 113, 0)...),
			[]string{`Moombox grew by 32 MB at once during "later"`, `The helper grew by 33 MB at once during "later"`, repeat}, false},
		{"no harm done", looks(25, 0, 0), looks(57, 0, 0),
			[]string{`Moombox grew by 32 MB at once during "later"`, kept}, true},
		{"Node", looks(25, 0, 50), looks(25, 0, 82), nil, false},
		{"nothing", looks(25, 0, 0), looks(27, 0, 0), nil, true},
	} {
		r := &report{whole: true, noPlayer: "there is none"}
		r.add(phase{name: "idle", took: time.Second}, c.idle)
		r.add(phase{name: "later", took: time.Second}, c.later)
		var out strings.Builder
		if good := r.print(&out); good != c.good {
			t.Errorf("%s: the report is good: %v, want %v\n%s", c.name, good, c.good, out.String())
		}
		for _, text := range []string{
			`Moombox grew by 32 MB at once during "idle"`, `Moombox grew by 32 MB at once during "later"`,
			`The helper grew by 33 MB at once during "later"`, `The helper grew by 34 MB at once during "later"`,
			" grew by ", repeat, kept,
		} {
			want := runtime.GOOS == "windows" && (slices.Contains(c.want, text) || text == " grew by " && c.want != nil)
			if got := strings.Contains(out.String(), text); got != want {
				t.Errorf("%s: the output says %q: %v, want %v\n%s", c.name, text, got, want, out.String())
			}
		}
	}
}
