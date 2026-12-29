package main

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// member is a process of a family at one moment.
type member struct {
	id     int
	name   string
	memory int64
}

const samplesPerSecond = 20

// sample is what the program, its helpers and FFmpeg have at one moment, in bytes.
type sample struct {
	main, helper, ffmpeg int64
	helpers              int // how many there are
}

// newSample sorts the members of a family. The helper is Node or the script worker: every
// process that is not FFmpeg.
func newSample(program int, members []member) (s sample) {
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
	mu      sync.Mutex
	samples []sample // since the last take
	last    sample

	quit, done chan struct{}
	failed     error // to be read when done is closed
}

func watch(f *family, program int) *watcher {
	w := &watcher{quit: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(w.done)
		defer func() {
			if r := recover(); r != nil {
				w.failed = fmt.Errorf("panic: %v", r)
			}
		}()
		tick := time.NewTicker(time.Second / samplesPerSecond)
		defer tick.Stop()
		var failed error
		for missed := 0; missed < samplesPerSecond; { // some fail, because of a process that is just ending
			select {
			case <-w.quit:
				return
			case <-tick.C:
			}
			var members []member
			if members, failed = f.members(); failed != nil {
				missed++
				continue
			}
			missed = 0
			if s := newSample(program, members); s.main > 0 { // or the program is starting or ending itself
				w.mu.Lock()
				w.samples, w.last = append(w.samples, s), s
				w.mu.Unlock()
			}
		}
		w.failed = failed
	}()
	return w
}

// stop returns why there are no more samples, if there is a reason.
func (w *watcher) stop() error {
	close(w.quit)
	<-w.done
	return w.failed
}

// take returns the samples since the last call.
func (w *watcher) take() []sample {
	w.mu.Lock()
	defer w.mu.Unlock()
	samples := w.samples
	w.samples = nil
	return samples
}

// helped reports whether a helper is running.
func (w *watcher) helped() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.last.helpers > 0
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
