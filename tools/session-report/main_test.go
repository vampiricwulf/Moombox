package main

import (
	"cmp"
	"context"
	"errors"
	"io"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

func TestMemoryOfThisProcess(t *testing.T) {
	// On Windows 32 MB can come on top at any time, and stay: something else has read the
	// whole memory of the process, with a buffer that Go's crypto library never touches.
	const size, tolerance = 128 << 20, 48 << 20
	memory := func() int64 {
		t.Helper()
		m, err := memoryOf(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	start := memory()
	if start < 1<<20 {
		t.Errorf("the process has %d bytes, want more than a program can do with", start)
	}
	path := filepath.Join(t.TempDir(), "zeros")
	if err := cmp.Or(os.WriteFile(path, nil, 0o600), os.Truncate(path, size)); err != nil {
		t.Fatal(err)
	}
	file := mapped(t, path) // Other programs can use the same memory for it.
	sum := 0
	for i := 0; i < size; i += 4096 {
		sum += int(file[i])
	}
	if grown := memory() - start; sum != 0 || grown > tolerance {
		t.Errorf("with a file of %d MB the process has %d MB more, want no difference", size>>20, grown>>20)
	}
	block := reserve(t, size)
	if grown := memory() - start; grown > tolerance {
		t.Errorf("with %d MB that it does not use the process has %d MB more, want no difference", size>>20, grown>>20)
	}
	for i := 0; i < size; i += 4096 {
		block[i] = 1
	}
	if grown := memory() - start; grown < size-tolerance || grown > size+tolerance {
		t.Errorf("with %d MB that it uses the process has %d MB more", size>>20, grown>>20)
	}
}

func TestTheProgramGetsNothingOfOurs(t *testing.T) {
	folder := t.TempDir()
	a := newAudience(t, "")
	ours := append(os.Environ(),
		"MOOMBOX_PPROF=1", "_MOOMBOX_LAUNCHER_VERSION=2.10.4", "_MOOMBOX_CHILD=0", "Moombox_No_Tui=0",
		"LOCALAPPDATA=/elsewhere", "LocalAppData=/elsewhere", "APPDATA=/elsewhere", "USERPROFILE=/elsewhere",
		"TEMP=/elsewhere", "TMP=/elsewhere", "TMPDIR=/elsewhere", "HOME=/elsewhere",
		"XDG_CACHE_HOME=/elsewhere", "XDG_CONFIG_HOME=/elsewhere", "XDG_DATA_HOME=/elsewhere",
		"GOGC=/elsewhere", "GoMemLimit=/elsewhere", "GODEBUG=/elsewhere", "GOMAXPROCS=/elsewhere", "NODE_OPTIONS=/elsewhere",
		"PATH=/elsewhere", "Path=/elsewhere", "KEPT=as it is")
	env := environment(ours, folder)
	if !slices.Contains(env, "KEPT=as it is") {
		t.Error("another variable is gone")
	}
	for _, v := range env {
		if strings.Contains(v, "/elsewhere") {
			t.Errorf("the program gets %s", v)
		}
	}
	cmd := exec.Command(testProgram(t), "child", "somebody", "0")
	cmd.Dir, cmd.Env = folder, env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	a.wantAllInside(t, folder, "program")
}

func TestWhoIsWho(t *testing.T) {
	got := newSample(7, []member{
		{6, "moombox", 1, 0}, {7, "moombox", 20, 0}, {8, "node.exe", 300, 0}, {9, "ffmpeg", 4000, 0}, {10, "FFprobe.exe", 50000, 0},
	})
	if got.main != 20 || got.helper != 301 || got.helpers != 2 || got.ffmpeg != 54000 {
		t.Errorf("got %+v, want 20 for Moombox, 301 for two helpers and 54000 for FFmpeg", got)
	}
}

func TestTheFiguresOfAPhase(t *testing.T) {
	got := summarize([]sample{
		{main: 50, helper: 10, ffmpeg: 1},
		{main: 10, helper: 0, ffmpeg: 900},
		{main: 20, helper: 60, ffmpeg: 2},
	})
	want := figures{
		main:   spread{median: 20, highest: 50},
		helper: spread{median: 10, highest: 60},
		both:   spread{median: 60, highest: 80}, // not 50 and 60: that was at two different times
		ffmpeg: spread{median: 2, highest: 900},
	}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	if got := summarize([]sample{{main: 10}, {main: 40}, {main: 20}, {main: 30}}).main; got != (spread{25, 40}) {
		t.Errorf("four samples give %+v, want the median between the middle two", got)
	}
}

func TestAPhaseThatSaysTooLittle(t *testing.T) {
	alone, helped := sample{main: 1}, sample{main: 1, helper: 1, helpers: 1}
	for _, c := range []struct {
		name    string
		p       phase
		samples []sample
		fine    bool
	}{
		{"all samples", phase{took: 25 * time.Second}, slices.Repeat([]sample{alone}, 500), true},
		{"half of them", phase{took: 25 * time.Second}, slices.Repeat([]sample{alone}, 250), true},
		{"hardly any", phase{took: 25 * time.Second}, slices.Repeat([]sample{alone}, 25), false},
		{"none", phase{took: 25 * time.Second}, nil, false},
		{"one of a moment", phase{took: 30 * time.Millisecond}, []sample{alone}, true},
		{"none of a moment", phase{took: 30 * time.Millisecond}, nil, false},
		{"tokens", phase{took: time.Second, tokens: 3}, []sample{alone, helped, alone}, true},
		{"tokens without a helper", phase{took: time.Second, tokens: 3}, []sample{alone, alone, alone}, false},
	} {
		r := new(report)
		if err := r.add(c.p, c.samples); (err == nil) != c.fine {
			t.Errorf("%s: got the error %v", c.name, err)
		}
		// What comes later says nothing about who made the tokens.
		seen := c.p.tokens > 0 && c.fine
		r.add(phase{}, []sample{alone})
		if r.seen != seen {
			t.Errorf("%s: the helper that made the tokens was seen: %v", c.name, r.seen)
		}
		r.add(phase{}, []sample{helped})
		if r.seen != seen {
			t.Errorf("%s: the helper that made the tokens was seen: %v", c.name, r.seen)
		}
	}
}

func TestPassAndFail(t *testing.T) {
	const mb = 1 << 20
	const idle, peak, token, player, size = "Idle, Moombox with its helper", "Peak, Moombox with its helper, without FFmpeg",
		"Cold token", "Known player, from a cold start", "The program file on Windows"
	for _, c := range []struct {
		name   string
		change func(*report)
		want   map[string]verdict // where it is not a pass
	}{
		{"everything at its limit", func(*report) {}, nil},
		{"idle after a recording", func(r *report) { r.phases[2].both.median++ }, map[string]verdict{idle: fail}},
		{"a peak", func(r *report) { r.phases[1].both.highest++ }, map[string]verdict{peak: fail}},
		{"a peak while idle", func(r *report) { r.phases[0].both.highest = 131 * mb }, map[string]verdict{peak: fail}},
		{"the first token", func(r *report) { r.tokens[0]++ }, map[string]verdict{token: fail}},
		{"a token that was not cold", func(r *report) { r.helped = true }, map[string]verdict{token: fail}},
		{"a token from nobody", func(r *report) { r.seen = false }, map[string]verdict{token: fail}},
		{"the known player", func(r *report) { r.known[2]++ }, map[string]verdict{player: fail}},
		{"the file", func(r *report) { r.size++ }, map[string]verdict{size: fail}},
		{"no session", func(r *report) { r.phases, r.tokens, r.whole = nil, nil, false }, map[string]verdict{idle: notMeasured, peak: notMeasured, token: notMeasured}},
		{"half a session", func(r *report) { r.whole = false }, map[string]verdict{idle: notMeasured, peak: notMeasured}},
		{"a whole session without phases", func(r *report) { r.phases = nil }, map[string]verdict{idle: fail, peak: fail}},
		{"no player", func(r *report) { r.known, r.noPlayer = nil, "why" }, map[string]verdict{player: notMeasured}},
	} {
		r := &report{
			phases: []phase{
				{name: "idle", figures: figures{both: spread{20 * mb, 60 * mb}}},
				{name: "live recording", figures: figures{both: spread{90 * mb, 130 * mb}, ffmpeg: spread{0, 500 * mb}}},
				{name: "idle after a recording", figures: figures{both: spread{35 * mb, 40 * mb}}},
			},
			whole:  true,
			tokens: []time.Duration{1500 * time.Millisecond, time.Hour, time.Hour},
			seen:   true,
			known:  []time.Duration{1, time.Hour, 150 * time.Millisecond, time.Hour, 2},
			size:   52_000_000,
		}
		c.change(r)
		want := map[string]verdict{idle: pass, peak: pass, token: pass, player: pass}
		if runtime.GOOS == "windows" {
			want[size] = pass
		}
		for name, v := range c.want {
			if _, ok := want[name]; ok {
				want[name] = v
			}
		}
		got := map[string]verdict{}
		for _, target := range r.targets() {
			got[target.name] = target.verdict()
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %v, want %v", c.name, got, want)
		}
		missed := slices.Contains(slices.Collect(maps.Values(want)), fail)
		if ok := r.print(io.Discard); ok == missed {
			t.Errorf("%s: the report is good: %v", c.name, ok)
		}
	}
}

// A part passes with a quarter of its samples, so the output says how many there were.
func TestTheNumberOfSamples(t *testing.T) {
	r := &report{whole: true, noPlayer: "there is none"}
	if err := r.add(phase{name: "idle", took: 2 * time.Second}, slices.Repeat([]sample{{main: 3 << 20}}, 17)); err != nil {
		t.Error(err)
	}
	var out strings.Builder
	r.print(&out)
	if n := (result{out: out.String()}).numbers(t, "idle"); len(n) != 10 || n[0] != 2 || n[1] != 17 || n[2] != 3 {
		t.Errorf("the line has %v, want 2 seconds, 17 samples and 3 MB", n)
	}
}

// With as many digits as its limit, a miss by little would look like a hit.
func TestAMissByLittle(t *testing.T) {
	for known, want := range map[time.Duration]string{
		146 * time.Millisecond:    "0.15 s 0.15 s PASS",
		150 * time.Millisecond:    "0.15 s 0.15 s PASS",
		150400 * time.Microsecond: "0.1504 s 0.15 s FAIL",
		154 * time.Millisecond:    "0.154 s 0.15 s FAIL",
		156 * time.Millisecond:    "0.16 s 0.15 s FAIL",
	} {
		var out strings.Builder
		(&report{known: []time.Duration{known}}).print(&out)
		line := result{out: out.String()}.line(t, "Known player, from a cold start")
		if got := strings.Join(strings.Fields(line), " "); got != want {
			t.Errorf("%v: the line says %q, want %q", known, got, want)
		}
	}
}

// watched returns a watcher of a program. refused says which of its looks fail.
func watched(refused func(look int) bool) *watcher {
	looks := 0
	return watch(7, func() ([]member, error) {
		if looks++; refused(looks) {
			return nil, errors.New("refused")
		}
		return []member{{7, "moombox", 20, 0}}, nil
	})
}

// A phase can be shorter than the time between two samples.
func TestEveryPhaseHasASample(t *testing.T) {
	w := watched(func(int) bool { return false })
	defer w.stop()
	for range 3 {
		before := time.Now()
		samples, err := w.take()
		if err != nil || len(samples) == 0 || samples[0].main != 20 {
			t.Fatalf("got the samples %+v and the error %v", samples, err)
		}
		last := samples[len(samples)-1]
		if last.at.Before(before) || last.at.After(time.Now()) || last.program != 7 || len(last.members) != 1 {
			t.Errorf("got the sample %+v, want it from now and with its process", last)
		}
	}
	for range 1000 { // questions, which leave none
		w.helped()
	}
	if samples, _ := w.take(); len(samples) > 500 {
		t.Errorf("got %d samples of a moment", len(samples))
	}
}

// Some looks fail because of a process that is just ending. A second without a single one
// that does not is too long, whatever comes after it.
func TestLooksThatAreRefused(t *testing.T) {
	w := watched(func(look int) bool { return look%4 != 0 })
	for range 2 {
		if _, err := w.helped(); err != nil {
			t.Errorf("three of four looks failed: %v", err)
		}
	}
	w.stop()

	w = watched(func(look int) bool { return 1 < look && look <= 1+samplesPerSecond })
	var err error
	for i := 0; i < 100 && err == nil; i++ {
		_, err = w.helped()
		time.Sleep(20 * time.Millisecond)
	}
	if err == nil {
		t.Error("nobody says that a second is missing")
	}
	if _, err := w.take(); err == nil {
		t.Error("a second is missing, and the samples after it make up for that")
	}
	w.stop()

	w = watch(7, func() ([]member, error) { return []member{{8, "node", 20, 0}}, nil })
	defer w.stop()
	if _, err := w.helped(); !errors.Is(err, errEnded) {
		t.Errorf("without the program the error is %v", err)
	}
}

// testProgram is the stand-in for a built Moombox.
func testProgram(t *testing.T) string {
	t.Helper()
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return program
}

// syntheticPlayer is a small one with the shape of YouTube's.
const syntheticPlayer = "../../internal/jsworker/testdata/synth_player.js"

// result is what a run of the tool gives.
type result struct {
	code      int
	out, errs string
	folder    string
}

// said is what the tool has said last while it works. In a session that is the phase.
var said voice

type voice struct{ atomic.Value }

func (v *voice) Write(p []byte) (int, error) {
	v.Store(string(p))
	return len(p), nil
}

func (v *voice) is(phase string) bool {
	last, _ := v.Load().(string)
	return strings.HasSuffix(last, " "+phase+"\n")
}

// reportOn runs the tool with the stand-in for a Moombox.
func reportOn(t *testing.T, ctx context.Context, args ...string) result {
	t.Helper()
	folder := filepath.Join(t.TempDir(), "folder")
	var out, errs strings.Builder
	code := run(ctx, append(append([]string{"-dir", folder}, args...), testProgram(t)), &out, io.MultiWriter(&errs, &said))
	r := result{code, out.String(), errs.String(), folder}
	t.Logf("exit code %d\n%s%s", r.code, r.errs, r.out)
	if strings.Contains(r.out+r.errs, "secret") {
		t.Error("the tool prints a token, an address, or what is in the log")
	}
	if want := strings.Contains(r.out, "FAIL") || strings.Contains(r.out, "Went wrong") || ctx.Err() != nil; (r.code == 1) != want || r.code > 1 {
		t.Errorf("the exit code is %d", r.code)
	}
	return r
}

// session runs the tool with a short session, and without the times of a player.
func session(t *testing.T, ctx context.Context) result {
	t.Helper()
	original := lengths
	t.Cleanup(func() { lengths = original })
	lengths = sessionLengths{
		idle: 400 * time.Millisecond, live: time.Second, pause: 400 * time.Millisecond, video: time.Second,
		helper: time.Minute, others: time.Minute,
	}
	if os.Getenv(customVariable) == alwaysHelped {
		lengths.helper, lengths.others = 400*time.Millisecond, 400*time.Millisecond
	}
	return reportOn(t, ctx, "-live", liveID, "-video", videoID, "-player", "none")
}

// line returns what follows name in the line that begins with it.
func (r result) line(t *testing.T, name string) string {
	t.Helper()
	for line := range strings.Lines(r.out) {
		if rest, ok := strings.CutPrefix(line, name+" "); ok {
			return rest
		}
	}
	t.Fatalf("the output has no line %q", name)
	return ""
}

// numbers returns the numbers in that line.
func (r result) numbers(t *testing.T, name string) (numbers []float64) {
	t.Helper()
	for _, word := range strings.Fields(r.line(t, name)) {
		if n, err := strconv.ParseFloat(strings.Trim(word, ",()"), 64); err == nil {
			numbers = append(numbers, n)
		}
	}
	return numbers
}

// inMB is a spread as the output has it.
type inMB struct{ median, highest float64 }

// memory returns the figures of a phase.
func (r result) memory(t *testing.T, phase string) (main, helper, both, ffmpeg inMB) {
	t.Helper()
	n := r.numbers(t, phase)
	if len(n) != 10 || n[1] < 1 {
		t.Fatalf("the phase %q has the numbers %v", phase, n)
	}
	return inMB{n[2], n[3]}, inMB{n[4], n[5]}, inMB{n[6], n[7]}, inMB{n[8], n[9]}
}

// has checks that a text is in the output.
func (r result) has(t *testing.T, text string) {
	t.Helper()
	if !strings.Contains(r.out, text) {
		t.Errorf("the output does not say %q", text)
	}
}

// wantNoPass checks that a run gives no good word to a session, nor a good exit code.
func (r result) wantNoPass(t *testing.T) {
	t.Helper()
	for _, name := range []string{"Idle, Moombox with its helper", "Peak, Moombox with its helper, without FFmpeg", "Cold token"} {
		if line := r.line(t, name); strings.Contains(line, "PASS") {
			t.Errorf("%s: the line says %q, and nobody has measured that", name, line)
		}
	}
	if r.code != 1 {
		t.Errorf("the exit code is %d, want 1", r.code)
	}
}

// wantAllInside checks that no process that has come would leave anything outside of a
// folder. The folders in except do not count.
func (a *audience) wantAllInside(t *testing.T, folder string, except ...string) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.present) == 0 {
		t.Error("nobody has come")
	}
	names := []string{folder} // it can have two, and the system gives either
	if parent, err := filepath.EvalSymlinks(filepath.Dir(folder)); err == nil {
		names = append(names, filepath.Join(parent, filepath.Base(folder)))
	}
	for _, p := range a.present {
		for what, path := range p.Folders {
			inside := slices.ContainsFunc(names, func(name string) bool {
				rel, err := filepath.Rel(name, path)
				return err == nil && filepath.IsLocal(rel)
			})
			if !inside && !slices.Contains(except, what) {
				t.Errorf("the %s folder of %s is %s, want it inside %s", what, p.Role, path, folder)
			}
		}
		if !slices.Equal(p.Moombox, []string{"_MOOMBOX_CHILD=1"}) {
			t.Errorf("%s gets the variables %q", p.Role, p.Moombox)
		}
	}
}

// wantNoBrowser checks that nobody who has come could open a page.
func (a *audience) wantNoBrowser(t *testing.T) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, p := range a.present {
		if !slices.Equal(p.Finds, []string{"ffmpeg", "ffprobe"}) {
			t.Errorf("%s finds %q, want only FFmpeg: with the others Moombox opens its dashboard in the browser", p.Role, p.Finds)
			return
		}
	}
}

