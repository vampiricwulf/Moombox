package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// member is a process of a family at one moment.
type member struct {
	id        int
	name      string
	memory    int64 // that it has for itself
	committed int64 // that it has asked for, on Windows
}

var errEnded = errors.New("the process has ended")

const samplesPerSecond = 20

// sample is what the program, its helpers and FFmpeg have at one moment, in bytes.
type sample struct {
	main, helper, ffmpeg int64
	helpers              int // how many there are

	at      time.Time
	program int      // the one that is Moombox
	members []member // whom all this is from
}

// newSample sorts the members of a family. The helper is Node or the script worker: every
// process that is not FFmpeg.
func newSample(program int, members []member) sample {
	s := sample{program: program, members: members}
	for _, m := range members {
		switch name := strings.ToLower(m.name); {
		case m.id == program:
			s.main = m.memory
		case strings.HasPrefix(name, "ffmpeg"), strings.HasPrefix(name, "ffprobe"):
			s.ffmpeg += m.memory
		default:
			s.helper += m.memory
			s.helpers++
		}
	}
	return s
}

// watcher takes samples of a family.
type watcher struct {
	program int
	members func() ([]member, error)

	mu      sync.Mutex // also for members, which is not for two at a time
	samples []sample   // since the last take
	blind   error      // why there are no more

	quit, done chan struct{}
}

func watch(program int, members func() ([]member, error)) *watcher {
	w := &watcher{program: program, members: members, quit: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(w.done)
		defer func() {
			if r := recover(); r != nil {
				w.mu.Lock()
				defer w.mu.Unlock()
				w.blind = fmt.Errorf("panic: %v", r)
			}
		}()
		tick := time.NewTicker(time.Second / samplesPerSecond)
		defer tick.Stop()
		for {
			if err := w.keep(); err != nil {
				return
			}
			select {
			case <-w.quit:
				return
			case <-tick.C:
			}
		}
	}()
	return w
}

func (w *watcher) stop() {
	close(w.quit)
	<-w.done
}

// look returns a sample of this moment. That can fail because of a process that is just
// ending, so it tries for a second. Who sees nothing for so long misses too much: then all
// looks after that fail, too. The caller holds the lock.
func (w *watcher) look() (sample, error) {
	if w.blind != nil {
		return sample{}, w.blind
	}
	for tries := 1; ; tries++ {
		at := time.Now()
		members, err := w.members()
		s := newSample(w.program, members)
		s.at = at
		switch {
		case err != nil:
		case !slices.ContainsFunc(members, func(m member) bool { return m.id == w.program }):
			err = errEnded
		case s.main == 0:
			err = errors.New("the program is said to have none")
		default:
			return s, nil
		}
		if err == errEnded || tries == samplesPerSecond {
			w.blind = fmt.Errorf("the memory cannot be read: %w", err)
			return sample{}, w.blind
		}
		time.Sleep(time.Second / samplesPerSecond)
	}
}

// keep takes a sample of this moment.
func (w *watcher) keep() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	s, err := w.look()
	if err == nil {
		w.samples = append(w.samples, s)
	}
	return err
}

// take returns the samples since the last call, with one of this moment. With an error
// some are missing.
func (w *watcher) take() ([]sample, error) {
	err := w.keep()
	w.mu.Lock()
	defer w.mu.Unlock()
	samples := w.samples
	w.samples = nil
	return samples, err
}

// helped reports whether a helper is running. With an error nobody knows. This look is
// not kept: how many samples there are says how well the time was covered.
func (w *watcher) helped() (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s, err := w.look()
	return s.helpers > 0, err
}

// figures says what the samples of a phase come to. both is the program and its helper
// at the same moment.
type figures struct{ main, helper, both, ffmpeg spread }

type spread struct{ median, highest int64 }

func summarize(samples []sample) figures {
	of := func(value func(sample) int64) spread {
		var values []int64
		for _, s := range samples {
			values = append(values, value(s))
		}
		return spread{median(values), slices.Max(values)}
	}
	return figures{
		main:   of(func(s sample) int64 { return s.main }),
		helper: of(func(s sample) int64 { return s.helper }),
		both:   of(func(s sample) int64 { return s.main + s.helper }),
		ffmpeg: of(func(s sample) int64 { return s.ffmpeg }),
	}
}

func median[T int64 | time.Duration](values []T) T {
	sorted := slices.Sorted(slices.Values(values))
	middle := len(sorted) / 2
	if len(sorted)%2 == 0 {
		return (sorted[middle-1] + sorted[middle]) / 2
	}
	return sorted[middle]
}
