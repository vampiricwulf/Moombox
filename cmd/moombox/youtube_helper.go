package main

import (
	"context"
	"time"

	"github.com/vampiricwulf/Moombox/internal/cipher"
	"github.com/vampiricwulf/Moombox/internal/httpx"
	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
	"github.com/vampiricwulf/Moombox/internal/potoken"
)

// helperIdle is how long a script worker stays when it has nothing to do. The next one is
// there within a second.
const helperIdle = 30 * time.Second

// youtubeHelper is what runs YouTube's scripts for the program. Operators know it as the
// YouTube helper.
type youtubeHelper struct {
	host    *jshost.Host          // starts a script worker when something has to run, and lets it go
	maker   youtubeTokenMaker     // makes PO tokens in it: a *potoken.Maker
	players *cipher.Players       // YouTube's players as it sends them, and what is read from them
	store   *cipher.CompiledStore // the same players, as the worker loads them
	solver  *cipher.WorkerSolver  // has them answer signatures and n
}

// newYouTubeHelper puts the parts together. It does no work: the first request starts the
// first worker. dir is the folder for the players, "" if the user has none
// (cipher.CompiledDir). It only fails if there is no place for them in the system's
// temporary folder either.
func newYouTubeHelper(dir string, log interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}) (*youtubeHelper, error) {
	players, err := cipher.NewPlayers(dir, log)
	if err != nil {
		return nil, err
	}
	host := jshost.New(jshost.Options{
		Exe:    jshost.SelfPath,
		Args:   []string{wire.Arg, wire.Protocol},
		Idle:   helperIdle,
		Logger: log,
	})
	store := cipher.NewCompiledStore(dir, log)
	solver := cipher.NewWorkerSolver(host, players, store, log)
	players.OnLinkRefused(solver.LinkRefused)
	players.OnScriptChanged(solver.ScriptChanged)
	return &youtubeHelper{
		host:    host,
		maker:   potoken.New(host, httpx.Client(0), log), // it has time limits of its own
		players: players,
		store:   store,
		solver:  solver,
	}, nil
}

// sweep deletes the players that nobody has used for a while, at once and then every day
// until ctx ends.
func (h *youtubeHelper) sweep(ctx context.Context) {
	daily := time.NewTicker(24 * time.Hour)
	defer daily.Stop()
	for {
		h.players.Sweep()
		h.store.Sweep(time.Now())
		select {
		case <-ctx.Done():
			return
		case <-daily.C:
		}
	}
}
