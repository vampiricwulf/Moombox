package httpx

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/url"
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
	e, failed := errors.AsType[net.Error](err)
	timeout := failed && e.Timeout()
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		failed = true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		failed = true
	}
	if errors.Is(err, context.Canceled) {
		failed = false // the caller has left, which says nothing about the connection
	}
	if !failed {
		return errors.New(reason(err))
	}
	return &failedConnection{reason(err), timeout}
}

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

// failedConnection is a net.Error that says nothing but its text.
type failedConnection struct {
	text    string
	timeout bool
}

func (e *failedConnection) Error() string   { return e.text }
func (e *failedConnection) Timeout() bool   { return e.timeout }
func (e *failedConnection) Temporary() bool { return e.timeout }
