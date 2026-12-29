package potoken

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/vampiricwulf/Moombox/internal/botguard"
)

const (
	homepageURL = "https://www.youtube.com/"

	// homepageCookie has the language, and the consent without which a visitor from Europe
	// is sent to another page.
	homepageCookie = "PREF=hl=en&tz=UTC; SOCS=CAI"

	// userAgent is that of bgutils-js, and all requests of the maker carry it. It is a part
	// of Google's verdict: with the name of a browser that the page is not, a share of the
	// tokens was refused, and with this one none (measured 2026-12-28).
	userAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36(KHTML, like Gecko)"

	// dataTime is how long the data is good. YouTube's own challenge in it seems to end then,
	// too: it says t=7200.
	dataTime = 2 * time.Hour
)

// How long after a load the next one may begin. YouTube answers too many requests with a
// captcha, and then for everybody behind the same address: five in ten seconds were too
// many. But without any data there is no token, and a stream that begins waits for one.
const (
	pauseWithData     = time.Minute
	pauseWithoutData  = 10 * time.Second
	pauseAfterCaptcha = 10 * time.Minute // or a rate limit
)

// homepage is what the maker keeps of YouTube's homepage, and the script that it names.
// Nothing in it ever changes. It is held in memory only.
type homepage struct {
	botguard.Page
	interpreter []byte    // Google's script, from InterpreterURL
	loaded      time.Time // when the load began
}

// PlayerURL returns the address of the player that YouTube's homepage names. That is the
// current one.
func (m *Maker) PlayerURL(ctx context.Context) (string, error) {
	loading, err := m.wantHomepage(false)
	if err != nil {
		return "", err
	}
	d, err := m.awaitHomepage(ctx, loading)
	if err != nil {
		return "", err
	}
	if d.PlayerURL == "" {
		return "", errors.New("YouTube's homepage names no player")
	}
	return d.PlayerURL, nil
}

// wantHomepage has the homepage loaded if the data is too old, or if it is for a new minter
// and the data is used up. It returns what to wait for, which is nil if there is nothing to
// wait for. An error says that there is no data and will be none soon.
func (m *Maker) wantHomepage(forMinter bool) (loading <-chan struct{}, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data != nil && m.age(m.data.loaded) <= dataTime && !(forMinter && m.usedUp) {
		return nil, nil
	}
	if m.loading == nil && m.mayLoad() {
		m.load()
	}
	if m.loading == nil && m.data == nil {
		return nil, m.noHomepage()
	}
	return m.loading, nil
}

