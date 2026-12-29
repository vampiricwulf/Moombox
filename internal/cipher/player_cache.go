package cipher

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vampiricwulf/Moombox/internal/httpx"
	"github.com/vampiricwulf/Moombox/internal/utils"
	"golang.org/x/sync/singleflight"
)

const (
	// playerCacheTTL is the offline backstop. With conditional-GET revalidation
	// (see Fetch) the in-flight rotation case is handled regardless of TTL;
	// TTL only matters when revalidation can't reach YouTube. 24h is a
	// safe-enough offline window — rotations have been observed at ~36h.
	// 14d (the previous value) was offline-meaningless because the player
	// has rotated long before then.
	playerCacheTTL    = 24 * time.Hour
	playerCacheSubdir = "player_cache"
)

// playerHTTPClient fetches player.js. Backed by the shared httpx.Client
// transport for keep-alive amortisation across cipher / youtube / etc.
var playerHTTPClient = httpx.Client(30 * time.Second)

// playerFetchUserAgent and playerJSMaxBytes are what every GET of a player
// file carries and how much of its body is read, for the main body
// (fetchInternal) and the tv one (fetchTVPlayerJS) alike.
const (
	playerFetchUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36"
	playerJSMaxBytes     = 10 << 20 // 10MB
)

// playerFetchAttempts is how many times a COLD player GET — one with no cached
// copy to serve instead — is made before Fetch fails with ErrPlayerJSFetch
// (owner decision PR-R3: "retry a cold player GET 3 times"). The failure is
// systemic to the worker (systemicResolveFailure): every format needing the
// player JS is dropped for the run's setup and a live capture leaves its path,
// to which it can come back once in a run. The first fetch of a newly rotated
// player, met by several streams going live at once, is exactly when a CDN blip
// costs the most, and a single GET used to decide it. Beyond yt-dlp, whose
// player fetch is one _download_webpage with no retry of its own (_load_player,
// yt_dlp/extractor/youtube/_video.py:2197-2206 at b77c9304e): one command, one
// video, and its operator runs it again; an archiver's capture runs once, on
// whatever path the failure sent it to.
const playerFetchAttempts = 3

// playerFetchRetryDelay is the pause between cold player GETs: a variable so
// a test can read it; production never writes it.
var playerFetchRetryDelay = 2 * time.Second

// fallbackLoggedURLs tracks URLs we've already warned about for the
// extract-fallback case. Bounded by the set of unique URLs Moombox
// sees in a single process (handful per session), so the map size
// is fine without explicit eviction.
var fallbackLoggedURLs sync.Map // map[string]struct{}

// PlayerCache manages disk-cached YouTube player JS files.
type PlayerCache struct {
	mu       sync.RWMutex
	cacheDir string
	// fetchSF coalesces concurrent Fetch calls for the same player so 5
	// parallel stream-setups don't all issue their own conditional GET.
	// Keyed on CacheKey(playerURL) so locale-variant URLs collapse — same
	// rationale as the in-memory solverData LRU.
	fetchSF singleflight.Group
	// specMu serialises the read-modify-write of a player's sig spec file
	// (PutSigSpec): two lengths learned at once must not each write a file
	// holding only their own. Separate from mu, which atomicWrite takes.
	specMu sync.Mutex
	// lastBody holds the SHA256 of the body that each player had here last, sent
	// by YouTube or handed out from the disk, by CacheKey. What this Moombox has
	// in memory of a player was made from one body and is only good while that is
	// the last one. The files alone do not tell: another Moombox can replace them,
	// it can be impossible to replace them, and Recheck can get a new body while a
	// Fetch still waits to hear that the old one is current. There is one entry
	// per player, and YouTube uses a handful.
	lastMu   sync.Mutex
	lastBody map[string]string
	// onChange, when set, is told of every body that takes the place of the
	// player's last one, before anybody gets to see it: whoever keeps something that
	// was made from the old one drops it there. It is also told of the first body
	// after a start, because a file that is kept elsewhere can be from an older
	// one. A body that comes again, as after Remove, is no change.
	onChange func(now PlayerBody)
	logger   interface {
		Debug(msg string, args ...any)
		Info(msg string, args ...any)
		Warn(msg string, args ...any)
		Error(msg string, args ...any)
	}
}

