package bgutils

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vampiricwulf/Moombox/internal/jshost"
)

// inflightEntry holds the result of an inflight PO token generation.
type inflightEntry struct {
	done    chan struct{}
	session *SessionData
	err     error
	// gen is PotProvider.cacheGen when this mint began; its session is
	// cached only if nothing has moved that since.
	gen uint64
	// leaderGone records that the leader's own context had ended when its
	// mint returned. Only then is a context error the leader's leaving rather
	// than the mint's answer: a request of the maker's that ran out of its
	// time is a DeadlineExceeded too, and treating it as the leader's leaving
	// would run the doomed mint again for every waiter, each one held up by
	// the one before it.
	leaderGone bool
	// leaderHurried records that the leader did not have the time to wait for a
	// script worker (jshost.MayWait) when its mint returned. Only then can
	// jshost.ErrUnavailable be the leader's answer alone. One that still had the
	// time had it all along, and was refused as everybody else would be.
	leaderHurried bool
}

// isContextErr reports whether err is a context's cancellation or deadline.
func isContextErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// bypassInflightSuffix keys a bypassCache mint apart from an ordinary one
// for the same binding: a caller that must not get a token of the minter held
// so far cannot be handed the result of a mint that used it.
const bypassInflightSuffix = "\x00bypass"

// defaultMinterKey is what GetMinterCacheKeys calls the one minter there is. It
// is good for every content binding.
const defaultMinterKey = "default"

// canStartPoll is how often a caller with a deadline that waits for another's
// mint asks whether a script worker can still be started.
const canStartPoll = 250 * time.Millisecond

// PotProvider hands out PO tokens. A TokenMaker makes them; the provider keeps
// the finished ones, by content binding, and has equal requests share one mint.
type PotProvider struct {
	maker  TokenMaker
	logger interface {
		Debug(msg string, args ...any)
		Info(msg string, args ...any)
		Warn(msg string, args ...any)
		Error(msg string, args ...any)
	}

	// mu guards the fields up to the counters. It is never held while the maker
	// or the listener is called: a maker that takes its time must not hold up a
	// caller whose token is finished.
	mu            sync.Mutex
	sessionCache  map[string]*SessionData
	lastHandedOut time.Time // when a token was last handed out of sessionCache
	inflight      map[string]*inflightEntry
	// cacheGen counts the moments that outdate a mint under way: every
	// LinkRefused, InvalidateCaches and InvalidateIntegrityTokens, and the start
	// of every bypassCache mint. A mint that began before one of them is still
	// returned to the callers that joined it, but not cached over what came
	// after.
	//
	// The three tell the maker first and move this second. A mint that begins in
	// between is then merely not kept. The other way round it could still be made
	// with the old minter and be handed out for hours.
	cacheGen uint64
	onMint   func(err error)

	// Observability counters (atomic, monotonically increasing across the
	// process lifetime), see PotStats.
	sessionHits    atomic.Uint64
	generateErrors atomic.Uint64
	inflightWaits  atomic.Uint64
	mintsOK        atomic.Uint64
	mintsFailed    atomic.Uint64
}

// PotStats is a snapshot of PotProvider's counters. They only ever grow:
// operators sample them at /pot_stats and compute deltas externally.
type PotStats struct {
	// SessionHits counts requests that a finished token answered.
	SessionHits uint64 `json:"session_hits"`
	// GenerateErrors counts failed mints, once however many callers waited for
	// one, and callers that were turned away without a mint because their time
	// was too short to wait for a script worker (see awaitMint).
	GenerateErrors uint64 `json:"generate_errors"`
	// InflightWaits counts requests that waited for another caller's mint.
	InflightWaits uint64 `json:"inflight_waits"`
	// MintsOK and MintsFailed count what the maker answered.
	MintsOK     uint64 `json:"mints_ok"`
	MintsFailed uint64 `json:"mints_failed"`
}

// Stats returns a snapshot of the provider's observability counters.
func (pp *PotProvider) Stats() PotStats {
	return PotStats{
		SessionHits:    pp.sessionHits.Load(),
		GenerateErrors: pp.generateErrors.Load(),
		InflightWaits:  pp.inflightWaits.Load(),
		MintsOK:        pp.mintsOK.Load(),
		MintsFailed:    pp.mintsFailed.Load(),
	}
}

