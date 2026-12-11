package tui

import (
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/vampiricwulf/Moombox/internal/database"
)

// fieldRow returns the details panel's field row labelled label, or nil.
func fieldRow(m *JobDetailsModel, label string) *detailRow {
	for i := range m.rows {
		if m.rows[i].kind == rowField && m.rows[i].label == label {
			return &m.rows[i]
		}
	}
	return nil
}

const edgeReason = "the stream had been live longer than YouTube keeps its segments (~120 h)"

// TestLiveEdgeLine pins the TUI's wording of a late start (owner decision
// PR-R2), the dashboard's liveEdgeText: the reason, and the join point once
// the finalize wrote it; nothing for a capture with no reason, or one whose
// archive records from 0 after all.
//
// Mutants: the join left out; a join of 0 still drawn.
func TestLiveEdgeLine(t *testing.T) {
	join := func(v float64) *float64 { return &v }
	for _, tc := range []struct {
		job  *database.Job
		want string
	}{
		{&database.Job{}, ""},
		{&database.Job{LiveEdgeReason: edgeReason}, "Recorded from the live edge: " + edgeReason},
		{&database.Job{LiveEdgeReason: edgeReason, JoinOffsetSeconds: join(5025)}, "Recorded from the live edge: " + edgeReason + ", joined 1:23:45 in"},
		{&database.Job{LiveEdgeReason: edgeReason, JoinOffsetSeconds: join(0)}, ""},
	} {
		if got := liveEdgeLine(tc.job); got != tc.want {
			t.Errorf("liveEdgeLine(%+v) = %q, want %q", tc.job, got, tc.want)
		}
	}
}

// TestGapFillLine pins the TUI's wording of a gap-fill (owner decision
// PR-R5), the dashboard's gapFillText.
//
// Mutants: the pending line without its spans or deadline; the kept line
// without its reason; an unknown state drawn.
func TestGapFillLine(t *testing.T) {
	now := time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)
	until := now.Add(3 * time.Hour).Format(time.RFC3339)
	pending := gapFillLine(&GapFillView{State: "pending", Spans: 2, Until: until, Reason: "the VOD is not published yet"}, now)
	if !strings.HasPrefix(pending, "Gap-fill pending: 2 spans, until ") || !strings.Contains(pending, "(in 3h") ||
		!strings.HasSuffix(pending, " (the VOD is not published yet)") {
		t.Errorf("pending = %q", pending)
	}
	for _, tc := range []struct {
		g    *GapFillView
		want string
	}{
		{nil, ""},
		{&GapFillView{State: "filled", Spans: 1}, "Gap-fill: filled 1 span"},
		{&GapFillView{State: "filled", Spans: 3, Reason: "one span is past the VOD's end"}, "Gap-fill: filled 3 spans — one span is past the VOD's end"},
		{&GapFillView{State: "kept", Reason: "the archive VOD was deleted"}, "Gap-fill: kept as recorded: the archive VOD was deleted"},
		{&GapFillView{State: "other"}, ""},
	} {
		if got := gapFillLine(tc.g, now); got != tc.want {
			t.Errorf("gapFillLine(%+v) = %q, want %q", tc.g, got, tc.want)
		}
	}
}

