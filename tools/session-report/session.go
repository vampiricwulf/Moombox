package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"
)

// lengths says how long the parts of a session take. The figures behind the targets come
// from sessions like this.
var lengths = sessionLengths{
	idle:   25 * time.Second,
	live:   40 * time.Second,
	pause:  20 * time.Second,
	video:  45 * time.Second,
	helper: 40 * time.Second,
	others: 5 * time.Second,
}

type sessionLengths struct {
	idle, live, pause, video time.Duration
	helper                   time.Duration // for the helper to end by itself; a script worker takes 30 s
	others                   time.Duration // for whatever the program has started to end after it
}

// errNeedless ends a part of the session that there is no reason for.
var errNeedless = errors.New("needless")

// session takes the program through a session. What goes wrong with one part of it is
// noted, and the session goes on as long as the program does.
func (r *report) session(ctx context.Context, s *stage, live, video string, say func(string)) error {
	m, err := start(ctx, s)
	if err != nil {
		return err
	}
	r.whole = true
	defer func() {
		if err := m.watcher.stop(); err != nil {
			r.whole = false
			r.wrong = append(r.wrong, "the memory could not be read: "+err.Error())
		}
		r.wrong = append(r.wrong, m.stop()...)
	}()

	var current job // the download of the phase
	rest := func(d time.Duration) func() error { return func() error { return m.wait(d) } }
	for i, p := range []struct {
		name string
		do   func() error
	}{
		{"start", m.ready},
		{"idle", rest(lengths.idle)},
		{"live recording", func() error {
			err := m.download(&current, live, lengths.live, "Downloading")
			// Whatever has become of it, it must not go on in the next phase.
			return cmp.Or(err, m.ask("POST", "/api/jobs/"+url.PathEscape(current.ID)+"/cancel", nil, nil))
		}},
		// The first token has to be from a cold start.
		{"until the helper ends", func() (err error) {
			if !m.watcher.helped() {
				return errNeedless
			}
			for end := time.Now().Add(lengths.helper); err == nil && m.watcher.helped() && time.Now().Before(end); {
				err = m.wait(50 * time.Millisecond)
			}
			return err
		}},
		{"idle after a recording", rest(lengths.pause)},
		{"three tokens", func() error {
			r.helped = m.watcher.helped()
			for i := range 3 {
				// Each is for a video that nobody asked for before: the program keeps the
				// tokens that it has made, also those for the recording.
				took, err := m.token(fmt.Sprintf("session-re%d", i))
				if err != nil {
					return err
				}
				r.tokens = append(r.tokens, took)
			}
			return nil
		}},
		{"after the tokens", rest(lengths.pause)},
		{"video", func() error { return m.download(&current, video, lengths.video, "Finished") }},
	} {
		say(p.name)
		current.Status = ""
		begin := time.Now()
		err := p.do()
		if err == errNeedless {
			continue
		}
		took := time.Since(begin)
		if samples := m.watcher.take(); len(samples) > 0 {
			r.phases = append(r.phases, phase{p.name, took, current.Status, summarize(samples)})
		}
		if err == nil {
			continue
		}
		r.whole = false
		// When the program has ended, its connections fail a little earlier.
		if ended := m.wait(time.Second); ended != nil {
			return ended
		}
		r.wrong = append(r.wrong, p.name+": "+err.Error())
		if i == 0 {
			break // nobody would answer
		}
	}
	return nil
}