// wantDeleted checks that nothing of a folder is left.
func wantDeleted(t *testing.T, folder string) {
	t.Helper()
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Errorf("the folder is still there (%v)", err)
	}
}

func TestASession(t *testing.T) {
	a := newAudience(t, "")
	r := session(t, t.Context())

	main, helper, both, ffmpeg := r.memory(t, "live recording")
	if main.highest < 1 || helper.highest < helperMB || ffmpeg.highest < ffmpegMB {
		t.Errorf("while the stream was recorded Moombox had up to %v MB, the helper %v and FFmpeg %v", main.highest, helper.highest, ffmpeg.highest)
	}
	if both.highest < helper.highest || both.highest > main.highest+helper.highest+1 {
		t.Errorf("Moombox and the helper had %v MB together, want it without FFmpeg", both.highest)
	}
	for _, idle := range []string{"idle", "idle after a recording"} {
		if _, helper, _, _ := r.memory(t, idle); helper.highest != 0 {
			t.Errorf("%s: a helper with %v MB was there", idle, helper.highest)
		}
	}
	if _, helper, _, _ := r.memory(t, "three tokens"); helper.highest < helperMB {
		t.Errorf("the helper had up to %v MB while it made tokens", helper.highest)
	}

	at, idle, peak := 0, 0.0, 0.0
	for _, name := range []string{"start", "idle", "live recording", "until the helper ends", "idle after a recording", "three tokens", "after the tokens", "video"} {
		next := strings.Index(r.out, "\n"+name+" ")
		if next <= at {
			t.Errorf("%q does not follow what it should", name)
		}
		at = next
		_, _, both, _ := r.memory(t, name)
		if strings.HasPrefix(name, "idle") {
			idle = max(idle, both.median)
		}
		peak = max(peak, both.highest)
	}
	if got := r.numbers(t, "Idle, Moombox with its helper"); math.Abs(got[0]-idle) > 0.06 {
		t.Errorf("idle is %v MB, want %v", got[0], idle)
	}
	if got := r.numbers(t, "Peak, Moombox with its helper, without FFmpeg"); math.Abs(got[0]-peak) > 0.06 {
		t.Errorf("the peak is %v MB, want %v", got[0], peak)
	}

	if s := r.numbers(t, "Three tokens, one after another"); len(s) != 3 || s[0] < coldTokenTakes.Seconds() || s[1] > s[0] || s[2] > s[0] {
		t.Errorf("the tokens took %v s, want the first from a cold start", s)
	}
	r.has(t, "Downloading")
	r.has(t, "Finished")
	if strings.Contains(r.out, "Went wrong") {
		t.Error("something went wrong")
	}
	if got, want := a.roles(), (map[string]int{"moombox": 1, "helper": 2, "ffmpeg": 2, "cancel " + liveID: 1}); !reflect.DeepEqual(got, want) {
		t.Errorf("there came %v, want %v", got, want)
	}
	a.wantAllInside(t, r.folder)
	a.wantNoBrowser(t)
	a.wantNobody(t)
	wantDeleted(t, r.folder)
}

