package httpx

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// Plain says in a few words why a request failed. The error that net/http gives has the
// address in it that was asked for, and often those of the server, of this PC and of its
// proxy, while errors get into the log, into both interfaces and into webhooks.
//
// Nothing of err can be found in what it returns: a time limit of the client's own would
// look like the end of the caller's context there. But a connection that has failed is
// still a net.Error, because that is how others tell an outage from an answer.
func Plain(err error) error {
	if err == nil {
		return nil
	}
	if e, ok := errors.AsType[*url.Error](err); ok {
		err = e.Err // itself it is a net.Error, whatever has happened
	}
	text := reason(err)
	e, failed := errors.AsType[net.Error](err)
	timeout := failed && e.Timeout()
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		failed = true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		failed = true
	}
	if text == "http2: client connection lost" { // the health check has given it up (http2PingTimeout)
		failed = true
	}
	if errors.Is(err, context.Canceled) {
		failed = false // the caller has left, which says nothing about the connection
	}

	if address.MatchString(text) {
		text = "the reason is not shown, because it has an address in it"
	}
	if e, ok := errors.AsType[*net.OpError](err); ok && (e.Op == "proxyconnect" || e.Op == "socks connect") {
		text = "the proxy: " + text // or it would seem to be about the server
	}
	if !failed {
		return errors.New(text)
	}
	return &failedConnection{text, timeout}
}

// address finds what no reason may have in it: a link, a login, a name with a dot, an address
// as IPv4 or IPv6, a port. What reason returns has none as a rule, but several errors in one
// have no bottom, and a server or a proxy can put anything into a text. Sentences, times and
// "HTTP/1.x" pass.
var address = regexp.MustCompile(`://|@|[\pL\pN_-]\.\pL[\pL\pN-]|\d+\.\d+\.\d+\.\d+|::|(\w+:){3}|:\d{3}`)

// reason is the cause at the bottom of err. That mostly has no address in it. These kinds can
// have one, and so can whatever stands in quotes, because it comes from an address or from the
// answer.
func reason(err error) string {
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return "its name cannot be looked up"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "no answer in time"
	}
	if e, ok := errors.AsType[*net.AddrError](err); ok {
		return e.Err
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return "the certificate is for another name"
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return "the certificate is signed by an unknown authority"
	}
	if e, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		if e.Reason != x509.Expired { // the detail of that is what time it is, and shows a wrong clock
			e.Detail = ""
		}
		return strings.TrimSuffix(e.Error(), ": ")
	}
	for errors.Unwrap(err) != nil {
		err = errors.Unwrap(err)
	}
	text, _, _ := strings.Cut(err.Error(), `"`)
	return strings.TrimRight(text, " :")
}

// proxyAnswered is the OnProxyConnectResponse of a transport. It gives an error to a proxy that
// does not connect us. net/http would make one of the proxy's own text, which does not say who
// is speaking, and which can have an address in it. A status from 500 on says that the proxy
// did not get through either, so that is a failed connection.
func proxyAnswered(_ context.Context, _ *url.URL, _ *http.Request, resp *http.Response) error {
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	// Not "HTTP 407": the worker takes that for an answer of YouTube's (probeVote).
	text := fmt.Sprintf("the proxy answers with status %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	if resp.StatusCode < 500 {
		return errors.New(text)
	}
	return &failedConnection{text, false}
}

// failedConnection is a net.Error that says nothing but its text.
type failedConnection struct {
	text    string
	timeout bool
}

func (e *failedConnection) Error() string   { return e.text }
func (e *failedConnection) Timeout() bool   { return e.timeout }
func (e *failedConnection) Temporary() bool { return e.timeout }