// awaitHomepage waits for a load, if there is one to wait for, and returns the data that is
// there then. If the load has failed, that is the last one, whatever its age.
func (m *Maker) awaitHomepage(ctx context.Context, loading <-chan struct{}) (*homepage, error) {
	if loading != nil {
		select {
		case <-loading:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data == nil {
		return nil, m.noHomepage()
	}
	return m.data, nil
}

// useUp has the homepage loaded again for the next minter, after a mint has failed with d,
// and Google's script with it. What came for that the last time can have been something else,
// like the page of a filter. If there is newer data than d, that gets its chance.
func (m *Maker) useUp(d *homepage) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data == d {
		m.usedUp, m.badScript = true, true
	}
}

var errNoHomepage = errors.New("YouTube's homepage could not be read")

// noHomepage says why the last load has failed. The caller holds m.mu.
func (m *Maker) noHomepage() error { return fmt.Errorf("%w: %w", errNoHomepage, m.loadErr) }

// addNoHomepage adds to the error of a mint why the last load has failed, if it has and the
// error does not say so yet. The mint has gone on with old data then, and that can be the
// reason. It comes first, because who shows the error may cut off the end. While the next
// load is under way, the last one is no news any more: it can be from hours ago.
func (m *Maker) addNoHomepage(err error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.loadErr == nil || m.loading != nil || errors.Is(err, errNoHomepage) {
		return err
	}
	return fmt.Errorf("%w; %w", m.noHomepage(), err)
}

// mayLoad reports whether the homepage can be asked for again. The caller holds m.mu.
func (m *Maker) mayLoad() bool {
	pause := pauseWithoutData
	if m.data != nil {
		pause = pauseWithData
	}
	return m.age(m.loadBegan) >= pause && m.age(m.captcha) >= pauseAfterCaptcha
}

// load begins to load the homepage. A load belongs to nobody: it goes on when those who wait
// for it have left, and what comes of it is kept. The caller holds m.mu.
func (m *Maker) load() {
	last, began, over := m.data, m.now(), make(chan struct{})
	if m.badScript {
		last = nil // so that nothing is taken over from it
	}
	m.loading, m.loadBegan = over, began
	go func() {
		var d *homepage
		err := errors.New("a mistake in Moombox, see the log")
		defer func() {
			if r := recover(); r != nil {
				m.logger.Error("[POT] panic while loading YouTube's homepage", "panic", r, "stack", string(debug.Stack()))
			}
			m.loaded(d, err)
			close(over)
		}()
		d, err = m.readHomepage(last, began)
	}()
}

// loaded notes how a load has ended.
func (m *Maker) loaded(d *homepage, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loading, m.loadErr = nil, err
	if err == nil {
		m.data, m.usedUp, m.badScript = d, false, false
	} else if _, ok := errors.AsType[tooMany](err); ok {
		m.captcha = m.now()
	}
}

// readHomepage loads the homepage, and the script that it names. If that is the one of last,
// it is taken over from there. last can be nil.
func (m *Maker) readHomepage(last *homepage, began time.Time) (d *homepage, err error) {
	start := time.Now()
	defer func() {
		took := time.Since(start).Round(time.Millisecond)
		if err != nil {
			m.logger.Debug("[POT] YouTube's homepage could not be read", "err", err, "took", took)
		} else {
			m.logger.Debug("[POT] YouTube's homepage loaded", "took", took)
		}
	}()
	html, err := m.fetch(context.Background(), request{
		url:    homepageURL,
		header: map[string]string{"Accept": "*/*", "Accept-Language": "en-US,en;q=0.7", "Cookie": homepageCookie},
		time:   8 * time.Second,
		size:   4 << 20,
	})
	if err != nil {
		return nil, err
	}
	page, err := botguard.ParsePage(html)
	if err != nil {
		return nil, fmt.Errorf("it lacks what BotGuard needs: %w", err)
	}
	page.Ytcfg = bytes.Clone(page.Ytcfg) // or the whole page would stay in memory
	d = &homepage{Page: page, loaded: began}
	if last != nil && last.InterpreterURL == d.InterpreterURL {
		d.interpreter = last.interpreter
		return d, nil
	}
	d.interpreter, err = m.fetch(context.Background(), request{url: d.InterpreterURL, time: 10 * time.Second, size: 20 << 20})
	if err == nil && len(d.interpreter) == 0 {
		err = errors.New("it is empty")
	}
	if err != nil {
		return nil, fmt.Errorf("BotGuard's script did not come: %w", err)
	}
	return d, nil
}

// ownClient returns a client with the transport of another one and nothing else of it.
// Cookies would tell YouTube more than it has to know. And a redirect is not followed,
// because the script that is run has to come from the address that was checked, and BotGuard's
// answer has to go nowhere else.
func ownClient(client *http.Client) *http.Client {
	return &http.Client{
		Transport:     client.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// request is something that the maker asks for over the network.
type request struct {
	url    string
	header map[string]string // beside the User-Agent
	body   []byte            // nil if there is nothing to send
	time   time.Duration     // in which all of the answer has to come
	size   int64             // how large the answer can be
}

// fetch makes a request and returns what comes. Only status 200 counts.
//
// Its errors are for an operator to read. They wrap nothing that net/http says: that has
// addresses in it, and a time limit in it would look like the end of ctx. When that has
// ended, the caller has to notice it, because the error does not say so.
func (m *Maker) fetch(ctx context.Context, r request) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, r.time)
	defer cancel()
	method := http.MethodGet
	if r.body != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, r.url, bytes.NewReader(r.body))
	if err != nil {
		return nil, plain(err)
	}
	req.Header.Set("User-Agent", userAgent)
	for name, value := range r.header {
		req.Header.Set(name, value)
	}
	failed := func(err error) error {
		if ctx.Err() != nil {
			return fmt.Errorf("no answer within %.2g s", r.time.Seconds())
		}
		return plain(err)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, failed(err)
	}
	defer resp.Body.Close()
	if err := refusal(resp); err != nil {
		return nil, err
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, r.size+1))
	if err != nil {
		return nil, failed(err)
	}
	if int64(len(body)) > r.size {
		return nil, fmt.Errorf("it is larger than %d MB", r.size>>20)
	}
	return body, nil
}

// tooMany is how YouTube or Google says that there were too many requests from here.
type tooMany string

func (e tooMany) Error() string { return string(e) }

// refusal says why an answer does not count, and nil if it does.
func refusal(resp *http.Response) error {
	switch to, err := resp.Location(); {
	case resp.StatusCode == http.StatusOK:
		return nil
	case resp.StatusCode == http.StatusTooManyRequests:
		return tooMany("there were too many requests (status 429)")
	case resp.StatusCode/100 != 3 || err != nil:
		return fmt.Errorf("status %d", resp.StatusCode)
	case strings.HasPrefix(to.Path, "/sorry/"):
		return tooMany("it asks for a captcha")
	default:
		return fmt.Errorf("it redirects to %q", to.Hostname())
	}
}

// plain says in a few words why a connection failed. The whole text of such an error has the
// address in it that was asked for, and often those of this PC and of its proxy. The cause
// at the bottom of it mostly has none. These kinds can have one.
func plain(err error) error {
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return errors.New("its name cannot be looked up")
	}
	if e, ok := errors.AsType[*net.AddrError](err); ok {
		return errors.New(e.Err)
	}
	if _, ok := errors.AsType[x509.HostnameError](err); ok {
		return errors.New("the certificate is for another name")
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return errors.New("the certificate is signed by an unknown authority")
	}
	if e, ok := errors.AsType[x509.CertificateInvalidError](err); ok {
		if e.Reason != x509.Expired { // the detail of that is what time it is, and shows a wrong clock
			e.Detail = ""
		}
		return errors.New(strings.TrimSuffix(e.Error(), ": "))
	}
	for errors.Unwrap(err) != nil {
		err = errors.Unwrap(err)
	}
	return errors.New(err.Error())
}
