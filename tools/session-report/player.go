package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// timePlayers measures how long a script worker takes to answer one n, from the start of
// its process. For a new player it has to prepare it first.
func (r *report) timePlayers(ctx context.Context, s *stage, file string) {
	js, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		r.noPlayer = "there is no player " + file
		return
	}
	var code, given []byte // the compiled player, and nil as long as it is new
	for _, times := range []*[]time.Duration{&r.fresh, &r.known} {
		for i := 0; i < 5 && err == nil; i++ {
			var took time.Duration
			took, code, err = s.coldStart(ctx, js, given)
			*times = append(*times, took)
		}
		given = code
	}
	if err != nil {
		r.fresh, r.known, r.noPlayer = nil, nil, err.Error()
		if err != errNoWorker && ctx.Err() == nil {
			r.wrong = append(r.wrong, "a player from a cold start: "+err.Error())
		}
	}
}

// errNoWorker is no fault: the program is from before the script worker.
var errNoWorker = errors.New("the program has no script worker")

var errNoHello = errors.New("the script worker says no hello")

// refused reports whether the program is from before the script worker. Such a one says
// first of all that it does not know the argument.
func (s *stage) refused() bool {
	const refusal = "flag provided but not defined: " + wire.Arg
	first := make([]byte, len(refusal))
	s.log.ReadAt(first, 0)
	return string(first) == refusal
}

// coldStart starts a script worker and has it answer one n. code is the compiled player.
// Without it the worker has to make it from js. It is returned.
func (s *stage) coldStart(ctx context.Context, js, code []byte) (took time.Duration, _ []byte, err error) {
	late := fmt.Errorf("the script worker has not answered within %v, and was ended", lengths.player)
	ctx, cancel := context.WithTimeoutCause(ctx, lengths.player, late)
	defer cancel()
	cmd := s.command(ctx, wire.Arg, wire.Protocol)
	in, err := cmd.StdinPipe()
	if err != nil {
		return 0, nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return 0, nil, err
	}
	begin := time.Now()
	if err := cmd.Start(); err != nil {
		return 0, nil, err
	}
	code, err = solve(in, bufio.NewReader(out), js, code)
	took = time.Since(begin)
	in.Close() // that ends the worker
	time.AfterFunc(5*time.Second, cancel)
	ended := cmd.Wait()
	switch {
	case context.Cause(ctx) == late:
		err = late
	case err == errNoHello && s.refused():
		err = errNoWorker
	case err == nil && ended != nil:
		err = fmt.Errorf("the script worker ended with: %w", ended)
	case ended != nil:
		err = fmt.Errorf("%w (%v)", err, ended)
	}
	return took, code, err
}

// solve speaks with a script worker until it has answered one n.
func solve(in io.Writer, out *bufio.Reader, js, code []byte) ([]byte, error) {
	hello, err := wire.Read(out)
	if err != nil || hello.Hello == nil {
		return nil, errNoHello
	}
	if theirs := hello.Hello.Protocol; theirs != wire.Protocol {
		return nil, fmt.Errorf("the script worker speaks protocol %.40q, this tool %q", theirs, wire.Protocol)
	}
	id := int64(0)
	ask := func(op wire.Op, body any, files ...[]byte) (wire.Message, error) {
		text, err := json.Marshal(body)
		if err != nil {
			return wire.Message{}, err
		}
		id++
		if err := wire.Write(in, wire.Message{ID: id, Op: op, Body: text, Files: files}); err != nil {
			return wire.Message{}, err
		}
		answer, err := wire.Read(out)
		if err == nil && answer.Err != nil {
			err = fmt.Errorf("the script worker refuses %s (%s)", op, answer.Err.Kind)
		}
		return answer, err
	}
	const player, n = "player", "ZdZIqFPQK-Ty8wId"
	if code == nil {
		answer, err := ask(wire.OpPrepare, wire.PrepareIn{By: wire.ByPort}, js)
		if err != nil {
			return nil, err
		}
		if len(answer.Files) != 1 {
			return nil, errors.New("the script worker gives no compiled player")
		}
		code = answer.Files[0]
	}
	if _, err := ask(wire.OpLoad, wire.LoadIn{Player: player}, code); err != nil {
		return nil, err
	}
	answer, err := ask(wire.OpSolve, wire.SolveIn{Player: player, Ns: []string{n}})
	if err != nil {
		return nil, err
	}
	var solved wire.SolveOut
	if err := json.Unmarshal(answer.Body, &solved); err != nil || solved.Ns[n] == "" {
		return nil, errors.New("the script worker gives no answer to an n")
	}
	return code, nil
}