// A program that does everything that it should not.
func TestASessionThatGoesWrong(t *testing.T) {
	a := newAudience(t, alwaysHelped)
	r := session(t, t.Context())
	if _, helper, _, _ := r.memory(t, "idle after a recording"); helper.median < helperMB {
		t.Errorf("the helper has %v MB, want at least %d", helper.median, helperMB)
	}
	if line := r.line(t, "Cold token"); !strings.Contains(line, "FAIL: a helper was running") {
		t.Errorf("the cold token's line says %q", line)
	}
	if line := r.line(t, "Peak, Moombox with its helper, without FFmpeg"); !strings.Contains(line, "not measured: the session was not whole") {
		t.Errorf("the peak's line says %q", line)
	}
	r.has(t, "live recording: the status is Error")
	if a.roles()["cancel "+liveID] != 1 {
		t.Error("the recording that never was could still come")
	}
	r.has(t, "Finished")
	r.has(t, "still running after the program had ended: session-report") // Linux cuts the name
	a.wantNobody(t)
	wantDeleted(t, r.folder)
}

// somebody starts a process that ends with the test, and waits until it has some memory.
func somebody(t *testing.T) *exec.Cmd {
	t.Helper()
	newAudience(t, "")
	cmd := exec.Command(testProgram(t), "child", "somebody", "1")
	in, e1 := cmd.StdinPipe()
	out, e2 := cmd.StdoutPipe()
	if err := cmp.Or(e1, e2, cmd.Start()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		cmd.Wait()
	})
	if _, err := out.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	return cmd
}