// TestDetailsPanelShowsLateStartAndGapFill: the details panel draws both
// lines as the dashboard's dialog does, the gap-fill from the App's
// JobGapFill — asked only for a Finished live Twitch job — and a job switch
// drops the previous job's gap-fill.
//
// Mutants: the Start row left out of buildRows; the Gap-fill row left out;
// the answer not shown; gapFillFor asking for any job
// (the YouTube row asks); its IsVod guard dropped (the Twitch VOD row asks).
func TestDetailsPanelShowsLateStartAndGapFill(t *testing.T) {
	app := NewApp()
	var asked []string
	app.JobGapFill = func(id string) *GapFillView {
		asked = append(asked, id)
		return &GapFillView{State: "kept", Reason: "no archive VOD"}
	}
	app.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	app.taskList.SetJobs([]*database.Job{
		{ID: "tw", Title: "Twitch", Platform: "twitch", Status: database.StatusFinished, CreatedAt: "2026-10-04T10:00:00Z"},
		{ID: "yt", Title: "YouTube", Platform: "youtube", Status: database.StatusFinished, LiveEdgeReason: edgeReason, CreatedAt: "2026-10-04T09:00:00Z"},
		{ID: "twv", Title: "Twitch VOD", Platform: "twitch", IsVod: true, Status: database.StatusFinished, CreatedAt: "2026-10-04T08:00:00Z"},
	})
	app.updateSelectedJob()
	if sel := app.taskList.SelectedJob(); sel == nil || sel.ID != "tw" {
		t.Fatalf("premise lost: selected %v", sel)
	}
	runGapFillCmds(app)
	if r := fieldRow(app.details, "Gap-fill"); r == nil || r.value != "Gap-fill: kept as recorded: no archive VOD" {
		t.Errorf("Gap-fill row = %+v", r)
	}
	if strings.Join(asked, ",") != "tw" {
		t.Errorf("JobGapFill asked for %v, want the Twitch job alone", asked)
	}

	app.taskList.MoveDown()
	app.updateSelectedJob()
	if r := fieldRow(app.details, "Gap-fill"); r != nil {
		t.Errorf("the YouTube job shows the Twitch job's gap-fill: %+v", r)
	}
	if strings.Join(asked, ",") != "tw" {
		t.Errorf("JobGapFill asked for %v; a YouTube job has no gap-fill to ask about", asked)
	}
	if r := fieldRow(app.details, "Start"); r == nil || r.value != "Recorded from the live edge: "+edgeReason {
		t.Errorf("Start row = %+v", r)
	}

	// A Twitch VOD is downloaded whole: it has no gap-fill to ask about.
	app.taskList.MoveDown()
	app.updateSelectedJob()
	if sel := app.taskList.SelectedJob(); sel == nil || sel.ID != "twv" {
		t.Fatalf("premise lost: selected %v", sel)
	}
	if strings.Join(asked, ",") != "tw" {
		t.Errorf("JobGapFill asked for %v; a Twitch VOD has no gap-fill to ask about", asked)
	}
	if r := fieldRow(app.details, "Gap-fill"); r != nil {
		t.Errorf("the Twitch VOD shows a gap-fill: %+v", r)
	}
}

// TestDetailsPanelShowsTheLatencyLine: the Latency row is
// jobstate.LatencyLine's (owner ruling RV-19), drawn for a YouTube job with
// a mode and for one YouTube would not name, and absent for a Twitch job and
// a YouTube job never asked.
//
// Mutant: the Latency row left out of buildRows.
func TestDetailsPanelShowsTheLatencyLine(t *testing.T) {
	m := NewJobDetailsModel()
	m.SetSize(80, 30)
	for _, tc := range []struct {
		job  *database.Job
		want string
	}{
		{&database.Job{ID: "a", Platform: "youtube", Status: database.StatusFinished, LatencyMode: database.LatencyModeNormal}, "Normal latency, suggested chat offset 15 s"},
		{&database.Job{ID: "b", Platform: "youtube", Status: database.StatusFinished, LatencyMode: database.LatencyModeLow, MediaStartTime: "2026-11-27T22:56:50Z"}, "Low latency, suggested chat offset 7 s"},
		{&database.Job{ID: "c", Platform: "youtube", Status: database.StatusFinished, LatencyMode: database.LatencyModeUnstated}, "Not stated by YouTube"},
		{&database.Job{ID: "d", Platform: "youtube", Status: database.StatusFinished}, ""},
		{&database.Job{ID: "e", Platform: "twitch", Status: database.StatusFinished, LatencyMode: database.LatencyModeNormal}, ""},
	} {
		m.SetJob(tc.job)
		r := fieldRow(m, "Latency")
		switch {
		case tc.want == "" && r != nil:
			t.Errorf("%s: Latency row %+v, want none", tc.job.ID, r)
		case tc.want != "" && (r == nil || r.value != tc.want):
			t.Errorf("%s: Latency row %+v, want %q", tc.job.ID, r, tc.want)
		}
	}
}

