// Command session-report drives a built Moombox through one ordinary signed-out session
// and prints what it costs: the memory of the program and of its helper, and the times
// from a cold start. It compares them with the targets for a release.
//
//	go run ./tools/session-report -live <ID> -video <ID> [flags] <program>
//
// The program gets a folder of its own. It is left alone for a while, records the
// round-the-clock stream -live, makes three tokens and downloads -video. That sends a
// handful of requests to YouTube. Without -live and -video only the times of a player are
// measured, which needs no network.
//
// The output holds no token, no address of any media and nothing of the program's log.
// The exit code is 1 if a target is missed or something went wrong.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run is the whole tool. The report goes to out, everything else to errs.
func run(ctx context.Context, args []string, out, errs io.Writer) (exitCode int) {
	flags := flag.NewFlagSet("session-report", flag.ContinueOnError)
	flags.SetOutput(errs)
	live := flags.String("live", "", "the `ID` of a YouTube stream that is live now, best one that always is")
	video := flags.String("video", "", "the `ID` of a YouTube video")
	folder := flags.String("dir", "", "a new or empty `folder` for all that the program writes (default: a new one for temporary files)")
	keep := flags.Bool("keep", false, "do not delete that folder in the end; the log in it says more")
	player := flags.String("player", "internal/cipher/testdata/player_cb017549.js", "a `file` with a player as YouTube sends it")
	flags.Usage = func() {
		fmt.Fprintln(errs, "usage: session-report [-live <ID> -video <ID>] [flags] <program>")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return 0
	} else if err != nil {
		return 2
	}
	if flags.NArg() != 1 || (*live == "") != (*video == "") {
		flags.Usage()
		return 2
	}

	r := &report{}
	s, err := newStage(flags.Arg(0), *folder)
	if err != nil {
		fmt.Fprintln(errs, "session-report:", err)
		return 1
	}
	r.size = s.size
	say := func(what string) { fmt.Fprintln(errs, time.Now().Format(time.TimeOnly), what) }
	say("a player from a cold start")
	r.timePlayers(ctx, s, *player)
	if *live != "" && ctx.Err() == nil {
		if err := r.session(ctx, s, *live, *video, say); err != nil && ctx.Err() == nil {
			r.wrong = append(r.wrong, err.Error())
		}
	}
	r.log = filepath.Base(s.log.Name()) + ", which -keep keeps"
	if *keep {
		r.log = s.log.Name()
		s.log.Close()
		say("kept " + s.folder)
	} else if err := s.leave(); err != nil {
		r.wrong = append(r.wrong, "the folder is still there: "+err.Error())
	}
	if ctx.Err() != nil {
		say("interrupted")
		for _, wrong := range r.wrong {
			say(wrong)
		}
		return 1
	}
	if !r.print(out) {
		return 1
	}
	return 0
}
