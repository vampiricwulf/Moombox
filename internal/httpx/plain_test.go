package httpx

import (
	"bufio"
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
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/httpx/httpxtest"
)

// harmful is what must not be in these texts: an address, or a piece of one.
var harmful = regexp.MustCompile(`://|\.js|\d+\.\d+\.\d+\.\d+|:(443|\d{5})\b|youtube|login|player|db8|operator|office|10\.0`)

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

	hostThatSays := func(answer string) string {
		u, _ := url.Parse(says(t, answer))
		return u.Host
	}
	refuses := func(status string) error { // a proxy, on the transport that the program has
		return get(t, throughProxy(t, hostThatSays("HTTP/1.1 "+status+"\r\n\r\n")), "https://player.invalid/player.js")
	}
	const hidden = "not shown, because it has an address in it"

	for name, c := range map[string]struct {
		err    error
		says   string
		failed bool // the connection did; otherwise there was an answer, or not even a request
	}{
		"nobody listens":                           {get(t, &http.Client{}, "http://"+nobody+"/player.js"), "refused", true},
		"closed without an answer":                 {get(t, &http.Client{}, says(t, "")), "EOF", true},
		"closed in the middle of it":               {get(t, &http.Client{}, says(t, "HTTP/1.1 200 OK\r\nContent-Length: 9\r\n\r\nvar")), "unexpected EOF", true},
		"reset":                                    {httpxtest.BrokenConnection(), syscall.ECONNRESET.Error(), true},
		"no answer in time":                        {get(t, &http.Client{Timeout: 50 * time.Millisecond}, silent(t, false)), "no answer in time", true},
		"no end of the answer in time":             {get(t, &http.Client{Timeout: 50 * time.Millisecond}, silent(t, true)), "no answer in time", true},
		"a time limit further down":                {&net.OpError{Op: "dial", Net: "tcp", Addr: youtube, Err: context.DeadlineExceeded}, "no answer in time", true},
		"no such name":                             {httpxtest.NoSuchName(), "cannot be looked up", true},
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
		"a connection that has gone silent":          {silentConnection(t), "connection lost", true},
		"a proxy that is not there":                  {get(t, proxied(http.ProxyURL(&url.URL{Scheme: "http", Host: nobody})), "https://"+nobody), "the proxy: ", true},
		"a proxy whose name is not known":            {&net.OpError{Op: "proxyconnect", Net: "tcp", Err: httpxtest.NoSuchName()}, "the proxy: its name cannot be looked up", true},
		"a SOCKS proxy that is none": {get(t, proxied(http.ProxyURL(&url.URL{Scheme: "socks5", Host: hostThatSays("HTTP/1.1 400 Bad Request\r\n\r\n")})), "https://player.invalid/player.js"),
			"the proxy: unexpected protocol version", true},
		"a proxy with a mistyped address": {&net.OpError{Op: "dial", Net: "tcp",
			Err: &net.AddrError{Err: "too many colons in address", Addr: "192.168.1.9:80:80"}}, "too many colons in address", true},

		"a proxy whose address is none": {get(t, proxied(func(*http.Request) (*url.URL, error) { // what ProxyFromEnvironment says
			return nil, fmt.Errorf("invalid proxy address %q: %v", "192.168.1.9:80:80", errors.New(`parse "http://192.168.1.9:80:80": invalid port ":80:80" after host`))
		}), "http://"+nobody), "invalid proxy address", false},
		// A proxy that does not get through either is an outage, and one that does not let us is none.
		"a proxy that has rules": {refuses("403 Blocked, see http://192.168.1.1/why?user=operator"), "the proxy answers with status 403 Forbidden", false},
		"a proxy that does not get through": {refuses("502 Connect to player.invalid:443 via 192.168.1.1 failed: Connection refused"),
			"the proxy answers with status 502 Bad Gateway", true},

		// Whatever else there is, no address gets out.
		"words without an address": {errors.New("Busy until 12:55:18 (HTTP/1.x only, 3 of 4)."), "Busy until 12:55:18 (HTTP/1.x only, 3 of 4).", false},
		"words with a name":        {errors.New("Not for player.invalid"), hidden, false},
		"words with a link":        {errors.New("Blocked, see http://office/why"), hidden, false},
		"words with IPv4":          {errors.New("No route to 10.0.0.1"), hidden, false},
		"words with IPv6":          {errors.New("No route to 2001:db8::1, unreachable"), hidden, false},
		"words with IPv6 in full":  {errors.New("No route to [2001:db8:1:2:3:4:5:6]"), hidden, false},
		"words with a user":        {errors.New("operator@office may not"), hidden, false},
		"words with a port":        {errors.New("player:3128 is busy"), hidden, false},
		"two errors in one":        {errors.Join(httpxtest.BrokenConnection(), httpxtest.BrokenConnection()), hidden, true},
		"an answer that is none":   {get(t, &http.Client{}, says(t, "<a href=http://192.168.1.9/login>Log in</a>\r\n\r\n")), "malformed HTTP", false},
		"a redirect to nowhere":    {get(t, &http.Client{}, says(t, "HTTP/1.1 302 Found\r\nLocation: http://192.168.1.9:80:80/login\r\n\r\n")), "Location", false},
		"redirects without end":    {get(t, &http.Client{}, circle.URL), "10 redirects", false},
		"an address that is none":  {onlyErr(http.NewRequest(http.MethodGet, "https://www.youtube.com:80:80/player.js", nil)), "invalid port", false},
		"the caller has left":      {&url.Error{Op: "Get", URL: "https://www.youtube.com/player.js", Err: context.Canceled}, "canceled", false},
		"the caller has left while it was dialled": {&url.Error{Op: "Get", URL: "https://www.youtube.com/player.js",
			Err: &net.OpError{Op: "dial", Net: "tcp", Addr: youtube, Err: context.Canceled}}, "canceled", false},
	} {
		t.Run(name, func(t *testing.T) {
			err := Plain(c.err)
			text := err.Error()
			if !strings.Contains(text, c.says) || strings.TrimRight(text, " :") != text {
				t.Errorf("Plain gives %q, want %q in it, and no loose end", text, c.says)
			}
			if strings.Contains(text, "proxy") != strings.Contains(c.says, "proxy") {
				t.Errorf("%q: is it about a proxy? want what %q says", text, c.says)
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

// The hook that gives a proxy's refusal its text must let a proxy that does connect us alone.
func TestAProxyThatConnects(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "var a") }))
	srv.Listener = connecting{srv.Listener}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	known := x509.NewCertPool()
	known.AddCert(srv.Certificate())
	client := throughProxy(t, srv.Listener.Addr().String())
	client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: known}
	resp, err := client.Get("https://example.com/player.js") // the name in the certificate, which nobody looks up
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, err := io.ReadAll(resp.Body); string(body) != "var a" || err != nil {
		t.Errorf("the answer is %q, %v", body, err)
	}
}