// playerMeta captures the conditional-revalidation headers from YouTube's
// last 200 OK response for a player JS. Persisted alongside the cached
// raw JS as <key>.meta.json so subsequent Fetches can replay
// If-Modified-Since / If-None-Match using YouTube's own timestamps
// rather than our local file mtime (which is later than YouTube's
// Last-Modified and would cause some CDN edges to return 304
// indefinitely under strict comparison).
type playerMeta struct {
	LastModified  string `json:"lastModified,omitempty"`
	ETag          string `json:"etag,omitempty"`
	ContentLength int64  `json:"contentLength,omitempty"`
	// SHA256 is PlayerBody.SHA256 of the body: the cached file counts only while
	// it matches (cachedBody). Older versions wrote none.
	SHA256 string `json:"sha256,omitempty"`
}

// NewPlayerCache creates a player cache below cacheDir, which is meant to be the
// user's own (CompiledDir): the script worker runs what is in it. If that is "" or
// cannot be used, the cache is below the system's temporary folder, because without
// one Moombox would not start.
func NewPlayerCache(cacheDir string, logger interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}) (*PlayerCache, error) {
	pc := &PlayerCache{lastBody: make(map[string]string), logger: logger}
	if cacheDir != "" {
		pc.cacheDir = filepath.Join(cacheDir, playerCacheSubdir)
		err := pc.makeFolder()
		if err == nil {
			return pc, nil
		}
		logger.Warn("cipher: YouTube's player scripts cannot be kept in the user's cache folder; they go into the temporary one", "err", err)
	}
	pc.cacheDir = filepath.Join(os.TempDir(), "yt-cipher", playerCacheSubdir)
	if err := pc.makeFolder(); err != nil {
		return nil, fmt.Errorf("create cache dir: %w", err)
	}
	return pc, nil
}

// makeFolder creates the cache's folder, and the one above it, if they are not there.
// Both are for their owner alone. The one above holds the compiled players, and
// CompiledStore leaves a folder that is there as it is.
func (pc *PlayerCache) makeFolder() error {
	if err := utils.MkdirOwnerOnly(filepath.Dir(pc.cacheDir)); err != nil {
		return err
	}
	return utils.MkdirOwnerOnly(pc.cacheDir)
}

// extractPlayerIDFromURL extracts the player ID from a player URL without
// any fallback — returns "" when the URL doesn't match the expected shape.
// Shared by CacheKey and PlayerIDFromURL to avoid a circular dependency
// (PlayerIDFromURL formerly fell back to CacheKey; CacheKey now needs
// extraction to derive a playerID-stable key).
//
// e.g. "https://www.youtube.com/s/player/abcdef12/player_ias.vflset/en_US/base.js" -> "abcdef12"
//
// The id is family-qualified: a URL on one of the `tcl` variants gives
// "abcdef12-tcl" (tclIDSuffix), so every key derived from it — CacheKey, the
// solver and STS caches, the sidecar's player key — keeps the two families of
// one player apart.
func extractPlayerIDFromURL(playerURL string) string {
	parts := strings.Split(playerURL, "/")
	for i, p := range parts {
		if p == "player" && i+1 < len(parts) {
			if IsTCLPlayerURL(playerURL) {
				return parts[i+1] + tclIDSuffix
			}
			return parts[i+1]
		}
	}
	return ""
}

// CacheKey returns a short hex digest for use as a solver/disk cache key.
// The key is derived from the playerID segment of the URL (the 8-ish char
// segment after /s/player/ in the canonical URL shape) so two URLs that
// differ only in their locale segment (e.g. en_US vs en_GB vs de) hash to
// the same key.
//
// This prevents the in-memory solver cache from holding two ~44 MB compiled
// goja Runtimes for the same player when the routed and legacy code paths
// reach GetSolvers via URLs with different locale segments (the routed path
// constructs synthetic en_US URLs via playerURLForID; the legacy path uses
// the watch-page playerURL which can carry any locale).
//
// Full 64-char SHA-256 was overkill for this domain (a few thousand entries
// at most) and hit Windows MAX_PATH limits faster when combined with a long
// cacheDir. 16 hex chars = 64 bits of hash space; collision probability
// across thousands of entries is ~1 in 2^50 — negligible for cache keys.
//
// Falls back to hashing the full URL for malformed inputs where the playerID
// can't be extracted (preserves a stable key even on unusual URL shapes).
//
// Existing disk-cached files from prior versions become unreachable and are
// harmlessly eviction-swept by the background 24h tick.
func CacheKey(playerURL string) string {
	id := extractPlayerIDFromURL(playerURL)
	if id == "" {
		// Malformed URL — fall back to hashing the full URL so callers
		// still get a stable, deterministic key.
		h := sha256.Sum256([]byte(playerURL))
		return fmt.Sprintf("%x", h[:8])
	}
	h := sha256.Sum256([]byte(id))
	return fmt.Sprintf("%x", h[:8]) // 8 bytes = 16 hex chars
}

