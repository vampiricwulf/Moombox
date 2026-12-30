package main

import (
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/notifications"
	"github.com/vampiricwulf/Moombox/internal/notifications/notificationtest"
	"github.com/vampiricwulf/Moombox/internal/ythelper"
)

// newTestHelperAlerts is the alerter as a run of the program makes it that finds
// the open-alert file at path. The recorder has what it sends.
func newTestHelperAlerts(t *testing.T, path string) (*helperAlerts, *notificationtest.Recorder) {
	t.Helper()
	rec := notificationtest.New()
	return newHelperAlerts(rec, restart(t, path), &nopLogger{}), rec
}

// helperSays is what the watch says of one of the two that fails.
func helperSays(reason string) ythelper.State {
	return ythelper.State{Failing: true, Reason: reason, Since: time.Now(), NextCheck: time.Now().Add(5 * time.Minute)}
}

// titles are those of the messages so far, in their order.
func titles(rec *notificationtest.Recorder) []string {
	var all []string
	for _, c := range rec.Calls() {
		all = append(all, c.Title)
	}
	return all
}

func wantTitles(t *testing.T, rec *notificationtest.Recorder, want ...string) {
	t.Helper()
	if got := titles(rec); !slices.Equal(got, want) {
		t.Errorf("sent %q, want %q", got, want)
	}
}

// wantOpen compares what the file at path has open.
func wantOpen(t *testing.T, path string, tokens, signatures bool) {
	t.Helper()
	if d := restart(t, path).snapshot(); d.SidecarDown != tokens || d.SignaturesDown != signatures {
		t.Errorf("the file has tokens open: %v, signatures: %v; want %v, %v", d.SidecarDown, d.SignaturesDown, tokens, signatures)
	}
}

func TestHelperAlertMessages(t *testing.T) {
	const (
		some = "Some YouTube downloads, such as members-only and age-restricted videos, may fail until this clears."
		most = "Most YouTube downloads may fail or use lower quality until this clears."
	)
	field := func(name, value string) notifications.Field { return notifications.Field{Name: name, Value: value} }
	for name, c := range map[string]struct {
		status             ythelper.Status
		tokens, signatures bool // which alerts are open then
		title, text        string
		fields             []notifications.Field
		endTitle, endText  string
	}{
		"tokens": {
			ythelper.Status{Tokens: helperSays("no *answer*")}, true, false,
			"YouTube Tokens Failing", some, []notifications.Field{field("Reason", `no \*answer\*`)},
			"YouTube Tokens Working Again", "Moombox can make YouTube tokens again.",
		},
		"signatures": {
			ythelper.Status{Signatures: helperSays("player_1 fails")}, false, true,
			"YouTube Signatures Failing", most, []notifications.Field{field("Reason", `player\_1 fails`)},
			"YouTube Signatures Working Again", "Moombox can solve YouTube signatures again.",
		},
		"both for one reason": {
			ythelper.Status{Tokens: helperSays("no worker"), Signatures: helperSays("no worker")}, true, true,
			"YouTube Helper Failing", most, []notifications.Field{field("Reason", "no worker")},
			"YouTube Helper Working Again", "Moombox can make YouTube tokens and solve YouTube signatures again.",
		},
		"both, each for its own": {
			ythelper.Status{Tokens: helperSays("no *answer*"), Signatures: helperSays("")}, true, true,
			"YouTube Helper Failing", most,
			[]notifications.Field{field("Reason (tokens)", `no \*answer\*`), field("Reason (signatures)", "unknown")},
			"YouTube Helper Working Again", "Moombox can make YouTube tokens and solve YouTube signatures again.",
		},
		"nobody knows why": {
			ythelper.Status{Tokens: helperSays("")}, true, false,
			"YouTube Tokens Failing", some, []notifications.Field{field("Reason", "unknown")},
			"YouTube Tokens Working Again", "Moombox can make YouTube tokens again.",
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), openAlertsFileName)
			a, rec := newTestHelperAlerts(t, path)
			a.onChange(c.status)
			wantOpen(t, path, c.tokens, c.signatures)
			a.onChange(ythelper.Status{})
			wantOpen(t, path, false, false)
			want := []notificationtest.Call{
				{Title: c.title, Description: c.text, Type: notifications.TypeError, Fields: c.fields,
					Opts: notifications.SendOptions{Event: "sidecar_down"}},
				{Title: c.endTitle, Description: c.endText, Type: notifications.TypeSuccess,
					Opts: notifications.SendOptions{Event: "sidecar_restored"}},
			}
			if got := rec.Calls(); !reflect.DeepEqual(got, want) {
				t.Errorf("sent\n\t%+v\nwant\n\t%+v", got, want)
			}
		})
	}
}

