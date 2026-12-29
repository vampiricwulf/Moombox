package cipher

import (
	"context"
	"fmt"
	"regexp"
	"sync"
)

// stsRegex anchors the match against an object-literal boundary (`,` or `{`
// before, `,` or `}` after) so a bare identifier inside a comment or string —
// or some unrelated `sts:` key in a CSS-shaped config — doesn't false-match.
// See audit cipher.md D3.
var stsRegex = regexp.MustCompile(`[,{]\s*(?:signatureTimestamp|sts)\s*:\s*(\d+)\s*[,}]`)

const stsCacheSize = 150

// stsInflight is an in-flight STS fetch; waiters read .sts / .err after .done
// closes.
type stsInflight struct {
	done chan struct{}
	sts  string
	err  error
}

// stsEntry is a timestamp with the SHA256 of the player body it was read from.
type stsEntry struct{ sts, body string }

// StsCache caches extracted signatureTimestamp values per player URL. A value
// is only used while the player cache had that player last with the body that
// the value is from. So it cannot outlive the body, whoever has replaced it and
// in whatever order that was noticed.
// Uses insertion-order tracking for FIFO eviction.
type StsCache struct {
	mu       sync.RWMutex
	cache    map[string]stsEntry
	order    []string // insertion order for FIFO eviction
	inflight map[string]*stsInflight
}

// NewStsCache creates a new STS cache.
func NewStsCache() *StsCache {
	return &StsCache{
		cache:    make(map[string]stsEntry),
		inflight: make(map[string]*stsInflight),
	}
}

// GetSts extracts the signatureTimestamp from a player JS file.
// Uses the provided player cache to fetch the JS. Concurrent callers for the
// same playerURL share a single underlying fetch+regex pass via the inflight
// map — otherwise a first-call-after-boot burst on the same channel could
// double-fetch the player and double-regex. The shared pass belongs to none
// of them: a caller whose context ends leaves with that context's error, and
// the others still get the pass's answer.
func (sc *StsCache) GetSts(ctx context.Context, playerCache *PlayerCache, playerURL string) (string, error) {
	key := CacheKey(playerURL)

	// Fast path: cache hit.
	sc.mu.RLock()
	sts, ok := sc.cached(playerCache, key)
	sc.mu.RUnlock()
	if ok {
		return sts, nil
	}

	// Inflight dedup: if another goroutine is already fetching this player,
	// wait for its result instead of duplicating the work.
	sc.mu.Lock()
	if sts, ok := sc.cached(playerCache, key); ok { // TOCTOU guard after upgrade to write lock
		sc.mu.Unlock()
		return sts, nil
	}
	entry, ok := sc.inflight[key]
	if !ok {
		entry = &stsInflight{done: make(chan struct{})}
		sc.inflight[key] = entry
		// The fetch runs on its own goroutine, detached from the context of
		// the caller that started it: the callers sharing it come from
		// independent extractions, and a first caller cancelled mid-fetch
		// used to hand its context.Canceled to every one of them, whose
		// player requests then went out with no signatureTimestamp.
		// PlayerCache.Fetch bounds the detached fetch (about 94s).
		go sc.runInflight(context.WithoutCancel(ctx), entry, key, playerCache, playerURL)
	}
	sc.mu.Unlock()

	// Every caller, the one that started the fetch included, leaves on its
	// own context.
	select {
	case <-entry.done:
		return entry.sts, entry.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// cached returns the player's timestamp if it is there and from the body that
// the player had last. Its caller holds mu.
func (sc *StsCache) cached(playerCache *PlayerCache, key string) (string, bool) {
	entry := sc.cache[key]
	return entry.sts, playerCache.isLastBody(key, entry.body)
}

// runInflight fetches and extracts one player's STS for every caller waiting
// on entry, stores a success in the cache, and closes entry.done. It stores
// nothing if InvalidateKey came in the meantime. ctx is never cancelled (GetSts
// detaches it).
func (sc *StsCache) runInflight(ctx context.Context, entry *stsInflight, key string, playerCache *PlayerCache, playerURL string) {
	var found stsEntry
	var err error
	defer func() {
		if r := recover(); r != nil {
			found, err = stsEntry{}, fmt.Errorf("fetch player for STS: panic: %v", r)
		}
		sc.mu.Lock()
		if sc.inflight[key] == entry {
			delete(sc.inflight, key)
			if err == nil {
				sc.store(key, found)
			}
		}
		sc.mu.Unlock()

		entry.sts = found.sts
		entry.err = err
		close(entry.done)
	}()
	// Outside the lock, so other cache hits aren't blocked.
	found, err = sc.fetchAndExtract(ctx, playerCache, playerURL)
}

// store puts a timestamp into the cache. Its caller holds mu.
func (sc *StsCache) store(key string, found stsEntry) {
	if _, exists := sc.cache[key]; !exists {
		if len(sc.cache) >= stsCacheSize {
			// Evict the oldest entry (first in insertion order).
			evictKey := sc.order[0]
			sc.order = sc.order[1:]
			delete(sc.cache, evictKey)
		}
		sc.order = append(sc.order, key)
	}
	sc.cache[key] = found
}

// fetchAndExtract runs the cache miss path: download (via PlayerCache) +
// regex-scan for the signature timestamp.
func (sc *StsCache) fetchAndExtract(ctx context.Context, playerCache *PlayerCache, playerURL string) (stsEntry, error) {
	fr, err := playerCache.FetchDetail(ctx, playerURL)
	if err != nil {
		return stsEntry{}, fmt.Errorf("fetch player for STS: %w", err)
	}
	m := stsRegex.FindStringSubmatch(fr.JS)
	if m == nil {
		return stsEntry{}, fmt.Errorf("signatureTimestamp not found in player script")
	}
	return stsEntry{sts: m[1], body: fr.SHA256}, nil
}

// InvalidateKey drops the cached STS for a single player, and sees to it that
// one which is being fetched is not cached either. Called from
// Solver.InvalidateSolver so that re-fetching the player script also gets
// a fresh signatureTimestamp — a stale STS paired with a freshly compiled
// solver can produce a 403/loop cycle (see audit cipher.md C2) — and when
// YouTube has said something new about the player (GojaResolver.dropTimestamp).
func (sc *StsCache) InvalidateKey(key string) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	delete(sc.inflight, key)
	if _, ok := sc.cache[key]; !ok {
		return
	}
	delete(sc.cache, key)
	for i, k := range sc.order {
		if k == key {
			sc.order = append(sc.order[:i], sc.order[i+1:]...)
			break
		}
	}
}
