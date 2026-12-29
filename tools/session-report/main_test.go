package main

import (
	"context"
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
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

func TestMemoryOfThisProcess(t *testing.T) {
	const size = 128 << 20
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
	file := mapped(t, testProgram(t)) // Other programs can use the same memory for it.
	sum := 0
	for i := 0; i < len(file); i += 4096 {
		sum += int(file[i])
	}
	if grown := memory() - start; sum == 0 || grown > int64(len(file)/8) {
		t.Errorf("with a file of %d MB the process has %d MB more, want no difference", len(file)>>20, grown>>20)
	}
	block := reserve(t, size)
	if grown := memory() - start; grown > size/8 {
		t.Errorf("with %d MB that it does not use the process has %d MB more, want no difference", size>>20, grown>>20)
	}
	for i := 0; i < size; i += 4096 {
		block[i] = 1
	}
	if grown := memory() - start; grown < size*7/8 || grown > size*9/8 {
		t.Errorf("with %d MB that it uses the process has %d MB more", size>>20, grown>>20)
	}
}

func TestTheProgramFindsOnlyItsOwnFolders(t *testing.T) {
	folder := t.TempDir()
	a := newAudience(t, "")
	ours := append(os.Environ(),
		"MOOMBOX_PPROF=1", "_MOOMBOX_LAUNCHER_VERSION=2.10.4", "_MOOMBOX_CHILD=0", "Moombox_No_Tui=0",
		"LOCALAPPDATA=/elsewhere", "LocalAppData=/elsewhere", "APPDATA=/elsewhere", "USERPROFILE=/elsewhere",
		"TEMP=/elsewhere", "TMP=/elsewhere", "TMPDIR=/elsewhere", "HOME=/elsewhere",
		"XDG_CACHE_HOME=/elsewhere", "XDG_CONFIG_HOME=/elsewhere", "XDG_DATA_HOME=/elsewhere",
		"KEPT=as it is")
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
		{6, "moombox", 1}, {7, "moombox", 20}, {8, "node.exe", 300}, {9, "ffmpeg", 4000}, {10, "FFprobe.exe", 50000},
	})
	if want := (sample{main: 20, helper: 301, helpers: 2, ffmpeg: 54000}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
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
		{"the known player", func(r *report) { r.known[2]++ }, map[string]verdict{player: fail}},
		{"the file", func(r *report) { r.size++ }, map[string]verdict{size: fail}},
		{"no session", func(r *report) { r.phases, r.tokens, r.whole = nil, nil, false }, map[string]verdict{idle: notMeasured, peak: notMeasured, token: notMeasured}},
		{"half a session", func(r *report) { r.whole = false }, map[string]verdict{idle: notMeasured, peak: notMeasured}},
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

// reportOn runs the tool with the stand-in for a Moombox.
func reportOn(t *testing.T, ctx context.Context, args ...string) result {
	t.Helper()
	folder := filepath.Join(t.TempDir(), "folder")
	var out, errs strings.Builder
	code := run(ctx, append(append([]string{"-dir", folder}, args...), testProgram(t)), &out, &errs)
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
	if len(n) != 9 {
		t.Fatalf("the phase %q has the numbers %v", phase, n)
	}
	return inMB{n[1], n[2]}, inMB{n[3], n[4]}, inMB{n[5], n[6]}, inMB{n[7], n[8]}
}

// has checks that a text is in the output.
func (r result) has(t *testing.T, text string) {
	t.Helper()
	if !strings.Contains(r.out, text) {
		t.Errorf("the output does not say %q", text)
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
	if got := r.numbers(t, "Idle, Moombox with its helper"); got[0] != idle {
		t.Errorf("idle is %v MB, want %v", got[0], idle)
	}
	if got := r.numbers(t, "Peak, Moombox with its helper, without FFmpeg"); got[0] != peak {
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