// PlayerIDFromURL extracts the player ID from a player URL.
// e.g. "https://www.youtube.com/s/player/abcdef12/player_ias.vflset/en_US/base.js" -> "abcdef12"
//
// Falls back to the URL hash (via CacheKey) on malformed inputs — safe here
// because CacheKey's fallback path uses URL-hash directly (no extraction),
// so there is no recursion. Logs once per URL when the fallback fires so
// operators see the regression early; without this signal a bogus
// playerID-as-hash routes to the sidecar's unfetchable URL builder
// (playerURLForID) and fails the retry-with-JS path silently.
func PlayerIDFromURL(playerURL string) string {
	if id := extractPlayerIDFromURL(playerURL); id != "" {
		return id
	}

	// Fallback: URL doesn't match the canonical /s/player/<id>/... shape.
	// Warn once per URL so operators see the regression early.
	if _, loaded := fallbackLoggedURLs.LoadOrStore(playerURL, struct{}{}); !loaded {
		slog.Warn("PlayerIDFromURL: URL doesn't match canonical /s/player/<id>/ shape, falling back to URL hash; cipher routing through sidecar will fail for this player",
			"playerURL", playerURL)
	}
	return CacheKey(playerURL)
}

// FilePath returns the cache file path for a player URL.
func (pc *PlayerCache) FilePath(playerURL string) string {
	key := CacheKey(playerURL)
	return filepath.Join(pc.cacheDir, key+".js")
}

// FilePathPreprocessed returns the disk path for the prepared form of a
// player (preprocessPlayer's output). Audit reports/cipher.md Q4 — second
// tier disk cache that skips the parse and match on solver-LRU eviction.
// Same key + TTL as the raw cache so both age out together.
//
// The name carries the ejs commit the port mirrors (ejsPortVersion) and the
// port's own revision (ejsPortRevision), so a port of another ejs, or a fixed
// port of the same one, never runs a copy this one prepared. The regex
// extractor before the port (owner ruling RV-12) wrote <key>.preprocessed.js
// (legacyPreprocessedPath): never written now, and never read, so an older
// binary run again over this cache directory finds its own format there.
func (pc *PlayerCache) FilePathPreprocessed(playerURL string) string {
	key := CacheKey(playerURL)
	return filepath.Join(pc.cacheDir, key+preparedCopyInfix+ejsPortVersion[:7]+"-r"+strconv.Itoa(ejsPortRevision)+".js")
}

// preparedCopyInfix is what every prepared copy's name holds after the key,
// whichever port wrote it.
const preparedCopyInfix = ".prepared-ejs-"

// preparedCopies lists every prepared copy of playerURL on disk: this
// port's, those an earlier or later port wrote (another ejsPortVersion or
// ejsPortRevision), and the regex extractor's (legacyPreprocessedPath). A
// changed body and Remove drop them all, so no binary run again over this
// directory compiles a copy of a body that has since changed. This port's
// copy and the regex extractor's are named outright; the others are found by
// listing the directory (not a glob, which would read a '[' in the cache
// path as a pattern), so a listing that fails still drops those two.
func (pc *PlayerCache) preparedCopies(playerURL string) []string {
	own := pc.FilePathPreprocessed(playerURL)
	paths := []string{own, pc.legacyPreprocessedPath(playerURL)}
	prefix := CacheKey(playerURL) + preparedCopyInfix
	entries, _ := os.ReadDir(pc.cacheDir)
	for _, e := range entries {
		name := e.Name()
		if e.Type().IsRegular() && strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".js") {
			if p := filepath.Join(pc.cacheDir, name); p != own {
				paths = append(paths, p)
			}
		}
	}
	return paths
}

// legacyPreprocessedPath is where the regex extractor kept its prepared
// copy. It is removed with the player's other files (Remove, and a Fetch
// that brings a changed body), so an older binary run again over this
// directory cannot compile a copy of a body that has since changed; the
// periodic Evict ages it out otherwise.
func (pc *PlayerCache) legacyPreprocessedPath(playerURL string) string {
	return filepath.Join(pc.cacheDir, CacheKey(playerURL)+".preprocessed.js")
}