// Whoever is left behind has to be found and ended, whether or not the system says how
// much memory it has.
func TestWhoBelongsToTheProgram(t *testing.T) {
	cmd := somebody(t)
	f, err := newFamily(cmd.Process)
	if err != nil {
		t.Fatal(err)
	}
	defer f.close()
	check := func(what string, told bool) {
		t.Helper()
		members, err := f.members()
		if len(members) != 1 || members[0].id != cmd.Process.Pid || members[0].name == "" || (members[0].memory > 0) != told || (err == nil) != told {
			t.Errorf("%s: got %+v and the error %v, want process %d", what, members, err, cmd.Process.Pid)
		}
	}
	check("a process", true)
	older(t)
	check("a process on an older system", false)
	f.end()
	if left := f.outlast(time.Minute); left != "" {
		t.Errorf("still running: %s", left)
	}
}

// Windows and Linux have not always said how much memory a process has for itself.
func TestAnOlderSystem(t *testing.T) {
	older(t)
	if got, err := memoryOf(os.Getpid()); err == nil || err == errEnded {
		t.Errorf("this process has %d bytes, and the error is %v", got, err)
	}
	a := newAudience(t, alwaysHelped)
	r := session(t, t.Context())
	r.wantNoPass(t)
	r.has(t, "start: the memory cannot be read")
	r.has(t, "still running after the program had ended: session-report")
	a.wantNobody(t)
	wantDeleted(t, r.folder)
}

