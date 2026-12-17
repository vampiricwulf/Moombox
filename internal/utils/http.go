// Package utils provides shared utility functions.
package utils

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/vampiricwulf/Moombox/internal/connectivity"
	"github.com/vampiricwulf/Moombox/internal/httpx"
)

// MaxFetchBodySize caps response bodies read by FetchBody. Public so other
// packages can validate against the same ceiling instead of guessing.
const MaxFetchBodySize = 50 << 20

// fetchBodyLimit is the cap FetchBody enforces: MaxFetchBodySize, a variable
// so the test of the cap need not push 50 MB through loopback (7 s under
// -race).
var fetchBodyLimit int64 = MaxFetchBodySize

// utilsHTTPClient backs FetchBody / FetchWithTimeout via the shared
// httpx transport. The 5-minute client-level timeout is a safety net;
// per-call timeouts come from FetchWithTimeout's ctx.WithTimeout.
// httpx's transport already carries the keep-alive tuning the audit
// recommended (MaxIdleConnsPerHost=8, IdleConnTimeout=90s, HTTP/2).
//
// DO NOT give this client an http.CookieJar. internal/youtube's liveness
// probes decide whether a fetched page may be read as evidence about the
// user's session by checking that the request which finally answered still
// carried the Cookie header they set — the stdlib strips it, permanently, once
// a redirect leaves the origin. A jar would re-add a Cookie header on that
// final hop from its own scope rules, so the check would pass on a request
// that never carried the caller's session and the probe would report healthy
// credentials as dead. Nothing in that package can observe this from here,
// which is why TestUtilsHTTPClientCarriesNoCookieJar pins it.
var utilsHTTPClient = httpx.Client(5 * time.Minute)

// ConnectivityReporter is a type alias to connectivity.Reporter so the HTTP
// helpers don't carry a separate-but-identical interface that drifts on
// future renames. Tagging via "utils/http" lets the passive tracker
// distinguish this subsystem from other fetch paths (see
// internal/connectivity/passive.go). Audit reports/small-packages.md.
type ConnectivityReporter = connectivity.Reporter

// connReporter is an atomic.Pointer so that SetConnectivityReporter can be
// called without racing with concurrent fetches. In practice main.go
// installs the reporter once at startup, but making the read lock-free
// removes any happens-before foot-gun for future callers or tests that
// might reinstall the reporter mid-run.
var connReporter atomic.Pointer[ConnectivityReporter]

// SetConnectivityReporter sets the global connectivity reporter for HTTP utilities.
// Safe to call concurrently with in-flight fetches.
func SetConnectivityReporter(r ConnectivityReporter) {
	if r == nil {
		connReporter.Store(nil)
		return
	}
	connReporter.Store(&r)
}

// reportConnResult is an internal helper that loads the reporter atomically
// and forwards the success/failure callback if one is installed.
func reportConnResult(failed bool) {
	rp := connReporter.Load()
	if rp == nil {
		return
	}
	if failed {
		(*rp).ReportFailure("utils/http")
	} else {
		(*rp).ReportSuccess("utils/http")
	}
}

// FetchWithTimeout performs an HTTP GET with a timeout.
// IMPORTANT: The caller receives a cancel function that MUST be called after
// the response body has been fully read. The timeout context is kept alive
// so the caller can read resp.Body without "context canceled" errors.
func FetchWithTimeout(parent context.Context, url string, timeout time.Duration, headers map[string]string) (*http.Response, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		cancel()
		return nil, nil, fmt.Errorf("failed to create request: %w", err)
	}

	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := utilsHTTPClient.Do(req)
	if err != nil {
		// A request the CALLER abandoned (shutdown, a superseded probe, a
		// cancelled job) says nothing about the network — recording it
		// drags the connectivity oracle toward "offline" on every clean
		// stop. The check is against the caller's context on purpose: the
		// derived one above carries this helper's own timeout, and a
		// request that genuinely ran out of time IS network evidence.
		//
		// A parent that carries its OWN deadline is deliberately treated
		// the same as a cancellation: a caller-imposed budget running out
		// is a caller abort, not transport evidence, and the oracle
		// converges from the engine sites and its own probes regardless.
		// The real callers that hand this helper a deadline parent are the
		// 403 refreshes' refreshCtx (worker/strategies.go,
		// worker/strategy_youtube_vod_wiring.go), via GetVideoInfo into
		// internal/youtube/page_fetch.go — the watch page and the clients'
		// config pages, whose retries also run under a window deadline of their own
		// — and monitor/feed.go's walkCtx/archiveCtx.
		if parent.Err() == nil {
			reportConnResult(true)
		}
		cancel()
		return nil, nil, err
	}
	reportConnResult(false)

	return resp, cancel, nil
}

// FetchBody performs an HTTP GET and returns the response body as bytes.
// Uses a single timeout context that spans both the HTTP request and body read.
// A body longer than MaxFetchBodySize is an ERROR, not a truncated success:
// silently handing back half a page let callers parse it as a whole one.
func FetchBody(ctx context.Context, url string, timeout time.Duration, headers map[string]string) ([]byte, error) {
	body, _, err := FetchBodyAndResponse(ctx, url, timeout, headers)
	return body, err
}

// FetchBodyAndResponse is FetchBody that also hands back the response the
// body was read from, for a caller that needs its headers or the request
// that was finally answered. The response's body is already read and closed.
// The response is nil when no reply arrived; on any other error it is the
// reply that failed.
func FetchBodyAndResponse(ctx context.Context, url string, timeout time.Duration, headers map[string]string) ([]byte, *http.Response, error) {
	resp, cancel, err := FetchWithTimeout(ctx, url, timeout, headers)
	if err != nil {
		return nil, nil, err
	}
	defer cancel()
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp, fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}

	// Read ONE byte past the ceiling so an over-long body is DETECTABLE.
	// io.LimitReader(resp.Body, MaxFetchBodySize) on its own truncates
	// silently with a nil error, and the callers (internal/youtube's
	// service.go and watch_page.go) would parse half a page as a complete
	// one — a watch page missing its tail parses as "no formats", which is
	// indistinguishable from a real extraction failure.
	body, err := io.ReadAll(io.LimitReader(resp.Body, fetchBodyLimit+1))
	if err != nil {
		return nil, resp, err
	}
	if int64(len(body)) > fetchBodyLimit {
		return nil, resp, fmt.Errorf("%s: response exceeds MaxFetchBodySize (%d bytes)", url, fetchBodyLimit)
	}
	return body, resp, nil
}
