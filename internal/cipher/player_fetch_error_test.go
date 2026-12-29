package cipher

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
)

// fetches are the ways in which a player's script is fetched.
func fetches(s *GojaResolver) map[string]func(ctx context.Context) error {
	return map[string]func(ctx context.Context) error{
		"PlayerBody, main": func(ctx context.Context) error { _, err := s.PlayerBody(ctx, bodyID, VariantMain); return err },
		"PlayerBody, tv":   func(ctx context.Context) error { _, err := s.PlayerBody(ctx, bodyID, VariantTV); return err },
		"Recheck": func(ctx context.Context) error {
			_, err := s.Recheck(ctx, bodyID, VariantMain, bodyOf(mainURL, "var main = 1;", monday))
			return err
		},
		"GetSts":         func(ctx context.Context) error { _, err := s.GetSts(ctx, mainURL); return err },
		"FetchPlayerSTS": func(ctx context.Context) error { _, err := FetchPlayerSTS(ctx, mainURL); return err },
	}
}

// failing stands in for a connection that fails, at once or in the middle of a script.
type failing struct {
	err    error
	begins bool
}

func (f failing) RoundTrip(*http.Request) (*http.Response, error) {
	if !f.begins {
		return nil, f.err
	}
	resp := httpAnswer(http.StatusOK, "")
	resp.Body = io.NopCloser(io.MultiReader(strings.NewReader("var ha"), iotest.ErrReader(f.err)))
	return resp, nil
}

type status int

func (s status) RoundTrip(*http.Request) (*http.Response, error) { return httpAnswer(int(s), ""), nil }

// These errors get into the log, into the warnings of both interfaces and into webhooks. What
// net/http says has the address of the script in it, and those of YouTube's server and of this
// PC. But a job has to see in them whether the connection failed or YouTube answered: only the
// first is worth waiting for.
func TestAFailedFetchNamesNoAddress(t *testing.T) {
	broken := &net.OpError{Op: "read", Net: "tcp",
		Source: &net.TCPAddr{IP: net.IPv4(192, 168, 1, 5), Port: 50234},
		Addr:   &net.TCPAddr{IP: net.IPv4(142, 250, 74, 46), Port: 443},
		Err:    os.NewSyscallError("read", syscall.ECONNRESET)}
	noName := &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "www.youtube.com", Server: "192.168.1.1:53"}}
	harmful := regexp.MustCompile(`://|\.js|\d+\.\d+\.\d+\.\d+|:443|youtube`)

	for name, c := range map[string]struct {
		transport http.RoundTripper
		says      string
		failed    bool // the connection did
	}{
		"no connection":         {failing{broken, false}, syscall.ECONNRESET.Error(), true},
		"it breaks off":         {failing{broken, true}, syscall.ECONNRESET.Error(), true},
		"it ends too early":     {failing{io.ErrUnexpectedEOF, true}, "unexpected EOF", true},
		"the name is unknown":   {failing{noName, false}, "cannot be looked up", true},
		"YouTube is in trouble": {status(http.StatusServiceUnavailable), "status 503", false},
		"nothing is there":      {status(http.StatusNotFound), "status 404", false},
	} {
		t.Run(name, func(t *testing.T) {
			var log bytes.Buffer
			s, err := NewGojaResolver(t.TempDir(), slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})))
			if err != nil {
				t.Fatal(err)
			}
			yt := serveScripts(t, bodyOf(mainURL, "var player = {signatureTimestamp:20001};", monday))
			playerHTTPClient.Transport = c.transport
			synctest.Test(t, func(t *testing.T) { // it is tried three times, with pauses
				for way, fetch := range fetches(s) {
					err := fetch(t.Context())
					if !errors.Is(err, ErrPlayerJSFetch) || !strings.Contains(err.Error(), c.says) {
						t.Errorf("%s gives %v, want ErrPlayerJSFetch and %q in it", way, err, c.says)
						continue
					}
					if found := harmful.FindString(err.Error()); found != "" {
						t.Errorf("%s gives %v, with %q in it", way, err, found)
					}
					if _, failed := errors.AsType[net.Error](err); failed != c.failed {
						t.Errorf("%s gives %v, which is a net.Error: %t, want %t", way, err, failed, c.failed)
					}
				}
			})

			// With a copy on the disk nothing fails, and only the log says what has happened.
			playerHTTPClient.Transport = yt
			log.Reset()
			if _, err := s.PlayerBody(t.Context(), bodyID, VariantMain); err != nil {
				t.Fatal(err)
			}
			playerHTTPClient.Transport = c.transport
			if _, err := s.PlayerBody(t.Context(), bodyID, VariantMain); err != nil {
				t.Errorf("with a copy on the disk PlayerBody gives %v", err)
			}
			if !strings.Contains(log.String(), "serving cached") {
				t.Errorf("the log does not say that the copy was used:\n%s", log.String())
			}
			if found := harmful.FindString(log.String()); found != "" {
				t.Errorf("%q is in the log:\n%s", found, log.String())
			}
		})
	}

	t.Run("the address itself is none", func(t *testing.T) {
		const address = "https://www.youtube.com:80:80/s/player/abcdef12/player_ias.vflset/en_US/base.js"
		s := newRawPlayers(t)
		for way, fetch := range map[string]func() error{
			"GetSts":         func() error { _, err := s.GetSts(t.Context(), address); return err },
			"FetchPlayerSTS": func() error { _, err := FetchPlayerSTS(t.Context(), address); return err },
		} {
			if err := fetch(); err == nil || harmful.MatchString(err.Error()) {
				t.Errorf("%s gives %v, want an error without the address", way, err)
			} else if _, failed := errors.AsType[net.Error](err); failed {
				t.Errorf("%s gives %v, as if a connection had failed", way, err)
			}
		}
	})
}