func TestASessionThatNobodySees(t *testing.T) {
	program := 0
	for _, c := range []struct {
		name         string
		see          func(everybody []member) ([]member, error)
		wrong, token string
		last         string // the last phase
	}{
		{"no memory", func(everybody []member) ([]member, error) {
			for i := range everybody {
				everybody[i].memory = 0
			}
			return everybody, nil
		}, "start: the memory cannot be read", "not measured", "start"},
		{"nothing from the tokens on", func(everybody []member) ([]member, error) {
			if said.is("three tokens") {
				return nil, errors.New("refused")
			}
			return everybody, nil
		}, "three tokens: the memory cannot be read: refused", "not measured", "three tokens"},
		{"no helper", func(everybody []member) ([]member, error) {
			if len(everybody) == 1 { // as in the beginning
				program = everybody[0].id
			}
			return slices.DeleteFunc(everybody, func(m member) bool { return m.id != program }), nil
		}, "three tokens: no helper was in sight", "FAIL: the helper that made it was not in sight", "video"},
	} {
		t.Run(c.name, func(t *testing.T) {
			original := membersOf
			t.Cleanup(func() { membersOf = original })
			membersOf = func(f *family) ([]member, error) {
				everybody, err := f.members()
				if err != nil {
					return everybody, err
				}
				return c.see(everybody)
			}
			a := newAudience(t, "")
			r := session(t, t.Context())
			r.wantNoPass(t)
			r.has(t, "Went wrong\n\n"+c.wrong)
			if line := r.line(t, "Cold token"); !strings.Contains(line, c.token) {
				t.Errorf("the cold token's line says %q, want %q", line, c.token)
			}
			if !said.is(c.last) {
				t.Errorf("the session did not go as far as %q, or farther", c.last)
			}
			a.wantNobody(t)
		})
	}
}