// NewPotProvider creates a PO token provider whose tokens come from maker.
func NewPotProvider(maker TokenMaker, logger interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}) *PotProvider {
	return &PotProvider{
		maker:        maker,
		logger:       logger,
		sessionCache: make(map[string]*SessionData),
		inflight:     make(map[string]*inflightEntry),
	}
}

// OnMint has fn called with the maker's answer after every mint: nil, or the
// error, a caller's own ended context included. fn runs on the goroutine of the
// caller that asked the maker, once the mint is over for everybody else who
// waited for it. There is one listener; a later call replaces it.
func (pp *PotProvider) OnMint(fn func(err error)) {
	pp.mu.Lock()
	pp.onMint = fn
	pp.mu.Unlock()
}

// GeneratePoToken returns a PO token for contentBinding: a finished one that is
// still good, the one that another caller is having made, or a new one. With
// bypassCache it is always one from a new BotGuard run. An empty contentBinding
// gets a made-up visitor's, which the returned session names.
func (pp *PotProvider) GeneratePoToken(ctx context.Context, contentBinding string, bypassCache bool) (*SessionData, error) {
	if contentBinding == "" {
		// Generate visitor-data-like value: base64("{timestamp}-{random}")
		raw := fmt.Sprintf("%d-%s", time.Now().UnixMilli(), randomAlphaNum(13))
		contentBinding = base64.StdEncoding.EncodeToString([]byte(raw))
	}

	pp.mu.Lock()
	pp.cleanupExpired()

	// Check session cache (unless bypassing)
	if session, ok := pp.sessionCache[contentBinding]; ok && !bypassCache {
		pp.lastHandedOut = time.Now()
		pp.mu.Unlock()
		pp.sessionHits.Add(1)
		pp.logger.Debug("[PotProvider] session cache hit", "bindingLength", len(contentBinding))
		return session, nil
	}

	// Check for inflight request (dedup) — all waiters read from the same
	// entry. A bypassCache caller joins only another bypass mint: an ordinary
	// one in flight may be minting with the minter held so far, whose token is
	// exactly what the bypass (the 403 credential refresh) exists to replace. An
	// ordinary caller prefers a bypass mint in flight, whose token is fresher.
	inflightKey := contentBinding
	if bypassCache {
		inflightKey += bypassInflightSuffix
	}
	joinable := []string{inflightKey}
	if !bypassCache {
		joinable = []string{contentBinding + bypassInflightSuffix, contentBinding}
	}
	for _, key := range joinable {
		if entry, ok := pp.inflight[key]; ok {
			pp.mu.Unlock()
			session, askAgain, err := pp.awaitMint(ctx, entry)
			if askAgain {
				return pp.GeneratePoToken(ctx, contentBinding, bypassCache)
			}
			return session, err
		}
	}

	// Mark as inflight
	if bypassCache {
		pp.cacheGen++ // anything minted before this is stale from now on
	}
	entry := &inflightEntry{done: make(chan struct{}), gen: pp.cacheGen}
	pp.inflight[inflightKey] = entry
	pp.mu.Unlock()

	pp.logger.Debug("[PotProvider] asking the token maker", "bindingLength", len(contentBinding), "bypassCache", bypassCache)
	token, err := pp.mint(ctx, contentBinding, bypassCache)
	if err != nil {
		pp.mintsFailed.Add(1)
		pp.generateErrors.Add(1)
	} else {
		pp.mintsOK.Add(1)
		entry.session = &SessionData{
			PoToken:        token,
			ContentBinding: contentBinding,
			ExpiresAt:      time.Now().Add(SessionCacheTTL),
		}
	}
	entry.err = err
	entry.leaderGone = ctx.Err() != nil
	entry.leaderHurried = !jshost.MayWait(ctx)

	// The waiters come first, then the log and the listener.
	pp.mu.Lock()
	if err == nil && entry.gen == pp.cacheGen {
		pp.sessionCache[contentBinding] = entry.session
	}
	delete(pp.inflight, inflightKey)
	onMint := pp.onMint
	pp.mu.Unlock()
	close(entry.done)

	if err != nil {
		pp.logger.Warn("[PotProvider] mint failed", "err", err)
	} else {
		pp.logMint(entry.session, bypassCache)
	}
	if onMint != nil {
		onMint(err)
	}
	return entry.session, err
}