// FilePathMeta returns the path of the meta.json sidecar that records
// YouTube's Last-Modified / ETag / Content-Length for the cached raw
// player JS, and its digest. See playerMeta and Fetch for the
// conditional-revalidation flow.
func (pc *PlayerCache) FilePathMeta(playerURL string) string {
	key := CacheKey(playerURL)
	return filepath.Join(pc.cacheDir, key+".meta.json")
}

// FilePathSigSpec returns the path of the player's signature specs: the
// permutation the sig function applies, one per signature length, learned
// from the sidecar (compositeSolver.learnSigSpecs) so a signature can still be
// answered while the sidecar is down. Same key and TTL as the raw cache, and
// removed with it (Remove, and a Fetch that brings a changed body).
func (pc *PlayerCache) FilePathSigSpec(playerURL string) string {
	key := CacheKey(playerURL)
	return filepath.Join(pc.cacheDir, key+".sigspec.json")
}

// readSigSpecs returns the player's stored specs by signature length, or nil
// when there are none, the file has outlived the TTL, or it does not parse.
func (pc *PlayerCache) readSigSpecs(playerURL string) map[int][]int {
	path := pc.FilePathSigSpec(playerURL)
	info, err := os.Stat(path)
	if err != nil || time.Since(info.ModTime()) > playerCacheTTL {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var specs map[int][]int
	if json.Unmarshal(data, &specs) != nil {
		return nil
	}
	return specs
}

// GetSigSpec returns the stored spec for signatures of the given length.
func (pc *PlayerCache) GetSigSpec(playerURL string, length int) ([]int, bool) {
	pc.specMu.Lock()
	defer pc.specMu.Unlock()
	spec, ok := pc.readSigSpecs(playerURL)[length]
	return spec, ok && len(spec) > 0
}

// PutSigSpec stores spec for signatures of the given length beside the
// player's other entries, keeping the lengths already there.
func (pc *PlayerCache) PutSigSpec(playerURL string, length int, spec []int) error {
	pc.specMu.Lock()
	defer pc.specMu.Unlock()
	specs := pc.readSigSpecs(playerURL)
	if specs == nil {
		specs = make(map[int][]int, 1)
	}
	specs[length] = spec
	data, err := json.Marshal(specs)
	if err != nil {
		return err
	}
	return pc.atomicWrite(pc.FilePathSigSpec(playerURL), string(data))
}

// readMeta returns the persisted meta for a player URL. Returns the
// zero value (empty fields) when no meta is present or it's unreadable;
// callers should treat that as "no header from YouTube last time".
func (pc *PlayerCache) readMeta(playerURL string) playerMeta {
	var m playerMeta
	data, err := os.ReadFile(pc.FilePathMeta(playerURL))
	if err != nil {
		return m
	}
	_ = json.Unmarshal(data, &m)
	return m
}

// writeMeta persists meta for a player URL via atomic write. Errors are
// non-fatal — meta loss only turns the next conditional GET into a full one.
func (pc *PlayerCache) writeMeta(playerURL string, m playerMeta) {
	data, err := json.Marshal(m)
	if err != nil {
		return
	}
	if err := pc.atomicWrite(pc.FilePathMeta(playerURL), string(data)); err != nil && pc.logger != nil {
		pc.logger.Debug("cipher: meta write failed", "err", err)
	}
}

// Put caches player JS for the given URL. Uses atomic write (tmp + rename).
func (pc *PlayerCache) Put(playerURL string, js string) error {
	return pc.atomicWrite(pc.FilePath(playerURL), js)
}

// GetPreprocessed returns the cached preprocessed (sig/n-binding-injected)
// player code, or "" if not cached / expired. Audit reports/cipher.md Q4.
func (pc *PlayerCache) GetPreprocessed(playerURL string) (string, error) {
	pc.mu.RLock()
	defer pc.mu.RUnlock()

	path := pc.FilePathPreprocessed(playerURL)
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	if time.Since(info.ModTime()) > playerCacheTTL {
		os.Remove(path)
		return "", nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// PutPreprocessed atomically writes the preprocessed player code.
// Audit reports/cipher.md Q4.
func (pc *PlayerCache) PutPreprocessed(playerURL string, code string) error {
	return pc.atomicWrite(pc.FilePathPreprocessed(playerURL), code)
}

// atomicWrite writes data to path through utils.WriteFileAtomic, which gives
// the cache what its own copy lacked: a unique temp name (so two writers can
// never interleave into one temp), an fsync before the rename, and the
// Windows AV/indexer rename retry. pc.mu still serialises writers within this
// process; the unique name is what makes a second process safe too.
func (pc *PlayerCache) atomicWrite(path string, data string) error {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	if err := pc.makeFolder(); err != nil { // somebody can have deleted it
		return err
	}
	return utils.WriteFileAtomic(path, []byte(data), 0o644)
}

// FetchResult reports the outcome of a Fetch: the (raw) player to use, and in
// Changed whether it differs from the prior cached copy. Changed is false on
// 304, on network-failure-with-cache, and on 200 responses with the cached
// body (a Last-Modified flap). It is true for a cold fetch, which has nothing
// to compare with.
type FetchResult struct {
	PlayerBody
	Changed bool
}

// Fetch returns the player JS for the given URL, performing conditional-GET
// revalidation against YouTube whenever a disk cache exists. The disk cache
// is always validated before serving; the offline TTL (playerCacheTTL) acts
// only as a backstop when revalidation can't reach YouTube.
//
// Concurrent Fetch calls for the same player coalesce via a singleflight
// keyed on CacheKey(playerURL) — five concurrent stream-setups for the
// same player issue one round-trip total.
//
// On a 200 response with the cached body, byte for byte, the content is
// unchanged regardless of Last-Modified — YouTube CDN edges are occasionally
// split-cached and lie about Last-Modified.
//
// The returned Changed=true also implies that what was made from the old
// body has gone (keepBody) — the cache layer owns its own invalidation so
// callers don't have to know.
//
// The URL fetched is always the main variant of the player asked for
// (CanonicalPlayerURL), whatever variant the caller named. The disk entry is
// keyed by player id alone, so it can only hold one variant's body, and the
// sidecar (playerURLForID) asks through here for the main one only (its tv
// retry goes around this cache, fetchTVPlayerJS): a caller fetching
// another variant under the same key overwrote the sidecar's file with a
// body of another length, read as a rotation, and a 304 against the other
// variant's validators served the sidecar that variant's code (audit G50).
// The extraction already hands every caller the main variant; this is the
// layer that makes the one-body-per-key rule hold for any caller.
func (pc *PlayerCache) Fetch(ctx context.Context, playerURL string) (string, bool, error) {
	fr, err := pc.FetchDetail(ctx, playerURL)
	return fr.JS, fr.Changed, err
}

// FetchDetail is Fetch returning the whole FetchResult.
func (pc *PlayerCache) FetchDetail(ctx context.Context, playerURL string) (FetchResult, error) {
	playerURL = CanonicalPlayerURL(playerURL)
	key := CacheKey(playerURL)
	// DoChan, not Do: the leader runs detached from every caller (below), so
	// with Do a caller whose job was cancelled, or a worker shutting down,
	// stayed blocked until the leader's attempts were done — up to three
	// 30s round-trips and the pauses between them while the player CDN is
	// down. Each caller now leaves on its own context; the leader finishes
	// in the background and its answer still fills the cache for the next.
	ch := pc.fetchSF.DoChan(key, func() (res any, err error) {
		// DoChan runs this on singleflight's own goroutine, where a panic is
		// re-raised beyond any recover: turn it into this fetch's error.
		defer func() {
			if r := recover(); r != nil {
				res, err = FetchResult{}, fmt.Errorf("%w: panic: %v", ErrPlayerJSFetch, r)
			}
		}()
		// Detach from the leader's context: coalesced waiters arrive from
		// independent jobs, and a leader cancelled mid-fetch would poison
		// every waiter with context.Canceled even though their own contexts
		// are live. playerHTTPClient's own 30s timeout bounds each
		// round-trip; the attempts bound the whole to about 94s.
		dctx := context.WithoutCancel(ctx)
		for attempt := 1; ; attempt++ {
			fr, err := pc.fetchInternal(dctx, playerURL)
			if err == nil || !retryablePlayerFetch(err) || attempt >= playerFetchAttempts {
				return fr, err
			}
			// Only a cold fetch fails this way: one with a cached copy
			// serves it instead (fetchInternal).
			if pc.logger != nil {
				pc.logger.Debug("cipher: player JS fetch failed with nothing cached; trying again",
					"attempt", attempt, "of", playerFetchAttempts, "err", err)
			}
			t := time.NewTimer(playerFetchRetryDelay)
			<-t.C
		}
	})
	var res any
	var err error
	select {
	case r := <-ch:
		res, err = r.Val, r.Err
	case <-ctx.Done():
		return FetchResult{}, ctx.Err()
	}
	if err != nil {
		return FetchResult{}, err
	}
	return res.(FetchResult), nil
}

// fetchInternal performs one (uncoalesced) round-trip. Always called via
// fetchSF.Do.
func (pc *PlayerCache) fetchInternal(ctx context.Context, playerURL string) (FetchResult, error) {
	// Inspect the disk cache. We treat "exists and within TTL" as the
	// candidate for conditional GET; "expired" forces a full GET (any
	// revalidation would replay headers from a doomed entry anyway).
	before := pc.lastBodyOf(playerURL)
	cached, meta, cachedExists := pc.cachedBody(playerURL)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, playerURL, nil)
	if err != nil {
		return FetchResult{}, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("User-Agent", playerFetchUserAgent)

	if cachedExists {
		// Without YouTube's date, because the record is missing or cannot be
		// read, the player is asked for in full and compared. The file's own date
		// is no substitute: every answer renews it, so it can be later than that
		// of a newer script, and YouTube would confirm the outdated file.
		if meta.LastModified != "" {
			req.Header.Set("If-Modified-Since", meta.LastModified)
		}
		if meta.ETag != "" {
			req.Header.Set("If-None-Match", meta.ETag)
		}
	}

	resp, err := playerHTTPClient.Do(req)
	if err != nil {
		// Network error during revalidation: prefer cached over a hard
		// failure so a momentary CDN blip doesn't take stream-setup down.
		// No-cache case is fatal as before.
		if cachedExists {
			if pc.logger != nil {
				pc.logger.Debug("cipher: revalidation network failure, serving cached", "err", err)
			}
			return pc.handOut(cached, before), nil
		}
		return FetchResult{}, playerFetchFailed(err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNotModified:
		if !cachedExists {
			// Shouldn't happen — we only sent conditional headers when
			// cachedExists. Treat as a hard fetch failure so the caller
			// re-attempts without the conditional.
			return FetchResult{}, fmt.Errorf("%w: server returned 304 with no cache", ErrPlayerJSFetch)
		}
		// Refresh mtimes on raw + preprocessed + meta so the 24h TTL
		// backstop doesn't age out the trio independently. Without this,
		// a long-idle player gets its raw .js refreshed by every 304 but
		// its preprocessed/meta sidecars expire on their own, forcing the
		// next compile to re-run preprocessing AND download the player
		// again. Errors here are non-fatal.
		pc.touchCacheGroup(playerURL)
		return pc.handOut(cached, before), nil

	case http.StatusOK:
		got, err := readPlayerBody(playerURL, resp)
		if err != nil {
			// A body that broke off mid-read — a reset, or the client's 30s
			// timeout, which covers the body of a player of about 3 MB — is
			// the same blip as a failed connection above: serve the cached
			// copy, or fail as ErrPlayerJSFetch so a cold fetch is tried
			// again (retryablePlayerFetch) and the worker reads it as
			// systemic, not as a fault of the one format it had chosen.
			if cachedExists {
				if pc.logger != nil {
					pc.logger.Debug("cipher: revalidation body broke off, serving cached", "err", err)
				}
				return pc.handOut(cached, before), nil
			}
			return FetchResult{}, err
		}
		return pc.keepBody(got, resp.Header.Get("ETag"), cached.SHA256), nil

	default:
		if cachedExists {
			// Unusual status with cached fallback — same logic as network
			// error: don't crater stream-setup over a transient CDN issue.
			if pc.logger != nil {
				pc.logger.Debug("cipher: revalidation got unexpected status, serving cached",
					"status", resp.StatusCode)
			}
			return pc.handOut(cached, before), nil
		}
		return FetchResult{}, fmt.Errorf("%w: %w", ErrPlayerJSFetch, playerFetchStatus(resp.StatusCode))
	}
}

// keepBody puts a body that YouTube has just sent into the cache, for a Fetch
// and for Players.Recheck. old is the digest of the body that the caller
// had until now, "" for none.
//
// When it is another one, what was made from the old one goes: the prepared
// copies, which would otherwise short-circuit the next compile to stale
// bindings, the sig specs, and through onChange what is in memory. The cache can
// have had a third body, too, because Recheck asks about one from the day before.
//
// They go first, and the record is written last. With it YouTube is asked
// whether the body is still the current one, and what is beside the body then
// passes for current too. So it must not name the new body while something from
// the old one is there, also when the program ends in between. If something
// cannot be deleted, the cache keeps the old body, and the next fetch tries again.
func (pc *PlayerCache) keepBody(got PlayerBody, etag, old string) FetchResult {
	had := pc.readMeta(got.URL).SHA256
	same := got.SHA256 == old && (had == "" || had == old)
	var err error
	if !same {
		err = pc.removeMade(got.URL)
	}
	if err == nil {
		err = pc.Put(got.URL, got.JS)
	}
	if err == nil {
		pc.writeMeta(got.URL, playerMeta{
			LastModified:  got.LastModified,
			ETag:          etag,
			ContentLength: int64(len(got.JS)),
			SHA256:        got.SHA256,
		})
	} else if pc.logger != nil {
		pc.logger.Warn("cipher: failed to cache player JS to disk", "err", err)
	}
	if same {
		pc.touchCacheGroup(got.URL)
	}
	// What YouTube has sent takes the place of whatever was the last one until now.
	for !pc.swapLastBody(pc.lastBodyOf(got.URL), got) {
	}
	return FetchResult{PlayerBody: got, Changed: !same}
}

// handOut is the result of a Fetch that ends with the cached body. before is
// what lastBodyOf gave before that was read from the disk. If it is another one
// by now, somebody has got a newer body from YouTube in the meantime, and that
// stays the player's last one.
func (pc *PlayerCache) handOut(cached PlayerBody, before string) FetchResult {
	pc.swapLastBody(before, cached)
	return FetchResult{PlayerBody: cached}
}

// removeMade deletes the files that were made from a player's body.
func (pc *PlayerCache) removeMade(playerURL string) error {
	var errs []error
	for _, path := range pc.preparedCopies(playerURL) {
		errs = append(errs, utils.RemoveFile(path))
	}
	return errors.Join(append(errs, pc.removeSigSpecs(playerURL))...)
}

// removeSigSpecs deletes the player's sig specs.
func (pc *PlayerCache) removeSigSpecs(playerURL string) error {
	pc.specMu.Lock()
	defer pc.specMu.Unlock()
	return utils.RemoveFile(pc.FilePathSigSpec(playerURL))
}

// lastBodyOf returns the digest of the player's last body (lastBody), "" for
// none.
func (pc *PlayerCache) lastBodyOf(playerURL string) string {
	pc.lastMu.Lock()
	defer pc.lastMu.Unlock()
	return pc.lastBody[CacheKey(playerURL)]
}

// swapLastBody makes body the player's last one if that is still before, and
// reports whether it was. onChange hears of it if it is another one, and by then
// the body is on the disk, unless that is not possible.
func (pc *PlayerCache) swapLastBody(before string, body PlayerBody) bool {
	key := CacheKey(body.URL)
	pc.lastMu.Lock()
	still := pc.lastBody[key] == before
	if still {
		pc.lastBody[key] = body.SHA256
	}
	pc.lastMu.Unlock()
	if still && body.SHA256 != before {
		// A fetch that is under way can have read an older file, or be the one that
		// ends here. Whoever asks from now on, as somebody who hears of the body may
		// do at once, must not wait for it.
		pc.fetchSF.Forget(key)
		if pc.onChange != nil {
			pc.onChange(body)
		}
	}
	return still
}

// isLastBody reports whether the player under key had the body with this digest
// here last.
func (pc *PlayerCache) isLastBody(key, sum string) bool {
	pc.lastMu.Lock()
	defer pc.lastMu.Unlock()
	return sum != "" && pc.lastBody[key] == sum
}

// playerFetchFailed is the error for a player GET that failed on the way. The
// cause is only in its text (%v): the client's own limit of 30s ends a request
// with an error that is a context.DeadlineExceeded, and that means the end of
// the caller's time to whoever asks for it with errors.Is.
func playerFetchFailed(err error) error {
	return fmt.Errorf("%w: %v", ErrPlayerJSFetch, err)
}

// playerFetchStatus is the HTTP status of a cold player GET the CDN answered
// with something other than the player, wrapped in ErrPlayerJSFetch.
type playerFetchStatus int

func (s playerFetchStatus) Error() string { return fmt.Sprintf("status %d", int(s)) }

// retryablePlayerFetch reports whether a failed cold player GET is worth
// another attempt (playerFetchAttempts): a transport failure, or an answer
// that says the CDN is struggling — a 5xx, or a 429. A definite answer about
// the player itself — a 404 for a player YouTube has pulled, a 403 — says
// the same on every attempt, and retrying it only held stream setup, and a
// live capture's switch back, for the pauses between.
func retryablePlayerFetch(err error) bool {
	if !errors.Is(err, ErrPlayerJSFetch) {
		return false
	}
	var status playerFetchStatus
	if errors.As(err, &status) {
		return status >= 500 || status == http.StatusTooManyRequests
	}
	return true
}

// touchCacheGroup refreshes the mtime on the raw, preprocessed, and meta
// sidecar files for a player URL. Called when conditional revalidation
// returns 304 (or 200 with the same body) so the trio ages
// out together rather than the preprocessed/meta sidecars expiring on
// their own and forcing the next compile to re-run preprocessing or
// download the player again.
func (pc *PlayerCache) touchCacheGroup(playerURL string) {
	now := time.Now()
	for _, path := range []string{
		pc.FilePath(playerURL),
		pc.FilePathPreprocessed(playerURL),
		pc.FilePathMeta(playerURL),
		pc.FilePathSigSpec(playerURL),
	} {
		// Errors are non-fatal — a missing preprocessed/meta is normal on
		// migration or first-fetch flows.
		_ = os.Chtimes(path, now, now)
	}
}

// cachedBody returns the cached player with its record, and whether there is one
// that can be used.
//
// A file that is empty, or does not match its record by digest or by length, is
// damaged and counts as missing. Asked with that record's Last-Modified, YouTube
// would say that nothing has changed, and the damage would stay. A file whose
// record has no digest, or that has no record, is from an older version. It gets
// one, so that damage shows from then on. The length is for these: when v2.10.4
// could not write a new body, it left the old one with the date and the length of
// the new. So is the check for an empty one: v2.10.4 kept those too.
func (pc *PlayerCache) cachedBody(playerURL string) (body PlayerBody, meta playerMeta, exists bool) {
	js, exists := pc.readCacheForRevalidation(playerURL)
	if !exists {
		return PlayerBody{}, playerMeta{}, false
	}
	meta = pc.readMeta(playerURL)
	sum := sha256Hex(js)
	if len(js) == 0 || (meta.SHA256 != "" && meta.SHA256 != sum) || (meta.ContentLength != 0 && meta.ContentLength != int64(len(js))) {
		if pc.logger != nil {
			pc.logger.Debug("cipher: the cached player JS is damaged; fetching it again", "playerID", PlayerIDFromURL(playerURL))
		}
		return PlayerBody{}, playerMeta{}, false
	}
	if meta.SHA256 == "" {
		meta.SHA256 = sum
		pc.writeMeta(playerURL, meta)
	}
	return PlayerBody{JS: string(js), URL: playerURL, LastModified: meta.LastModified, SHA256: sum}, meta, true
}

// readCacheForRevalidation returns the cached JS and an exists flag. It does NOT
// delete TTL-expired entries: eviction happens only when YouTube responds with
// new content (or the periodic Evict tick fires).
//
// The TTL goes by the file ModTime, which can drift in a couple of known cases:
//   - Windows AV or backup tools that touch the file reset ModTime, extending
//     the effective TTL. This is harmless — fresh-enough is still fresh.
//   - Manual file replacement with an older ModTime may expire a valid cache
//     prematurely. Also harmless — we just re-download.
func (pc *PlayerCache) readCacheForRevalidation(playerURL string) (js []byte, exists bool) {
	pc.mu.RLock()
	defer pc.mu.RUnlock()

	path := pc.FilePath(playerURL)
	info, err := os.Stat(path)
	if err != nil {
		return nil, false
	}
	if time.Since(info.ModTime()) > playerCacheTTL {
		// Beyond the offline backstop. Treat as missing — caller falls
		// through to a full GET.
		return nil, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	return data, true
}

// Evict removes expired entries from the cache. Sweeps raw, preprocessed,
// and meta files together — they share TTL semantics, and an orphaned meta
// would mislead the next conditional GET (replay headers for content that
// was deleted).
func (pc *PlayerCache) Evict() error {
	entries, err := os.ReadDir(pc.cacheDir)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if time.Since(info.ModTime()) > playerCacheTTL {
			os.Remove(filepath.Join(pc.cacheDir, entry.Name()))
		}
	}
	return nil
}

// Remove deletes the cached player JS, preprocessed sidecar, meta and sig
// specs for a specific URL. Errors are logged but not returned — removal is
// best-effort (file may be held by another reader on Windows).
func (pc *PlayerCache) Remove(playerURL string) {
	pc.specMu.Lock()
	defer pc.specMu.Unlock()
	pc.mu.Lock()
	defer pc.mu.Unlock()

	for _, path := range append([]string{
		pc.FilePath(playerURL),
		pc.FilePathMeta(playerURL),
		pc.FilePathSigSpec(playerURL),
	}, pc.preparedCopies(playerURL)...) {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			if pc.logger != nil {
				pc.logger.Debug("cipher: failed to remove cached player", "path", path, "err", err)
			}
		}
	}
}