func TestAProgramThatEndsByItself(t *testing.T) {
	a := newAudience(t, shortLived)
	r := session(t, t.Context())
	r.memory(t, "idle") // what there is
	r.has(t, "the program has ended by itself (exit status 7)")
	if strings.Contains(r.out, "three tokens") || strings.Contains(r.out, "still running") {
		t.Error("the session went on without the program, or a process did")
	}
	a.wantNobody(t)
	wantDeleted(t, r.folder)
}

// The port was free when the tool looked. That can change before the program takes it.
func TestAnotherProgramAtThePort(t *testing.T) {
	a := newAudience(t, stranger)
	r := session(t, t.Context())
	r.has(t, "start: another program is at the port")
	if strings.Contains(r.out, "live recording") {
		t.Error("the session went on with it")
	}
	a.wantNobody(t)
}

func TestAnInterruptedSession(t *testing.T) {
	a := newAudience(t, "")
	ctx, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	go func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("panic: %v", r)
			}
		}()
		for a.roles()["helper"] == 0 && t.Context().Err() == nil {
			time.Sleep(10 * time.Millisecond)
		}
		interrupt()
	}()
	r := session(t, ctx)
	if r.out != "" || !strings.Contains(r.errs, "interrupted") {
		t.Errorf("the output is %q and %q, want no report", r.out, r.errs)
	}
	a.wantNobody(t)
	wantDeleted(t, r.folder)
}