// mint asks the maker for a token. A panic in the maker becomes the mint's error:
// one that escaped would leave the entry in flight, and everybody who asks for
// this binding from then on would wait for it for ever. The log gets the stack,
// because the error says what happened and not where.
func (pp *PotProvider) mint(ctx context.Context, contentBinding string, fresh bool) (token string, err error) {
	defer func() {
		if r := recover(); r != nil {
			pp.logger.Error("[PotProvider] the token maker panicked", "panic", r, "stack", string(debug.Stack()))
			token, err = "", fmt.Errorf("the token maker panicked: %v", r)
		}
	}()
	return pp.maker.Mint(ctx, contentBinding, fresh)
}

// awaitMint waits for the mint that another caller leads and returns its answer.
// askAgain says that the answer is that caller's alone, so that this one has to
// ask for itself.
//
// While no script worker can be started, a mint may wait for one: for a minute
// from the beginning of the outage, and after that only for a start that is under
// way, 30 s at most, because only a start shows whether the trouble is over. The
// host tells its own callers whether they have the time for that (owner ruling
// R-F1: do not wait when time is short). It never sees the deadlines of those who
// wait here, so they are held to the same rule here, and in the same way: what
// counts is the time left when a caller meets such an outage, and one that has
// the time then waits on. One that does not is turned away at once, because it
// has work to do after the mint: the 403 recovery still has to fetch the player
// response and resolve the URL, all within 10 to 45 s. The host tries to start a
// worker only when it is asked, and turning a caller away does not ask it; the
// mint that the caller leaves behind does.
func (pp *PotProvider) awaitMint(ctx context.Context, entry *inflightEntry) (session *SessionData, askAgain bool, err error) {
	hadTime := false // when this caller met the outage that is on
	// giveUp is why this caller does not wait on, or nil. That its own context has
	// ended comes first: then nothing that happens to others is the reason.
	giveUp := func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if pp.maker.CanStart() {
			hadTime = false // the next outage is another wait
			return nil
		}
		if hadTime = hadTime || jshost.MayWait(ctx); hadTime {
			return nil
		}
		pp.generateErrors.Add(1)
		return jshost.ErrUnavailable
	}
	if err := giveUp(); err != nil {
		return nil, false, err
	}
	pp.inflightWaits.Add(1)
	pp.logger.Debug("[PotProvider] waiting for inflight request")

	var lookAgain <-chan time.Time // never without a deadline: such a caller has the time
	if _, limited := ctx.Deadline(); limited {
		poll := time.NewTicker(canStartPoll)
		defer poll.Stop()
		lookAgain = poll.C
	}
	for {
		select {
		case <-entry.done:
			if ctx.Err() != nil {
				break // out of the select: giveUp has this caller's answer
			}
			// The leader's own context ending is not an answer for a caller
			// whose context is live: a cancelled monitor probe must not hand
			// "context canceled" to a job's mint for the same video, which would
			// go on without a token and 403. Nor is the ErrUnavailable of a
			// leader whose time was short for one that has the time to wait; one
			// that has not would be told the same. Any other failure, a time limit
			// inside the mint included, is the answer (see leaderGone and
			// leaderHurried).
			leaderLeft := entry.leaderGone && isContextErr(entry.err)
			turnedAway := entry.leaderHurried && errors.Is(entry.err, jshost.ErrUnavailable)
			return entry.session, leaderLeft || turnedAway && jshost.MayWait(ctx), entry.err
		case <-ctx.Done():
		case <-lookAgain:
		}
		if err := giveUp(); err != nil {
			return nil, false, err
		}
	}
}

// LinkRefused tells the maker that YouTube refused a link: what the last tokens
// were made from counts as used up. No finished token stays, for any binding: each
// can be refused for the same reason, and could wait here for hours before it goes
// into a link. The maker may make its tokens in another way by then, and that way
// would get the blame. New tokens cost little: the next one needs a new BotGuard
// run in any case, and those after it take milliseconds.
//
// The maker also hears when a finished token was last handed out, because it has
// only seen that one being made.
func (pp *PotProvider) LinkRefused() {
	pp.mu.Lock()
	lastHandedOut := pp.lastHandedOut
	pp.mu.Unlock()
	pp.maker.LinkRefused(lastHandedOut)
	pp.dropFinished()
}