// The watch reports every new reason and every check that has failed, and an operator
// wants to hear of a failure once.
func TestHelperAlertIsSentOnce(t *testing.T) {
	a, rec := newTestHelperAlerts(t, filepath.Join(t.TempDir(), openAlertsFileName))
	for _, reason := range []string{"no answer", "no answer", "something else"} {
		a.onChange(ythelper.Status{Tokens: helperSays(reason)})
	}
	wantTitles(t, rec, "YouTube Tokens Failing")
	a.onChange(ythelper.Status{})
	a.onChange(ythelper.Status{Tokens: helperSays("again")})
	wantTitles(t, rec, "YouTube Tokens Failing", "YouTube Tokens Working Again", "YouTube Tokens Failing")
}

func TestHelperAlertsOneAfterTheOther(t *testing.T) {
	path := filepath.Join(t.TempDir(), openAlertsFileName)
	a, rec := newTestHelperAlerts(t, path)
	tokens, signatures := helperSays("no answer"), helperSays("no solver answers")
	steps := []struct {
		status       ythelper.Status
		sent         []string
		tokens, sigs bool
	}{
		{ythelper.Status{Tokens: tokens}, []string{"YouTube Tokens Failing"}, true, false},
		{ythelper.Status{Tokens: tokens, Signatures: signatures}, []string{"YouTube Signatures Failing"}, true, true},
		{ythelper.Status{Signatures: signatures}, []string{"YouTube Tokens Working Again"}, false, true},
		// The one ends in the same change in which the other begins. What is wrong now comes last.
		{ythelper.Status{Tokens: tokens}, []string{"YouTube Signatures Working Again", "YouTube Tokens Failing"}, true, false},
		{ythelper.Status{}, []string{"YouTube Tokens Working Again"}, false, false},
	}
	var want []string
	for _, s := range steps {
		a.onChange(s.status)
		want = append(want, s.sent...)
		wantTitles(t, rec, want...)
		wantOpen(t, path, s.tokens, s.sigs)
	}
	// Tokens fail too when signatures begin to, but the message is about signatures only.
	want2 := []notifications.Field{{Name: "Reason", Value: "no solver answers"}}
	if calls := rec.Calls(); len(calls) > 1 && !reflect.DeepEqual(calls[1].Fields, want2) {
		t.Errorf("the message about signatures has the fields %+v, want %+v", calls[1].Fields, want2)
	}
}

// A success comes with every token and every signature, so it must cost nothing. It
// does not end what the watch says is failing either: the watch knows which player has
// to work for that.
func TestHelperSuccessWithNothingLeftOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), openAlertsFileName)
	a, rec := newTestHelperAlerts(t, path)
	both := func() { a.succeeded(ythelper.Tokens); a.succeeded(ythelper.Signatures) }
	if n := testing.AllocsPerRun(100, both); n != 0 {
		t.Errorf("a success allocates %v times although no alert is open", n)
	}
	a.onChange(ythelper.Status{Signatures: helperSays("no solver answers")})
	if n := testing.AllocsPerRun(100, both); n != 0 {
		t.Errorf("a success allocates %v times while signatures fail", n)
	}
	wantTitles(t, rec, "YouTube Signatures Failing")
	wantOpen(t, path, false, true)
}

func TestManySuccessesCloseAHelperAlertOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), openAlertsFileName)
	first, _ := newTestHelperAlerts(t, path)
	first.onChange(ythelper.Status{Tokens: helperSays("no worker"), Signatures: helperSays("no worker")})
	a, rec := newTestHelperAlerts(t, path)
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("panic: %v", r)
				}
			}()
			a.succeeded([]ythelper.Capability{ythelper.Tokens, ythelper.Signatures}[i%2])
		})
	}
	wg.Wait()
	got := titles(rec)
	slices.Sort(got)
	if want := []string{"YouTube Signatures Working Again", "YouTube Tokens Working Again"}; !slices.Equal(got, want) {
		t.Errorf("sent %q, want each of %q once", got, want)
	}
	wantOpen(t, path, false, false)
}

// After stop the operator hears nothing, and the file keeps what they have heard: an
// alert that is open stays open for the next run, and one that nobody got is not there.
func TestNoHelperMessageAfterStop(t *testing.T) {
	path := filepath.Join(t.TempDir(), openAlertsFileName)
	first, _ := newTestHelperAlerts(t, path)
	first.onChange(ythelper.Status{Tokens: helperSays("no answer")})

	a, rec := newTestHelperAlerts(t, path)
	a.stop()
	a.succeeded(ythelper.Tokens)
	a.onChange(ythelper.Status{Signatures: helperSays("no solver answers")})
	a.onChange(ythelper.Status{})
	wantTitles(t, rec)
	wantOpen(t, path, true, false)
}

// slowSender takes its first message only when it is told to. The recorder has the
// messages in the order in which it took them.
type slowSender struct {
	*notificationtest.Recorder
	begun       atomic.Int32
	asked, take chan struct{}
}

func newSlowSender() *slowSender {
	return &slowSender{Recorder: notificationtest.New(), asked: make(chan struct{}), take: make(chan struct{})}
}

func (s *slowSender) Send(title, text string, kind notifications.NotificationType, fields []notifications.Field, o notifications.SendOptions) {
	if s.begun.Add(1) == 1 {
		close(s.asked)
		<-s.take
	}
	s.Recorder.Send(title, text, kind, fields, o)
}

// during calls f on another goroutine and returns when it is sending its message. The
// channel is closed when f has returned.
func (s *slowSender) during(t *testing.T, f func()) <-chan struct{} {
	t.Helper()
	done := inBackground(t, f)
	select {
	case <-s.asked:
	case <-done:
		t.Fatal("nothing is sent")
	}
	return done
}

// inBackground calls f and returns a channel that is closed when it has returned.
func inBackground(t *testing.T, f func()) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("panic: %v", r)
			}
		}()
		f()
	}()
	return done
}

func TestStopWaitsForAHelperMessageOnItsWay(t *testing.T) {
	s := newSlowSender()
	a := newHelperAlerts(s, nil, &nopLogger{})
	changed := s.during(t, func() { a.onChange(ythelper.Status{Tokens: helperSays("no answer")}) })
	stopped := inBackground(t, a.stop)
	select {
	case <-stopped:
		t.Error("stop has returned, and a message is still being sent")
	case <-time.After(50 * time.Millisecond):
	}
	close(s.take)
	<-changed
	<-stopped
}

// A token is made on another goroutine at the moment when the watch gives up. The
// last message has to be the one that is true.
func TestHelperMessagesComeInTheOrderOfWhatHappens(t *testing.T) {
	s := newSlowSender()
	a := newHelperAlerts(s, nil, &nopLogger{})
	a.tokens.open = true // from a run before this one
	made := s.during(t, func() { a.succeeded(ythelper.Tokens) })
	failed := inBackground(t, func() { a.onChange(ythelper.Status{Tokens: helperSays("no answer")}) })
	select {
	case <-failed: // too early, or its message has to wait
	case <-time.After(50 * time.Millisecond):
	}
	close(s.take)
	<-made
	<-failed
	wantTitles(t, s.Recorder, "YouTube Tokens Working Again", "YouTube Tokens Failing")
}

// panickySender panics at one of its messages, before it has taken it or after.
type panickySender struct {
	*notificationtest.Recorder
	panicsAt, sent int
	takesIt        bool
}

func (s *panickySender) Send(title, text string, kind notifications.NotificationType, fields []notifications.Field, o notifications.SendOptions) {
	s.sent++
	if s.sent != s.panicsAt || s.takesIt {
		s.Recorder.Send(title, text, kind, fields, o)
	}
	if s.sent == s.panicsAt {
		panic("no webhook today")
	}
}

