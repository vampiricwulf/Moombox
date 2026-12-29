package httpx

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// harmful is what must not be in these texts: an address, or a piece of one.
var harmful = regexp.MustCompile(`://|\.js|\d+\.\d+\.\d+\.\d+|:(443|\d{5})\b|youtube|login`)

// Why a request failed gets into the log, into both interfaces and into webhooks. So it has
// to be readable, and it must not tell which addresses had a part in it.
func TestPlain(t *testing.T) {
	nobody := nobodyListens(t)
	secure := httptest.NewUnstartedServer(http.NotFoundHandler())
	secure.Config.ErrorLog = log.New(io.Discard, "", 0)
	secure.StartTLS()
	t.Cleanup(secure.Close)
	circle := httptest.NewServer(http.RedirectHandler("/login.js", http.StatusFound))
	t.Cleanup(circle.Close)
	known := x509.NewCertPool()
	known.AddCert(secure.Certificate())
	trusts := func(c *tls.Config) *http.Client {
		return &http.Client{Transport: &http.Transport{TLSClientConfig: c}}
	}
	proxied := func(proxy func(*http.Request) (*url.URL, error)) *http.Client {
		return &http.Client{Transport: &http.Transport{Proxy: proxy}}
	}

	for name, c := range map[string]struct {
		err    error
		says   string
		failed bool // the connection did; otherwise there was an answer, or not even a request
	}{
		"nobody listens":                           {get(t, &http.Client{}, "http://"+nobody+"/player.js"), "refused", true},
		"closed without an answer":                 {get(t, &http.Client{}, says(t, "")), "EOF", true},
		"closed in the middle of it":               {get(t, &http.Client{}, says(t, "HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\nvar")), "unexpected EOF", true},
		"reset":                                    {brokenConnection(), syscall.ECONNRESET.Error(), true},
		"no answer in time":                        {get(t, &http.Client{Timeout: 50 * time.Millisecond}, silent(t, false)), "no answer in time", true},
		"no end of the answer in time":             {get(t, &http.Client{Timeout: 50 * time.Millisecond}, silent(t, true)), "no answer in time", true},
		"a time limit further down":                {&net.OpError{Op: "dial", Net: "tcp", Addr: youtube, Err: context.DeadlineExceeded}, "no answer in time", true},
		"no such name":                             {noSuchName(), "cannot be looked up", true},
		"a certificate by nobody that we know":     {get(t, trusts(&tls.Config{RootCAs: x509.NewCertPool()}), secure.URL), "unknown authority", true},
		"one by somebody with the name of another": {unknownAuthority(), "is signed by an unknown authority", true},
		"a certificate for another name":           {get(t, trusts(&tls.Config{RootCAs: known, ServerName: "www.youtube.com"}), secure.URL), "for another name", true},
		"a certificate for no address":             {get(t, trusts(&tls.Config{RootCAs: known, ServerName: "192.168.1.9"}), secure.URL), "for another name", true},
		"a certificate for some addresses only": {badCertificate(x509.CANotAuthorizedForThisName,
			`IP address "192.168.1.9" is not permitted by any constraint`), "not authorized to sign for this name", true},
		"an expired certificate": { // or a clock that is wrong, and the text shows it
			get(t, trusts(&tls.Config{RootCAs: known, ServerName: "example.com", Time: func() time.Time { return time.Date(2126, 1, 2, 3, 4, 5, 0, time.UTC) }}), secure.URL),
			"expired or is not yet valid: current time 2126-01-02T03:04:05Z is after ", true},
		"an expired certificate, as Windows says it": {badCertificate(x509.Expired, ""), "expired or is not yet valid", true},
		"a proxy that is not there":                  {get(t, proxied(http.ProxyURL(&url.URL{Scheme: "http", Host: nobody})), "https://"+nobody), "refused", true},
		"a proxy with a mistyped address": {&net.OpError{Op: "dial", Net: "tcp",
			Err: &net.AddrError{Err: "too many colons in address", Addr: "192.168.1.9:80:80"}}, "too many colons in address", true},

		"a proxy whose address is none": {get(t, proxied(func(*http.Request) (*url.URL, error) { // what ProxyFromEnvironment says
			return nil, fmt.Errorf("invalid proxy address %q: %v", "192.168.1.9:80:80", errors.New(`parse "http://192.168.1.9:80:80": invalid port ":80:80" after host`))
		}), "http://"+nobody), "invalid proxy address", false},
		"an answer that is none":  {get(t, &http.Client{}, says(t, "<a href=http://192.168.1.9/login>Log in</a>\r\n\r\n")), "malformed HTTP", false},
		"a redirect to nowhere":   {get(t, &http.Client{}, says(t, "HTTP/1.1 302 Found\r\nLocation: http://192.168.1.9:80:80/login\r\n\r\n")), "Location", false},
		"redirects without end":   {get(t, &http.Client{}, circle.URL), "10 redirects", false},
		"an address that is none": {onlyErr(http.NewRequest(http.MethodGet, "https://www.youtube.com:80:80/player.js", nil)), "invalid port", false},
		"the caller has left":     {&url.Error{Op: "Get", URL: "https://www.youtube.com/player.js", Err: context.Canceled}, "canceled", false},
		"the caller has left while it was dialled": {&url.Error{Op: "Get", URL: "https://www.youtube.com/player.js",
			Err: &net.OpError{Op: "dial", Net: "tcp", Addr: youtube, Err: context.Canceled}}, "canceled", false},
	} {
		t.Run(name, func(t *testing.T) {
			err := Plain(c.err)
			text := err.Error()
			if !strings.Contains(text, c.says) || strings.TrimRight(text, " :") != text {
				t.Errorf("Plain gives %q, want %q in it, and no loose end", text, c.says)
			}
			if found := harmful.FindString(text); found != "" {
				t.Errorf("%q is in %q", found, text)
			}
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				t.Errorf("%v looks like the end of the caller's time", err)
			}
			e, failed := errors.AsType[net.Error](err)
			if failed != c.failed {
				t.Errorf("%q is a net.Error: %t, want %t", text, failed, c.failed)
			}
			if was, ok := errors.AsType[net.Error](c.err); ok && failed && e.Timeout() != was.Timeout() {
				t.Errorf("%q is a timeout: %t, want %t", text, e.Timeout(), was.Timeout())
			}
		})
	}

	if err := Plain(nil); err != nil {
		t.Errorf("Plain makes an error of nothing: %v", err)
	}
}