func TestThePlayerAlone(t *testing.T) {
	a := newAudience(t, "")
	r := reportOn(t, t.Context(), "-keep", "-player", syntheticPlayer)
	for _, name := range []string{"A new player, from a cold start", "A known player, from a cold start"} {
		if s := r.numbers(t, name); len(s) != 4 || s[0] < s[2] || s[0] > s[3] || s[1] != 5 {
			t.Errorf("%s: %v, want the median of 5 between the lowest and the highest", name, s)
		}
	}
	for _, name := range []string{"Idle, Moombox with its helper", "Peak, Moombox with its helper, without FFmpeg", "Cold token"} {
		if line := r.line(t, name); !strings.Contains(line, "not measured: there was no session") {
			t.Errorf("%s: the line says %q", name, line)
		}
	}
	want := map[string]int{"worker": 10, wire.OpPrepare: 5, wire.OpLoad: 10, wire.OpSolve: 10}
	if got := a.roles(); !reflect.DeepEqual(got, want) {
		t.Errorf("there came %v, want %v", got, want)
	}
	a.wantAllInside(t, r.folder)
	a.wantNoBrowser(t)
	a.wantNobody(t)
	if _, err := os.Stat(r.folder); err != nil {
		t.Errorf("the folder was not kept: %v", err)
	}
}

func TestAPlayerThatIsNone(t *testing.T) {
	a := newAudience(t, "")
	r := reportOn(t, t.Context(), "-player", "main_test.go")
	r.has(t, "Went wrong\n\na player from a cold start: the script worker refuses player.prepare (script)")
	a.wantNobody(t)
}

