package jsworker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"

	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/jsassets"
	"github.com/vampiricwulf/Moombox/internal/jsengine"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
)

// ejsMemory is how much ejs can hold while it prepares a player. 256 MB are enough for the
// players of today, which have 2.7 MB, but not for one twice as large.
const ejsMemory = 512 << 20

// maxPlayer is how large a player can be. Moombox reads no more of one either. The port
// can need more than a hundred times that, and no engine limits it: see maxGoMemory.
const maxPlayer = 10 << 20

// preparePlayer turns a player as YouTube sends it into code for players.load.
// Neither the port nor the compiler can be stopped, so the time is looked at
// between the two.
func preparePlayer(ctx context.Context, by wire.Preparer, js string) ([]byte, error) {
	const doing = "preparing the player"
	if len(js) > maxPlayer {
		return nil, wire.NewError(wire.KindScript, "the player is too large")
	}
	ctx, cancel := context.WithTimeout(ctx, wire.Limit(wire.OpPrepare, by))
	defer cancel()
	var prepared string
	var err error
	switch by {
	case wire.ByPort:
		prepared, err = cipher.PreparePlayer(js)
	case wire.ByEjs:
		prepared, err = prepareWithEjs(ctx, js)
	default:
		return nil, wire.NewError(wire.KindRequest, fmt.Sprint("no such way to prepare a player: ", by))
	}
	if err == nil && ctx.Err() != nil {
		err = jsengine.ErrStopped
	}
	if err != nil {
		return nil, failure(doing, err)
	}
	debug.FreeOSMemory() // or what the port leaves would add to what the compiler needs
	code, err := compilePlayer(prepared)
	if err != nil {
		return nil, failure(doing, err)
	}
	return code, nil
}

// prepareWithEjs has yt-dlp's own ejs prepare a player. That takes it many
// seconds, so its engine is one that no other has to wait for.
func prepareWithEjs(ctx context.Context, js string) (string, error) {
	e, err := newEngineWithoutDates(ejsMemory)
	if err != nil {
		return "", err
	}
	defer e.Close()
	if err := e.Define("player", func(string) string { return js }); err != nil {
		return "", err
	}
	if err := call(ctx, e, func() error { return e.RunCompiled(jsassets.Ejs()) }); err != nil {
		return "", err
	}
	return eval(ctx, e, "ejsPrepare(player())")
}

// compilePlayer compiles a prepared player, whoever prepared it. Its text is the
// body of a function, as in ejs, and leaves two solvers in _result, n and sig.
// Here they end up in the global variable __solvers.
//
// Moombox keeps the code on disk. When the text around the player changes,
// wire.PlayerFormat has to change too, or code from before would still be used.
func compilePlayer(prepared string) ([]byte, error) {
	// With an opening parenthesis instead of the ! the engine would read everything
	// up to the closing one twice.
	return jsengine.Compile("var __solvers={};!function(_result){"+prepared+"\n}(__solvers)", jsengine.StripAll)
}

// maxPlayers is how many players are loaded at most. A worker that always has
// something to do can live for days, and YouTube changes its player often.
const maxPlayers = 4

// players are the loaded ones. The zero value has none. One goroutine may use it
// at a time.
type players struct {
	loaded []*player // the one that was used longest ago comes first
}

// player is a loaded player in its engine.
type player struct {
	name   string
	engine *jsengine.Engine
}

// load makes a player ready to solve. It takes the place of one with the same
// name, also when it then fails to load.
func (p *players) load(name string, compiled []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), wire.Limit(wire.OpLoad, ""))
	defer cancel()
	return p.loadBefore(ctx, name, compiled)
}

// loadBefore is load with a deadline, which ctx has.
func (p *players) loadBefore(ctx context.Context, name string, compiled []byte) error {
	const doing = "loading the player"
	if old := p.take(name); old != nil {
		old.engine.Close()
	}
	if len(p.loaded) == maxPlayers {
		p.take(p.loaded[0].name).engine.Close()
	}
	e, err := newEngine(engineMemory)
	if err != nil {
		return failure(doing, err)
	}
	err = call(ctx, e, func() error { return e.RunCompiled(bytes.NewReader(compiled), len(compiled)) })
	if err != nil {
		e.Close()
		return failure(doing, err)
	}
	p.loaded = append(p.loaded, &player{name, e})
	return nil
}

// take removes a player from the loaded ones and returns it, or nil if it is not
// one of them.
func (p *players) take(name string) *player {
	i := slices.IndexFunc(p.loaded, func(l *player) bool { return l.name == name })
	if i < 0 {
		return nil
	}
	found := p.loaded[i]
	p.loaded = slices.Delete(p.loaded, i, i+1)
	return found
}

// solve answers all challenges or none. A player whose script had to be ended is
// no longer loaded afterwards. One that failed by itself still is, because its
// next answer can be right.
func (p *players) solve(ctx context.Context, in wire.SolveIn) (wire.SolveOut, error) {
	loaded := p.take(in.Player)
	if loaded == nil {
		return wire.SolveOut{}, wire.NewError(wire.KindNotLoaded, "the player is not loaded")
	}
	ctx, cancel := context.WithTimeout(ctx, wire.Limit(wire.OpSolve, ""))
	defer cancel()
	out, err := loaded.solve(ctx, in)
	if errors.Is(err, jsengine.ErrStopped) || errors.Is(err, jsengine.ErrMemory) {
		loaded.engine.Close()
	} else {
		p.loaded = append(p.loaded, loaded)
	}
	if err != nil {
		return wire.SolveOut{}, failure("solving", err)
	}
	return out, nil
}

func (l *player) solve(ctx context.Context, in wire.SolveIn) (wire.SolveOut, error) {
	out := wire.SolveOut{Sigs: map[string]string{}, Ns: map[string]string{}}
	room := wire.MaxLine // all answers go into one line, so more than that is for nothing
	ask := func(solver, challenge string) (string, error) {
		answer, err := l.answer(ctx, solver, challenge)
		if room -= len(answer); room < 0 {
			err = errTooLarge
		}
		return answer, err
	}
	for _, sig := range in.Sigs {
		answer, err := ask("sig", sig)
		// The solver puts it into an address, has the player work on that, and reads
		// it back. So a player that does nothing gives back what it got.
		if err == nil && answer == sig {
			err = errors.New("the player left the signature as it was")
		}
		if err != nil {
			return out, err
		}
		out.Sigs[sig] = answer
	}
	for _, n := range in.Ns {
		answer, err := ask("n", n)
		// The function for n catches its own exceptions. It returns a text then
		// that ends in the challenge.
		if err == nil && strings.HasSuffix(answer, n) {
			err = errors.New("the player's function for n failed")
		}
		if err != nil {
			return out, err
		}
		out.Ns[n] = answer
	}
	return out, nil
}

// answer has one solver answer one challenge. What it returns is looked at in the
// script, because the engine would turn everything into text. A real answer has one or
// two hundred characters at most. One with millions is not only wrong: a few of them,
// or one as JSON, take a gigabyte outside the engine, where its limit does not count.
func (l *player) answer(ctx context.Context, solver, challenge string) (string, error) {
	return eval(ctx, l.engine, fmt.Sprintf(`(function (answer) {
		if (typeof answer !== "string" || answer === "" || answer.length > 10000) throw "the player's function for %[1]s gave no answer";
		return answer;
	})(__solvers.%[1]s(%[2]s))`, solver, quote(challenge)))
}