// InvalidateCaches clears all cached data: the finished tokens, and what the
// maker holds to make new ones with.
func (pp *PotProvider) InvalidateCaches() {
	pp.maker.Drop()
	pp.dropFinished()
}

// dropFinished has no token from before be handed out again: neither a finished
// one nor, once its callers have it, one that is being made.
func (pp *PotProvider) dropFinished() {
	pp.mu.Lock()
	clear(pp.sessionCache)
	pp.cacheGen++
	pp.mu.Unlock()
}

// InvalidateIntegrityTokens has the next token made with a new integrity token
// (forces BotGuard re-run). The finished tokens stay.
func (pp *PotProvider) InvalidateIntegrityTokens() {
	pp.maker.Drop()
	pp.mu.Lock()
	pp.cacheGen++
	pp.mu.Unlock()
}

// GetMinterCacheKeys lists the minters held: one or none.
func (pp *PotProvider) GetMinterCacheKeys() []string {
	if pp.maker.HoldsMinter() {
		return []string{defaultMinterKey}
	}
	return []string{}
}

// GeneratePoTokenString generates a PO token and returns just the token string.
func (pp *PotProvider) GeneratePoTokenString(ctx context.Context, contentBinding string, bypassCache bool) (string, error) {
	session, err := pp.GeneratePoToken(ctx, contentBinding, bypassCache)
	if err != nil {
		return "", err
	}
	return session.PoToken, nil
}

// GeneratePoTokenSession generates a PO token and returns both token and content binding.
// This is used by the /get_pot route to return the full session data matching yt-dlp expectations.
func (pp *PotProvider) GeneratePoTokenSession(ctx context.Context, contentBinding string, bypassCache bool) (poToken string, actualBinding string, err error) {
	session, err := pp.GeneratePoToken(ctx, contentBinding, bypassCache)
	if err != nil {
		return "", "", err
	}
	return session.PoToken, session.ContentBinding, nil
}

// Cleanup lets go of everything that is held.
func (pp *PotProvider) Cleanup() {
	pp.InvalidateCaches()
}

// cleanupExpired drops the finished tokens that are no longer good. The caller
// holds pp.mu.
func (pp *PotProvider) cleanupExpired() {
	now := time.Now()
	for k, s := range pp.sessionCache {
		if !now.Before(s.ExpiresAt) {
			delete(pp.sessionCache, k)
		}
	}
}

const alphaNum = "abcdefghijklmnopqrstuvwxyz0123456789"

// randomAlphaNum generates n cryptographically-random alphanumeric characters.
// Uses a single rand.Read call and modular reduction rather than per-byte
// big.Int allocations. The modular bias against len(alphaNum)=36 out of 256 is
// negligible for the probe-identifier use case (~0.4% skew per byte).
func randomAlphaNum(n int) string {
	if n <= 0 {
		return ""
	}
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		// Fallback: fill with index 0 (extremely unlikely to fail on Windows)
		for i := range buf {
			buf[i] = alphaNum[0]
		}
		return string(buf)
	}
	for i, b := range buf {
		buf[i] = alphaNum[int(b)%len(alphaNum)]
	}
	return string(buf)
}

// logMint is the one line every minted PO token gets — a player (content-
// bound) token, a GVS token, a cache-bypassing refresh re-mint; a session-cache
// hit is no mint and gets none. itBytes is the integrity token's length
// (ITBytes), field data only (owner ruling RV-18): a longer-than-usual value was
// seen with refused tokens in research, and nothing acts on it. Lengths only:
// never the token or the binding.
func (pp *PotProvider) logMint(session *SessionData, bypassCache bool) {
	itBytes := any("unknown")
	if n, ok := ITBytes(session.PoToken, session.ContentBinding); ok {
		itBytes = n
	}
	pp.logger.Info("[POT] mint", "tokenLength", len(session.PoToken), "itBytes", itBytes,
		"bypassCache", bypassCache)
}
