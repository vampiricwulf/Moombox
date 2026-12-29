package bgutils

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
)

// logLine is one line that the provider logged.
type logLine struct {
	level, msg string
	args       []any
}

// attrs are the line's attributes by name.
func (l logLine) attrs() map[string]any {
	kv := map[string]any{}
	for i := 0; i+1 < len(l.args); i += 2 {
		kv[l.args[i].(string)] = l.args[i+1]
	}
	return kv
}

// recordingLogger keeps every line of every level.
type recordingLogger struct {
	mu    sync.Mutex
	lines []logLine
}

func (l *recordingLogger) add(level, msg string, args []any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, logLine{level, msg, args})
}
func (l *recordingLogger) Debug(msg string, args ...any) { l.add("debug", msg, args) }
func (l *recordingLogger) Info(msg string, args ...any)  { l.add("info", msg, args) }
func (l *recordingLogger) Warn(msg string, args ...any)  { l.add("warn", msg, args) }
func (l *recordingLogger) Error(msg string, args ...any) { l.add("error", msg, args) }

// matching are the lines that ok accepts.
func (l *recordingLogger) matching(ok func(logLine) bool) []logLine {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []logLine
	for _, line := range l.lines {
		if ok(line) {
			out = append(out, line)
		}
	}
	return out
}

// TestPotProviderLogsEachMintWithITBytes pins the "[POT] mint" line (owner
// ruling RV-18): a minted token is logged once with its integrity token's
// length, read under the binding it was minted under, and nothing else; the
// session-cache hit that answers the same binding next is no mint and logs no
// such line.
//
// Mutants (each run): logging on a cache hit fails the count; reading itBytes
// under no binding fails the value; dropping the line fails the count; another
// attribute fails the comparison.
func TestPotProviderLogsEachMintWithITBytes(t *testing.T) {
	const visitor = "CgtWaXNpdG9yRGF0YSiAgICAgICAgAEyCgoCVVMSBBoAIDQ%3D"
	for _, bypass := range []bool{false, true} {
		t.Run(fmt.Sprintf("bypassCache %v", bypass), func(t *testing.T) {
			logs := &recordingLogger{}
			r := rand.New(rand.NewPCG(3, 4))
			var tok string
			pp := NewPotProvider(&fakeMaker{mint: func(_ context.Context, binding string, _ bool) (string, error) {
				tok = base64.URLEncoding.EncodeToString(mintShaped(r, 67, binding))
				return tok, nil
			}}, logs)
			if _, err := pp.GeneratePoToken(context.Background(), visitor, bypass); err != nil {
				t.Fatalf("GeneratePoToken: %v", err)
			}
			if _, err := pp.GeneratePoToken(context.Background(), visitor, false); err != nil {
				t.Fatalf("GeneratePoToken from the cache: %v", err)
			}
			mints := logs.matching(func(l logLine) bool { return l.msg == "[POT] mint" })
			if len(mints) != 1 {
				t.Fatalf("[POT] mint lines = %v, want exactly one (the cache hit is no mint)", mints)
			}
			want := map[string]any{"itBytes": 67, "tokenLength": len(tok), "bypassCache": bypass}
			if got := mints[0].attrs(); !maps.Equal(got, want) || mints[0].level != "info" {
				t.Errorf("[POT] mint line = %s %v, want info %v", mints[0].level, got, want)
			}
		})
	}
}

// A mint that fails is logged once, with the reason, however many callers waited
// for it: ten recordings that start together must not fill the log ten times over.
//
// Mutants: the line dropped; every waiter logging it.
func TestAFailedMintIsLoggedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logs := &recordingLogger{}
		release := make(chan struct{})
		reason := errors.New("YouTube's homepage could not be read: HTTP 500")
		pp := NewPotProvider(&fakeMaker{mint: func(context.Context, string, bool) (string, error) {
			<-release
			return "", reason
		}}, logs)

		first := ask(context.Background(), t, pp, "VIDEOID", false)
		synctest.Wait()
		second := ask(context.Background(), t, pp, "VIDEOID", false)
		synctest.Wait()
		close(release)
		<-first
		<-second

		loud := logs.matching(func(l logLine) bool { return l.level != "debug" })
		if len(loud) != 1 || loud[0].level != "warn" {
			t.Fatalf("lines above Debug = %v, want one Warn", loud)
		}
		if err, _ := loud[0].attrs()["err"].(error); !errors.Is(err, reason) {
			t.Errorf("the Warn line = %v, want the maker's error", loud[0])
		}
	})
}

// No line of any level holds a token or a content binding. For a signed-out session
// the binding is the visitor data, and its first 20 characters are the whole visitor
// ID.
//
// Mutant: any Debug line with the binding, or its beginning, as an attribute.
func TestTheProviderLogsNoTokenAndNoBinding(t *testing.T) {
	const visitor = "CgtWaXNpdG9yRGF0YSiAgICAgICAgAEyCgoCVVMSBBoAIDQ%3D"
	const token = "a-token-that-no-line-may-hold"
	synctest.Test(t, func(t *testing.T) {
		logs := &recordingLogger{}
		release := make(chan struct{})
		fail := false
		pp := NewPotProvider(&fakeMaker{mint: func(context.Context, string, bool) (string, error) {
			<-release
			if fail {
				return "", errors.New("no token today")
			}
			return token, nil
		}}, logs)

		first := ask(context.Background(), t, pp, visitor, false)
		synctest.Wait()
		joined := ask(context.Background(), t, pp, visitor, false)
		synctest.Wait()
		close(release)
		<-first
		<-joined
		<-ask(context.Background(), t, pp, visitor, false) // from the cache
		fail = true
		<-ask(context.Background(), t, pp, visitor, true)
		pp.LinkRefused()
		pp.InvalidateIntegrityTokens()
		pp.InvalidateCaches()

		all := logs.matching(func(logLine) bool { return true })
		if len(all) < 4 {
			t.Fatalf("%d lines logged: %v; a mint, a wait, a cache hit and a failure make at least 4", len(all), all)
		}
		for _, l := range all {
			if s := fmt.Sprint(l); strings.Contains(s, token) || strings.Contains(s, visitor[:20]) {
				t.Errorf("a %s line holds the token or the binding: %s", l.level, s)
			}
		}
	})
}