// That is a fault. A program from before the script worker says why it wants none.
func TestAWorkerThatSaysNoHello(t *testing.T) {
	original := lengths
	t.Cleanup(func() { lengths = original })
	for custom, want := range map[string]struct{ error, log string }{
		crashing: {"the script worker says no hello (exit status 2)", "panic: " + secret},
		silent:   {"the script worker says no hello", ""},
		hanging:  {"the script worker has not answered within 1.5s, and was ended", ""},
	} {
		if custom == hanging {
			lengths.player = 1500 * time.Millisecond
		}
		a := newAudience(t, custom)
		r := reportOn(t, t.Context(), "-keep", "-player", syntheticPlayer)
		r.has(t, "Went wrong\n\na player from a cold start: "+want.error+"\n")
		r.has(t, "not measured: "+want.error+"\n")
		words := filepath.Join(r.folder, "printed.txt")
		r.has(t, "\nWhat the program itself says is in "+words+".\n")
		if log, err := os.ReadFile(words); err != nil || !strings.Contains(string(log), want.log) {
			t.Errorf("the log says %q (%v), want %q", log, err, want.log)
		}
		a.wantNobody(t)
		lengths = original
	}
	newAudience(t, crashing)
	r := reportOn(t, t.Context(), "-player", syntheticPlayer)
	r.has(t, "\nWhat the program itself says is in printed.txt, which -keep keeps.\n")
}

// Two versions of the protocol differ mostly at their end.
func TestAWorkerWithAnotherProtocol(t *testing.T) {
	newAudience(t, foreign)
	r := reportOn(t, t.Context(), "-player", syntheticPlayer)
	r.has(t, `the script worker speaks protocol "`+otherProtocol+`", this tool "`+wire.Protocol+`"`)
}

func TestAProgramWithoutAWorkerMode(t *testing.T) {
	newAudience(t, oldRelease)
	r := reportOn(t, t.Context(), "-player", syntheticPlayer)
	r.has(t, "not measured: the program has no script worker")
	wantDeleted(t, r.folder)
}

func TestWithoutAPlayer(t *testing.T) {
	r := reportOn(t, t.Context(), "-player", "none")
	r.has(t, "not measured: there is no player none")
	if runtime.GOOS != "windows" {
		return
	}
	file, err := os.Stat(testProgram(t))
	if err != nil {
		t.Fatal(err)
	}
	if n, want := r.numbers(t, "The program file on Windows"), float64(file.Size())/1e6; len(n) != 2 || math.Abs(n[0]-want) > 0.06 {
		t.Errorf("the file has %v MB, want %v", n, want)
	}
}

// On Windows FFmpeg's folder is not ours, and what else is there would open a browser.
func TestFFmpegBesideOthers(t *testing.T) {
	folder, ext := t.TempDir(), ""
	if runtime.GOOS == "windows" {
		ext = ".EXE"
	}
	t.Setenv("PATH", folder)
	if r := reportOn(t, t.Context(), "-player", "none"); r.code == 1 && runtime.GOOS != "windows" { // where the file is too big
		t.Error("without FFmpeg nothing works")
	}
	for _, name := range []string{"ffmpeg", "ffprobe", "Explorer"} {
		if err := os.WriteFile(filepath.Join(folder, name+ext), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var out, errs strings.Builder
	code := run(t.Context(), []string{"-dir", filepath.Join(t.TempDir(), "new"), "-player", "none", testProgram(t)}, &out, &errs)
	if refused := strings.Contains(errs.String(), filepath.Join(folder, "Explorer"+ext)); refused != (runtime.GOOS == "windows") || refused != (out.Len() == 0) {
		t.Errorf("the exit code is %d\n%s%s", code, errs.String(), out.String())
	}
}

// The folder is deleted in the end, so it must not be somebody's.
func TestAFolderThatIsNotEmpty(t *testing.T) {
	folder := t.TempDir()
	mine := filepath.Join(folder, "mine")
	if err := os.WriteFile(mine, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errs strings.Builder
	if code := run(t.Context(), []string{"-dir", folder, "-player", "none", testProgram(t)}, &out, &errs); code != 1 {
		t.Errorf("the exit code is %d, want 1", code)
	}
	entries, err := os.ReadDir(folder)
	if err != nil || len(entries) != 1 {
		t.Errorf("the folder has %v, %v, want only what was there", entries, err)
	}
}

func TestWrongArguments(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"one", "two"},
		{"-live", liveID, "program"},
		{"-video", videoID, "program"},
		{"-unknown", "program"},
	} {
		var out, errs strings.Builder
		if code := run(t.Context(), args, &out, &errs); code != 2 || out.Len() != 0 || errs.Len() == 0 {
			t.Errorf("%q: the exit code is %d and the output %q, want 2 and only an error", args, code, out.String())
		}
	}
}
