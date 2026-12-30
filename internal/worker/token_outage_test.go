package worker

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"

	"github.com/vampiricwulf/Moombox/internal/bgutils"
	"github.com/vampiricwulf/Moombox/internal/httpx/httpxtest"
	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
	"github.com/vampiricwulf/Moombox/internal/potoken"
)

// A download whose setup can get no token waits an outage out, as one does that can get no
// player (waitOutSetupOutage). A token takes several requests, and which one meets the outage
// depends on what the maker holds already: without YouTube's homepage it is that one, and with
// it, for two hours, it is the exchange for an integrity token, for which there are two routes.
// An answer that is a refusal is no outage.
func TestWhichFailedMintIsAnOutage(t *testing.T) {
	type answers = func(r *http.Request) (*http.Response, error)
	fails := func(err error) answers {
		return func(*http.Request) (*http.Response, error) { return nil, err }
	}
	says := func(status int, body io.Reader) answers {
		return func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Body: io.NopCloser(body)}, nil
		}
	}
	for name, c := range map[string]struct {
		answers answers
		want    probeReport
	}{
		"the name is not known":              {fails(httpxtest.NoSuchName()), reportFailure},
		"the connection breaks":              {fails(httpxtest.BrokenConnection()), reportFailure},
		"nobody listens, as Windows says it": {fails(&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("No connection could be made because the target machine actively refused it.")}), reportFailure},
		"the answer breaks off":              {says(http.StatusOK, iotest.ErrReader(io.ErrUnexpectedEOF)), reportFailure},
		"another certificate":                {fails(&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}), reportFailure},
		"no answer at all":                   {func(r *http.Request) (*http.Response, error) { <-r.Context().Done(); return nil, r.Context().Err() }, reportFailure},
		"too many requests":                  {says(http.StatusTooManyRequests, http.NoBody), reportNone},
		"an answer without a token":          {says(http.StatusOK, strings.NewReader("[]")), reportNone},
	} {
		for _, held := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, homepage held %t", name, held), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					web := &tokenWeb{}
					tokens := bgutils.NewPotProvider(potoken.New(tokenHost{}, &http.Client{Transport: web}, discardLogger{}), discardLogger{})
					if held {
						if _, err := tokens.GeneratePoTokenString(t.Context(), "video", false); err != nil {
							t.Fatalf("with everything in order there is no token: %v", err)
						}
					}
					web.instead = c.answers
					_, err := tokens.GeneratePoTokenString(t.Context(), "video", true)
					if err == nil {
						t.Fatal("there is a token")
					}
					setup := fmt.Errorf("%w: VOD: no formats usable without a GVS PO token (mint failed: %w)", errDownloadSetup, err)
					if got := probeVote(setup); got != c.want {
						t.Errorf("probeVote(%v) = %v, want %v", setup, got, c.want)
					}
				})
			})
		}
	}
}

// tokenWeb is YouTube and Google, as far as the token maker needs them.
type tokenWeb struct {
	instead func(r *http.Request) (*http.Response, error) // answers everything, if it is there
}

func (web *tokenWeb) RoundTrip(r *http.Request) (*http.Response, error) {
	if web.instead != nil {
		return web.instead(r)
	}
	body := "" // Google's script, which nobody runs here
	switch {
	case r.URL.Path == "/":
		body = `<script>ytcfg.set({"VISITOR_DATA":"visitor","INNERTUBE_CLIENT_VERSION":"2.1"});</script>` +
			`<script>window.ytAtN({R: {"challenge":"c=1&t=7200","bgChallenge":{"program":"program","globalName":"trayride",` +
			`"interpreterUrl":{"privateDoNotAccessOrElseTrustedResourceUrlWrappedValue":"//www.google.com/js/th/a.js"}}}});</script>`
	case strings.HasPrefix(r.URL.Path, "/js/th/"):
		body = "script"
	case strings.HasSuffix(r.URL.Path, "/GenerateIT"):
		body = `["integrity token",43200]`
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// tokenHost is a script worker for which everything goes well.
type tokenHost struct{}

func (tokenHost) OpenPage(context.Context) (jshost.PageID, error) {
	return jshost.PageID{Worker: 1, Page: 1}, nil
}
func (tokenHost) BotGuard(context.Context, jshost.PageID, wire.BotGuardIn, []byte) (string, error) {
	return "answer", nil
}
func (tokenHost) MakeToken(context.Context, jshost.PageID, string, string) (string, error) {
	return "token", nil
}
func (tokenHost) ClosePage(jshost.PageID) {}
func (tokenHost) CanStart() bool          { return true }