// get asks for something and returns how that fails.
func get(t *testing.T, client *http.Client, address string) error {
	t.Helper()
	if client.Timeout == 0 {
		client.Timeout = 10 * time.Second
	}
	resp, err := client.Get(address)
	if err == nil {
		defer resp.Body.Close()
		_, err = io.ReadAll(resp.Body)
	}
	if err == nil {
		t.Fatalf("%s: the request does not fail", address)
	}
	return err
}

func onlyErr(_ any, err error) error { return err }

// nobodyListens returns an address of this PC where nobody listens.
func nobodyListens(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// says returns the address of a script on this PC. Whoever asks for it gets this answer, and
// the connection is closed.
func says(t *testing.T, answer string) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("panic: %v", r)
			}
		}()
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			c.Read(make([]byte, 4096)) // or closing it would break the connection off
			io.WriteString(c, answer)
			c.Close()
		}
	}()
	return "http://" + l.Addr().String() + "/player.js"
}

// silent returns the address of a script that does not come, or whose end does not.
func silent(t *testing.T, begins bool) string {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if begins {
			io.WriteString(w, "var")
			w.(http.Flusher).Flush()
		}
		<-r.Context().Done()
	}))
	t.Cleanup(s.Close)
	return s.URL + "/player.js"
}

var youtube = &net.TCPAddr{IP: net.IPv4(142, 250, 74, 46), Port: 443}

// brokenConnection is what net/http says when a connection breaks. It has the address of
// this PC in it.
func brokenConnection() error {
	return &net.OpError{Op: "read", Net: "tcp",
		Source: &net.TCPAddr{IP: net.IPv4(192, 168, 1, 5), Port: 50234}, Addr: youtube,
		Err: os.NewSyscallError("read", syscall.ECONNRESET)}
}

// noSuchName is what it says when a name cannot be looked up. Its text can have the two
// addresses of that request in it.
func noSuchName() error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{
		Err:  "read udp 192.168.1.5:50234->192.168.1.1:53: i/o timeout",
		Name: "www.youtube.com", Server: "192.168.1.1:53", IsTimeout: true}}
}

// badCertificate is what it says to a certificate that is not valid.
func badCertificate(why x509.InvalidReason, detail string) error {
	return &tls.CertificateVerificationError{Err: x509.CertificateInvalidError{Cert: &x509.Certificate{}, Reason: why, Detail: detail}}
}

// unknownAuthority is what it says to a certificate by somebody who only has the name of an
// authority that this PC knows. That name is in the text, and here it is an address.
func unknownAuthority() error {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	otherKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	made := func(c, by *x509.Certificate, key *ecdsa.PrivateKey) *x509.Certificate {
		c.SerialNumber, c.NotAfter = big.NewInt(1), time.Now().Add(time.Hour)
		text, _ := x509.CreateCertificate(rand.Reader, c, by, &key.PublicKey, key)
		c, _ = x509.ParseCertificate(text)
		return c
	}
	authority := &x509.Certificate{Subject: pkix.Name{CommonName: "192.168.1.9"}, IsCA: true, BasicConstraintsValid: true}
	known := x509.NewCertPool()
	known.AddCert(made(authority, authority, key))
	_, err := made(&x509.Certificate{}, authority, otherKey).Verify(x509.VerifyOptions{Roots: known})
	return &tls.CertificateVerificationError{Err: err}
}