// Whoever made a token must not lose it because of a webhook, so a panic ends in the
// alerter. Nobody knows then whether the message has got out. The operator may hear of a
// failure twice, but always hears of it, in this run and in the next.
func TestAPanicInAHelperMessage(t *testing.T) {
	const (
		tokensFail, tokensWork = "YouTube Tokens Failing", "YouTube Tokens Working Again"
		signaturesFail         = "YouTube Signatures Failing"
	)
	fail := ythelper.Status{Tokens: helperSays("no answer")}
	well := ythelper.Status{}
	for name, c := range map[string]struct {
		leftOpen    bool // by an earlier run, for tokens
		panicsAt    int
		until       func(a *helperAlerts) // the message that panics is the last in it
		open        [2]bool               // in the file then: tokens, signatures
		then        func(a *helperAlerts)
		lost, taken []string // what is sent in all if the message is lost, and if it got out
	}{
		"that tokens fail": {
			panicsAt: 1, until: func(a *helperAlerts) { a.onChange(fail) },
			then:  func(a *helperAlerts) { a.succeeded(ythelper.Tokens); a.onChange(fail); a.onChange(well) },
			lost:  []string{tokensFail, tokensWork},
			taken: []string{tokensFail, tokensFail, tokensWork},
		},
		"that tokens fail, and that is over soon": {
			panicsAt: 1, until: func(a *helperAlerts) { a.onChange(fail) },
			then:  func(a *helperAlerts) { a.onChange(well); a.onChange(fail) },
			lost:  []string{tokensWork, tokensFail},
			taken: []string{tokensFail, tokensWork, tokensFail},
		},
		"that they work again": {
			panicsAt: 2, until: func(a *helperAlerts) { a.onChange(fail); a.onChange(well) },
			then:  func(a *helperAlerts) { a.succeeded(ythelper.Tokens); a.onChange(fail) },
			lost:  []string{tokensFail, tokensFail},
			taken: []string{tokensFail, tokensWork, tokensFail},
		},
		"that they work again, after a restart": {
			leftOpen: true, panicsAt: 1, until: func(a *helperAlerts) { a.succeeded(ythelper.Tokens) },
			then:  func(a *helperAlerts) { a.succeeded(ythelper.Tokens); a.onChange(fail) },
			lost:  []string{tokensFail},
			taken: []string{tokensWork, tokensFail},
		},
		"that they work again, while signatures begin to fail": {
			panicsAt: 2, until: func(a *helperAlerts) {
				a.onChange(fail)
				a.onChange(ythelper.Status{Signatures: helperSays("no solver answers")})
			},
			open: [2]bool{false, true}, then: func(a *helperAlerts) {},
			lost:  []string{tokensFail, signaturesFail},
			taken: []string{tokensFail, tokensWork, signaturesFail},
		},
	} {
		for _, takesIt := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, got out: %v", name, takesIt), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), openAlertsFileName)
				if c.leftOpen {
					first, _ := newTestHelperAlerts(t, path)
					first.onChange(fail)
				}
				s := &panickySender{Recorder: notificationtest.New(), panicsAt: c.panicsAt, takesIt: takesIt}
				a := newHelperAlerts(s, restart(t, path), &nopLogger{})
				// returns fails the test if f panics, or does not return.
				returns := func(what string, f func()) {
					t.Helper()
					select {
					case <-inBackground(t, f):
					case <-time.After(5 * time.Second):
						t.Fatalf("%s: it does not return", what)
					}
				}
				returns("the message that panics", func() { c.until(a) })
				wantOpen(t, path, c.open[0], c.open[1])

				next, rec := newTestHelperAlerts(t, path)
				next.onChange(fail)
				wantTitles(t, rec, tokensFail)

				returns("what comes after it", func() { c.then(a) })
				want := c.lost
				if takesIt {
					want = c.taken
				}
				wantTitles(t, s.Recorder, want...)
				returns("stop", a.stop)
			})
		}
	}
}