// connecting is a proxy and the server that it connects to in one: every connection begins
// with the wish for another one.
type connecting struct{ net.Listener }

func (l connecting) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	http.ReadRequest(bufio.NewReader(c))
	io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
	return c, nil
}

// throughProxy returns a client on the program's transport, as it is with this proxy in the
// environment.
func throughProxy(t *testing.T, proxy string) *http.Client {
	tr := NewTransport(TransportOptions{})
	tr.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: proxy})
	t.Cleanup(tr.CloseIdleConnections)
	return ClientWithTransport(10*time.Second, tr)
}

// silentConnection is how a request ends on an HTTP/2 connection that says nothing any more,
// without having been closed: Moombox's own health check gives it up.
func silentConnection(t *testing.T) error {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	between := newBlackHoleProxy(t, srv.Listener.Addr().String())
	const ping = 250 * time.Millisecond // see TestASilentlyDeadHTTP2ConnectionIsReplaced
	tr := NewTransport(TransportOptions{HTTP2SendPingTimeout: ping, HTTP2PingTimeout: ping})
	known := x509.NewCertPool()
	known.AddCert(srv.Certificate())
	tr.TLSClientConfig = &tls.Config{RootCAs: known}
	t.Cleanup(tr.CloseIdleConnections)
	client := ClientWithTransport(10*time.Second, tr)
	address := "https://" + between.ln.Addr().String() + "/player.js"
	resp, err := client.Get(address)
	if err != nil {
		t.Fatalf("while the connection is good: %v", err)
	}
	resp.Body.Close()
	between.freeze()
	return get(t, client, address)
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
