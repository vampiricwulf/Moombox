package main

import (
	"path/filepath"
	"reflect"
	"slices"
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

// Operators choose by the event what they get, and read the reason, in which nothing counts as
// Markdown. For the words around it see helperMessages.
func TestHelperAlertMessages(t *testing.T) {
	field := func(name, value string) notifications.Field { return notifications.Field{Name: name, Value: value} }
	for name, c := range map[string]struct {
		status       ythelper.Status
		title, ended string
		fields       []notifications.Field
	}{
		"tokens": {
			ythelper.Status{Tokens: helperSays("no *answer*")}, "YouTube Tokens Failing", "YouTube Tokens Working Again",
			[]notifications.Field{field("Reason", `no \*answer\*`)},
		},
		"both for one reason": {
			ythelper.Status{Tokens: helperSays("no worker"), Signatures: helperSays("no worker")},
			"YouTube Helper Failing", "YouTube Helper Working Again", []notifications.Field{field("Reason", "no worker")},
		},
		"both, each for its own": {
			ythelper.Status{Tokens: helperSays("no *answer*"), Signatures: helperSays("")},
			"YouTube Helper Failing", "YouTube Helper Working Again",
			[]notifications.Field{field("Reason (tokens)", `no \*answer\*`), field("Reason (signatures)", "unknown")},
		},
	} {
		t.Run(name, func(t *testing.T) {
			rec := notificationtest.New()
			a := newHelperAlerts(rec, nil, &nopLogger{})
			a.onChange(c.status)
			a.onChange(ythelper.Status{})
			got := rec.Calls()
			for i := range got {
				got[i].Description = ""
			}
			want := []notificationtest.Call{
				{Title: c.title, Type: notifications.TypeError, Fields: c.fields, Opts: notifications.SendOptions{Event: "sidecar_down"}},
				{Title: c.ended, Type: notifications.TypeSuccess, Opts: notifications.SendOptions{Event: "sidecar_restored"}},
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("sent\n\t%+v\nwant\n\t%+v", got, want)
			}
		})
	}
}

// The watch reports every new reason and every check that has failed, and an operator wants
// to hear of a failure once.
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
		{ythelper.Status{Tokens: helperSays("another reason"), Signatures: signatures}, []string{"YouTube Signatures Failing"}, true, true},
		{ythelper.Status{Signatures: signatures}, []string{"YouTube Tokens Working Again"}, false, true},
		{ythelper.Status{Tokens: tokens, Signatures: signatures}, []string{"YouTube Tokens Failing"}, true, true},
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

// After stop the operator hears nothing, and the file keeps what they have heard: an
// alert that is open stays open for the next run, and one that nobody got is not there.
func TestNoHelperMessageAfterStop(t *testing.T) {
	path := filepath.Join(t.TempDir(), openAlertsFileName)
	first, _ := newTestHelperAlerts(t, path)
	first.onChange(ythelper.Status{Tokens: helperSays("no answer")})

	a, rec := newTestHelperAlerts(t, path)
	a.stop()
	a.succeeded(ythelper.Tokens)
	a.dropEarlier()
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

func (s *slowSender) Send(title, text string, kind notifications.NotificationType, fields []notifications.Field, o notifications.SendOptions) {
	if s.begun.Add(1) == 1 {
		close(s.asked)
		<-s.take
	}
	s.Recorder.Send(title, text, kind, fields, o)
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

// A token is made on another goroutine at the moment when the watch gives up. The
// last message has to be the one that is true.
func TestHelperMessagesComeInTheOrderOfWhatHappens(t *testing.T) {
	s := &slowSender{Recorder: notificationtest.New(), asked: make(chan struct{}), take: make(chan struct{})}
	path := filepath.Join(t.TempDir(), openAlertsFileName)
	a := newHelperAlerts(s, restart(t, path), &nopLogger{})
	a.tokens.open = true // from a run before this one
	made := inBackground(t, func() { a.succeeded(ythelper.Tokens) })
	select {
	case <-s.asked:
	case <-made:
		t.Fatal("nothing is sent")
	}
	failed := inBackground(t, func() { a.onChange(ythelper.Status{Tokens: helperSays("no answer")}) })
	select {
	case <-failed: // too early, or its message has to wait
	case <-time.After(50 * time.Millisecond):
	}
	close(s.take)
	<-made
	<-failed
	wantTitles(t, s.Recorder, "YouTube Tokens Working Again", "YouTube Tokens Failing")
	// Both have written the file at the same moment. All alerts share it, so without its lock
	// that can end the program, and the race detector sees it.
	wantOpen(t, path, true, false)
}

// panickySender panics at one of its messages, and loses it.
type panickySender struct {
	*notificationtest.Recorder
	panicsAt, sent int
}

func (s *panickySender) Send(title, text string, kind notifications.NotificationType, fields []notifications.Field, o notifications.SendOptions) {
	if s.sent++; s.sent == s.panicsAt {
		panic("no webhook today")
	}
	s.Recorder.Send(title, text, kind, fields, o)
}

// Whoever made a token must not lose it because of a webhook, so a panic ends in the
// alerter, which goes on. The operator hears of the failure all the same, or of the next one.
func TestAPanicInAHelperMessage(t *testing.T) {
	fail, well := ythelper.Status{Tokens: helperSays("no answer")}, ythelper.Status{}
	for name, c := range map[string]struct {
		panicsAt int
		changes  []ythelper.Status
		sent     []string
	}{
		"that tokens fail":     {1, []ythelper.Status{fail, fail}, []string{"YouTube Tokens Failing"}},
		"that they work again": {2, []ythelper.Status{fail, well, fail}, []string{"YouTube Tokens Failing", "YouTube Tokens Failing"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := &panickySender{Recorder: notificationtest.New(), panicsAt: c.panicsAt}
			a := newHelperAlerts(s, nil, &nopLogger{})
			for _, change := range c.changes {
				select {
				case <-inBackground(t, func() { a.onChange(change) }):
				case <-time.After(5 * time.Second):
					t.Fatal("onChange does not return")
				}
			}
			wantTitles(t, s.Recorder, c.sent...)
		})
	}
	t.Run("from whoever has made a token", func(t *testing.T) {
		a := newHelperAlerts(&panickySender{Recorder: notificationtest.New(), panicsAt: 1}, nil, &nopLogger{})
		a.tokens.open = true // from a run before this one
		a.succeeded(ythelper.Tokens)
	})
}
