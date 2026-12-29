package jsworker

import (
	"context"
	"fmt"
	"io"
	"runtime/metrics"
	"time"
)

// maxGoMemory is how much memory Go may have from the system. Each engine has a limit,
// but what else works on scripts here is Go, the port of ejs above all, and a few
// kilobytes made for it can take gigabytes. Real scripts were seen to take 78 MB at most:
// BotGuard on two pages, a player prepared by the port and one by ejs, and four loaded
// ones that solve, all at once.
const maxGoMemory = 512 << 20

// maxMemory is how much memory the whole worker may have. The limit of an engine does
// not see the frames of its calls, which come straight from the system: with 65,000
// variables a function takes 1 MB for each call, and there can be 5,000 within one
// another.
//
// Real scripts all at once (a page that runs BotGuard, a player prepared by the port and
// one by ejs, and four loaded ones that solve) were seen to take 360 MB of RAM, and 441 MB
// as Windows counts here. The players had 2.7 MB. With ones twice as large it was 637 and
// 722 MB, so a worker that does nothing wrong meets this limit when players have grown to
// about three times that size.
const maxMemory = 1 << 30

// memoryLimit is how much of some memory the worker may have.
type memoryLimit struct {
	of    string // which memory, for the reason
	most  uint64
	taken func() uint64
}

// memoryLimits returns the limits of a worker that starts now. What the process seems to
// have already is never too much: on Linux its peak begins with that of the process that
// started it, so once Moombox itself has had more than maxMemory, every worker would end
// at once. That peak only moves when the worker takes more than Moombox ever did.
func memoryLimits(goMemory, processMemory func() uint64) []memoryLimit {
	return []memoryLimit{
		{"for Go", maxGoMemory, goMemory},
		{"in all", max(maxMemory, processMemory()), processMemory},
	}
}

// watchMemory ends the worker when it finds more taken than one of the limits allows. It
// looks every 100 ms. For Moombox that is a death like any other: it asks once more, and
// then in another way. It takes a line on stderr that begins as Go's own does for the
// reason.
func watchMemory(ctx context.Context, stderr io.Writer, limits []memoryLimit, end func(exitCode int)) {
	look := time.NewTicker(100 * time.Millisecond)
	defer look.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-look.C:
		}
		for _, l := range limits {
			now := l.taken()
			if now <= l.most {
				continue
			}
			const exitCode = 2 // as Go's when there is no memory left
			// When stderr is full, the line waits until somebody reads. The end does not.
			late := time.AfterFunc(100*time.Millisecond, func() {
				defer func() {
					if r := recover(); r != nil {
						panicked("ending the worker", r)
					}
				}()
				end(exitCode)
			})
			defer late.Stop()
			fmt.Fprintf(stderr, "fatal error: the script worker took %d MB of memory %s, and %d MB is its limit\n", now>>20, l.of, l.most>>20)
			end(exitCode)
			return
		}
	}
}

// goMemory returns how much memory Go has from the system: what is mapped, less what it
// has given back. The engines' is not in it. To ask stops nothing.
func goMemory() uint64 {
	samples := []metrics.Sample{
		{Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/released:bytes"},
	}
	metrics.Read(samples)
	return samples[0].Value.Uint64() - samples[1].Value.Uint64()
}