// runGapFillCmds runs the commands the App queued for the details panel's
// probes the way Bubble Tea would, and gives the gap-fill answers back to
// Update. A re-ask tick is not waited for: it is dropped.
func runGapFillCmds(a *App) {
	cmds := a.setAsideCmds
	a.setAsideCmds = nil
	var run func(tea.Cmd)
	run = func(c tea.Cmd) {
		if c == nil {
			return
		}
		done := make(chan tea.Msg, 1)
		go func() { done <- c() }()
		select {
		case m := <-done:
			switch m := m.(type) {
			case tea.BatchMsg:
				for _, sub := range m {
					run(sub)
				}
			case gapFillMsg:
				a.Update(m)
			}
		case <-time.After(100 * time.Millisecond):
		}
	}
	for _, c := range cmds {
		run(c)
	}
}

// TestGapFillLineParity is the Go half of
// web/tests/fixtures/gap-fill-line-parity.json; the JS half is
// web/tests/job-start-gapfill.test.mjs. The case's gapFill is decoded as the
// job API's wire type, so the keys the dashboard reads are the keys Go sends.
//
// Mutants: the fetching line left out, its done and total swapped, its
// plural wrong, or drawn with nothing wanted.
func TestGapFillLineParity(t *testing.T) {
	raw, err := os.ReadFile("../../web/tests/fixtures/gap-fill-line-parity.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			Name    string          `json:"name"`
			GapFill json.RawMessage `json:"gapFill"`
			Want    string          `json:"want"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	if len(fixture.Cases) < 10 {
		t.Fatalf("fixture has %d cases", len(fixture.Cases))
	}
	for _, c := range fixture.Cases {
		var g GapFillView
		dec := json.NewDecoder(strings.NewReader(string(c.GapFill)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&g); err != nil {
			t.Fatalf("%s: %v", c.Name, err)
		}
		if got := gapFillLine(&g, time.Now()); got != c.Want {
			t.Errorf("%s: got %q, want %q", c.Name, got, c.Want)
		}
	}
}

// While a capture records, the details panel shows how many missed stretches
// are fetched. The answer reads staging off the disk, so it is asked in a
// command, never on the update path, and for the same job and status at most
// once per gapFillAskInterval however often the panel is refreshed (progress
// arrives many times a second). A new status asks at once.
//
// Mutants: JobGapFill called on the update goroutine; no limit (every
// refresh asks); the limit keyed on the job alone (a status change waits);
// the limit never ending (the count never moves); a Downloading job not
// asked; an answer under an older generation shown for the new status; the
// settle tick re-asking inside the interval.
func TestDetailsPanelFollowsAFetchingGapFill(t *testing.T) {
	old := gapFillAskInterval
	gapFillAskInterval = 300 * time.Millisecond
	t.Cleanup(func() { gapFillAskInterval = old })

	app := NewApp()
	var mu sync.Mutex
	var asked []string
	var inUpdate bool
	view := &GapFillView{State: "fetching", Spans: 2}
	app.JobGapFill = func(id string) *GapFillView {
		mu.Lock()
		defer mu.Unlock()
		if inUpdate {
			t.Errorf("JobGapFill called on the update path")
		}
		asked = append(asked, id)
		v := *view
		return &v
	}
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(asked) }
	app.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	job := &database.Job{ID: "tw", Title: "Twitch", Platform: "twitch", Status: database.StatusDownloading, CreatedAt: "2026-10-04T10:00:00Z"}
	app.taskList.SetJobs([]*database.Job{job})
	refresh := func() {
		mu.Lock()
		inUpdate = true
		mu.Unlock()
		app.updateSelectedJob()
		mu.Lock()
		inUpdate = false
		mu.Unlock()
		runGapFillCmds(app)
	}
	refresh()
	if r := fieldRow(app.details, "Gap-fill"); r == nil || r.value != "Gap-fill: 0 of 2 spans fetched" {
		t.Fatalf("Gap-fill row = %+v", r)
	}
	for range 200 {
		refresh()
	}
	if n := count(); n != 1 {
		t.Fatalf("JobGapFill asked %d times in a burst of refreshes, want once", n)
	}

	time.Sleep(gapFillAskInterval + 20*time.Millisecond)
	view = &GapFillView{State: "fetching", Spans: 2, Done: 1}
	refresh()
	if n := count(); n != 2 {
		t.Fatalf("JobGapFill asked %d times after the interval, want 2", n)
	}
	if r := fieldRow(app.details, "Gap-fill"); r == nil || r.value != "Gap-fill: 1 of 2 spans fetched" {
		t.Errorf("Gap-fill row = %+v after the interval", r)
	}

	// A status change is a new key: asked at once, and the stale line goes.
	job.Status = database.StatusFinished
	view = &GapFillView{State: "filled", Spans: 2}
	refresh()
	if n := count(); n != 3 {
		t.Fatalf("JobGapFill asked %d times after a status change, want 3", n)
	}
	if r := fieldRow(app.details, "Gap-fill"); r == nil || r.value != "Gap-fill: filled 2 spans" {
		t.Errorf("Gap-fill row = %+v after the status change", r)
	}
}

// The settle tick a held-back refresh leaves asks again only once the limit
// is met, and only for the ask it was set under.
//
// Mutants: the tick asking inside the interval; the tick's generation not
// checked (it asks for a job the panel left); a tick that never asks (a job
// that goes quiet keeps its last state).
func TestGapFillSettleTick(t *testing.T) {
	old := gapFillAskInterval
	gapFillAskInterval = 200 * time.Millisecond
	t.Cleanup(func() { gapFillAskInterval = old })
	app := NewApp()
	asked := 0
	app.JobGapFill = func(string) *GapFillView { asked++; return nil }
	app.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	app.taskList.SetJobs([]*database.Job{{ID: "tw", Title: "Twitch", Platform: "twitch", Status: database.StatusDownloading, CreatedAt: "2026-10-04T10:00:00Z"}})
	app.updateSelectedJob()
	runGapFillCmds(app)
	gen := app.gapFillGen
	var drain func(tea.Cmd)
	drain = func(c tea.Cmd) {
		if c == nil {
			return
		}
		if b, ok := c().(tea.BatchMsg); ok {
			for _, sub := range b {
				drain(sub)
			}
		}
	}
	tick := func(g int) {
		_, cmd := app.Update(gapFillReaskMsg{Gen: g})
		drain(cmd)
	}
	tick(gen)
	if asked != 1 {
		t.Fatalf("a tick inside the interval asked again: %d asks", asked)
	}
	time.Sleep(gapFillAskInterval + 20*time.Millisecond)
	tick(gen - 1)
	if asked != 1 {
		t.Fatalf("a tick of an older ask asked: %d asks", asked)
	}
	tick(gen)
	if asked != 2 {
		t.Errorf("the tick after the interval made %d asks in all, want 2", asked)
	}
}

// An answer that outlives its ask is dropped: one for a job or status the
// panel has moved on from must not be drawn.
//
// Mutant: the generation not checked.
func TestGapFillAnswerForAnOlderAskIsDropped(t *testing.T) {
	app := NewApp()
	app.JobGapFill = func(string) *GapFillView { return nil }
	app.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	app.taskList.SetJobs([]*database.Job{{ID: "tw", Title: "Twitch", Platform: "twitch", Status: database.StatusDownloading, CreatedAt: "2026-10-04T10:00:00Z"}})
	app.updateSelectedJob()
	stale := gapFillMsg{JobID: "tw", Gen: app.gapFillGen - 1, View: &GapFillView{State: "fetching", Spans: 5, Done: 5}}
	app.Update(stale)
	if r := fieldRow(app.details, "Gap-fill"); r != nil {
		t.Errorf("an older ask's answer was drawn: %+v", r)
	}
}
