package potoken

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vampiricwulf/Moombox/internal/bgutils"
	"github.com/vampiricwulf/Moombox/internal/constants"
	"github.com/vampiricwulf/Moombox/internal/httpx"
	"github.com/vampiricwulf/Moombox/internal/httpx/httpxtest"
	"github.com/vampiricwulf/Moombox/internal/jshost"
	"github.com/vampiricwulf/Moombox/internal/jsworker/wire"
	"github.com/vampiricwulf/Moombox/internal/utils"
	"github.com/vampiricwulf/Moombox/internal/youtube"
)

// TestLiveTokensAreAccepted asks the real YouTube whether it accepts our tokens. The real
// script worker makes them. Nothing else can show that: BotGuard does not say what it
// thinks of a page, and Google gives an integrity token to pages that it does not believe.
//
// It is for the day on which YouTube has changed something. Run it when that is in question,
// and once, because YouTube blocks whoever asks too much:
//
//	bash .github/scripts/live-tests.sh --video <ID of a video that is live> tokens
//
// YouTube serves any link at first, and looks at its token when the link is about 45 s old.
// So the tokens, one by each route, are tried on one link that is older than that. No token
// at all and a damaged one are tried before them, and YouTube has to refuse both. If it does
// not, the link needs no token, and then this proves nothing.
//
// It is signed out, because YouTube wants no token from an account with Premium.
//
// It makes 12 requests: one each for the homepage, Google's script, the watch page and the
// player, one by each route for an integrity token, and six for small pieces of one stream.
//
// It prints counts, sizes, routes, times and fixed texts, and never what is on a page, a
// token or an address.
func TestLiveTokensAreAccepted(t *testing.T) {
	video := os.Getenv("MOOMBOX_LIVE_TOKENS_VIDEO")
	if video == "" {
		t.Skip("MOOMBOX_LIVE_TOKENS_VIDEO does not name a video that is live")
	}
	id := utils.ExtractVideoID(video)
	if id == "" {
		t.Fatal("there is no video ID in MOOMBOX_LIVE_TOKENS_VIDEO")
	}
	each := 1
	if text := os.Getenv("MOOMBOX_LIVE_TOKENS"); text != "" {
		var err error
		if each, err = strconv.Atoi(text); err != nil || each < 1 || each > 3 {
			t.Fatal("MOOMBOX_LIVE_TOKENS is not the number of tokens for each route, 1 to 3")
		}
	}
	ctx := t.Context()
	if end, ok := t.Deadline(); ok { // when go test ends it, and does not say why
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, end.Add(-10*time.Second))
		defer cancel()
	}

	log := &liveLog{}
	host := jshost.New(jshost.Options{Exe: jshost.SelfPath, Args: []string{wire.Arg, wire.Protocol}, Idle: 5 * time.Minute, Logger: log})
	defer host.Close()
	maker := New(host, &http.Client{}, log)
	c := &liveCheck{maker: maker, video: &realVideo{id: id, host: host, fetch: maker.fetch, client: &http.Client{}}, log: log, each: each}
	err := c.run(ctx)

	// The runner shows the last line of whatever has failed. So the reasons come last.
	for _, line := range log.all() {
		if c.mustNotSay(line) {
			t.Error(c.sayable(line))
		} else {
			t.Log(line)
		}
	}
	if err != nil {
		t.Fatal(c.sayable(err.Error()))
	}
	for _, step := range []string{"controls", "GenerateIT", "att-log"} {
		t.Run(step, func(t *testing.T) {
			if why := c.failed[step]; why != "" {
				t.Error(c.sayable(why))
			}
		})
	}
	if len(c.failed) > 0 { // go test can have been told to run one of the steps only
		t.Fail()
	}
}

// liveCheck makes tokens by both routes and has YouTube look at them.
type liveCheck struct {
	maker *Maker
	video liveVideo
	log   *liveLog
	each  int // how many tokens by each route

	secrets []string          // what must not be in any text
	failed  map[string]string // why, by step: "controls" or a route
}

// liveVideo is a video that is live now.
type liveVideo interface {
	// watch reads the watch page, which has a link that is new.
	watch(ctx context.Context) (liveLink, error)
	// solve makes the link usable, for which it takes the script worker.
	solve(ctx context.Context) error
	// ask asks for a piece of the stream with a token, or without one if that is "".
	ask(ctx context.Context, token string) (status int, err error)
}

// liveLink is what the check has to know about the link of a video.
type liveLink struct {
	binding string // what a token for it has to be bound to
	kind    string // what that is, one of package youtube's words
	secrets []string
}

const (
	// lookedAt is how old a link is when YouTube has looked at its token for certain.
	lookedAt = 48 * time.Second
	// servesAll is how old it can be and still be served without one.
	servesAll = 25 * time.Second
)

// liveTry is one token, or what stands in the place of one, and what YouTube has to say to it.
type liveTry struct {
	step  string // "controls" or a route
	name  string
	token string
	want  int
}

// run does the whole check. An error is for a step without which nothing can go on. Whatever
// else fails is in c.failed afterwards.
func (c *liveCheck) run(ctx context.Context) (err error) {
	defer func() {
		if _, ok := errors.AsType[tooMany](err); ok { // and whoever tries again makes it worse
			err = fmt.Errorf("too many requests from this address. Wait some hours, and do not try again before that: %w", err)
		}
	}()
	c.failed = map[string]string{}
	link, err := c.video.watch(ctx)
	if err != nil {
		return fmt.Errorf("no link that needs a token: %w", err)
	}
	issued := time.Now()
	c.secrets = append(c.secrets, link.secrets...)
	c.log.add("a link of itag 140; a token for it is bound to: %s", link.kind)

	tries, err := c.makeTokens(ctx, link.binding)
	if err != nil || len(tries) == 0 {
		return err
	}
	if err := c.video.solve(ctx); err != nil {
		return fmt.Errorf("no link that needs a token: %w", err)
	}
	// While the link is new, it has to work without a token. If it does not, something else
	// is wrong with it, and the rest would only seem to be about tokens.
	status, err := c.video.ask(ctx, "")
	works, age := status == http.StatusOK, time.Since(issued) // the first answer can take a while
	switch {
	case works:
		c.log.add("without a token after %d s: served", age/time.Second)
	case age < servesAll:
		return fmt.Errorf("no link that needs a token: after %d s it is refused already: %s", age/time.Second, answer(status, err))
	default:
		c.log.add("the link was too old by then to see whether it works at first, without a token")
	}

	fake := damaged(tries[0].token)
	c.secrets = append(c.secrets, fake)
	if err := pause(ctx, time.Until(issued.Add(lookedAt))); err != nil {
		return err
	}
	c.log.add("the link is %d s old", time.Since(issued)/time.Second)
	// The controls come first. When they are refused, YouTube has looked at the link, and what
	// it serves after that is accepted.
	controls := []liveTry{
		{step: "controls", name: "no token", want: http.StatusForbidden},
		{step: "controls", name: "a damaged token", token: fake, want: http.StatusForbidden},
	}
	right := map[string]int{}
	for _, try := range append(controls, tries...) {
		status, err := c.video.ask(ctx, try.token)
		if err != nil { // once more, because the network has its moods
			status, err = c.video.ask(ctx, try.token)
		}
		c.log.add("%s: %s", try.name, answer(status, err))
		works = works || status == http.StatusOK
		if status == try.want {
			right[try.step]++
		} else if c.failed[try.step] == "" {
			c.failed[try.step] = try.wrong(status, err)
		}
	}
	if !works { // so nobody can say whether it is the tokens or the link
		return errors.New("no link that needs a token: nothing is served, and it was too old by then to see whether it works at first")
	}
	c.log.add("accepted: %d of %d by att/log, %d of %d by GenerateIT; refused, as they have to be: %d of 2",
		right["att-log"], c.each, right["GenerateIT"], c.each, right["controls"])
	return nil
}

// wrong says what an answer means that is not the one that has to come.
func (try liveTry) wrong(status int, err error) string {
	switch {
	case err != nil:
		return fmt.Sprintf("no answer from YouTube with %s: %v", try.name, err)
	case try.step == "controls": // then the others prove nothing either
		return fmt.Sprintf("no link that needs a token: with %s it gives status %d, want %d", try.name, status, try.want)
	default:
		return fmt.Sprintf("YouTube does not accept %s: status %d", try.name, status)
	}
}

// makeTokens makes tokens by both routes, each from a BotGuard run of its own. That a route
// gives none is noted for the route, and any other error ends the check.
func (c *liveCheck) makeTokens(ctx context.Context, binding string) (tries []liveTry, err error) {
	for _, r := range []route{attLog, generateIT} {
		step := strings.ReplaceAll(string(r), "/", "-")
		for i := range c.each {
			c.maker.mu.Lock()
			c.maker.route = r
			c.maker.mu.Unlock()
			began := time.Now()
			token, err := c.maker.Mint(ctx, binding, true)
			took := time.Since(began).Round(time.Millisecond)

			c.maker.mu.Lock()
			mt, d := c.maker.minter, c.maker.data
			c.maker.mu.Unlock()
			if d != nil {
				c.secrets = append(c.secrets, d.Challenge, d.VisitorData, d.Program)
			}
			if err != nil {
				return nil, err
			}
			c.secrets = append(c.secrets, token, mt.integrityToken)
			if mt.route != r { // the maker has gone on by the other one
				why := c.log.last("no integrity token by " + string(r))
				if d.Challenge == "" { // so it has not even tried att/log
					why = "the homepage has no challenge for att/log"
				}
				c.failed[step] = fmt.Sprintf("token %d of %d: %s", i+1, c.each, why)
				break
			}
			name := fmt.Sprintf("token %d of %d by %s", i+1, c.each, r)
			size := len(strings.TrimRight(mt.integrityToken, "=")) * 3 / 4
			if n, ok := bgutils.ITBytes(token, binding); !ok || n != size {
				c.failed[step] = fmt.Sprintf("%s has the wrong size: %d characters, with an integrity token of %d bytes", name, len(token), size)
				break
			}
			c.log.add("%s: %d characters, integrity token of %d bytes, made in %v", name, len(token), size, took)
			tries = append(tries, liveTry{step: step, name: name, token: token, want: http.StatusOK})
		}
	}
	return tries, nil
}

// mustNotSay reports whether there is a secret in a text, or an address.
func (c *liveCheck) mustNotSay(text string) bool {
	return harmful.MatchString(text) || slices.ContainsFunc(c.secrets, func(secret string) bool {
		return secret != "" && strings.Contains(text, secret)
	})
}

// sayable returns a text, or what to say in its place.
func (c *liveCheck) sayable(text string) string {
	if c.mustNotSay(text) {
		return "there is a secret or an address in what was to be said here, so it is not shown"
	}
	return text
}

// damaged returns a token that is as long as a real one, and which nobody has made.
func damaged(token string) string {
	b := []byte(token)
	for i := len(b)/2 - 3; i < len(b)/2+3; i++ {
		if b[i] == 'A' {
			b[i] = 'B'
		} else {
			b[i] = 'A'
		}
	}
	return string(b)
}

func answer(status int, err error) string {
	if err != nil {
		return err.Error()
	}
	return fmt.Sprintf("status %d", status)
}

func pause(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return errors.New("the time for the whole check is over")
	}
}

// liveLog keeps all lines until it is known what must not be in them.
type liveLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *liveLog) Debug(msg string, args ...any) { l.note(msg, args) }
func (l *liveLog) Info(msg string, args ...any)  { l.note(msg, args) }
func (l *liveLog) Warn(msg string, args ...any)  { l.note("WARN "+msg, args) }
func (l *liveLog) Error(msg string, args ...any) { l.note("ERROR "+msg, args) }

func (l *liveLog) note(msg string, args []any) {
	for i := 0; i+1 < len(args); i += 2 {
		msg += fmt.Sprintf(" %v=%v", args[i], args[i+1])
	}
	l.add("%s", msg)
}

func (l *liveLog) add(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *liveLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.lines)
}

// last returns the last thing that was said about something, from there on.
func (l *liveLog) last(about string) string {
	for _, line := range slices.Backward(l.all()) {
		if i := strings.Index(line, about); i >= 0 {
			return line[i:]
		}
	}
	return about + ": for no reason that anybody gave"
}

// realVideo is a video on YouTube, for somebody who is not signed in.
type realVideo struct {
	id    string
	host  *jshost.Host
	fetch func(context.Context, request) ([]byte, error)

	client *http.Client // for the stream

	player  string
	link    *url.URL
	query   url.Values
	segment int // the one to ask for; 0 as long as nobody knows where the stream is
}

func (v *realVideo) watch(ctx context.Context) (link liveLink, err error) {
	page, err := youtube.FetchWatchPage(ctx, v.id, constants.SignedOutYouTubePageCookie)
	if err != nil {
		return link, fmt.Errorf("the watch page did not come: %w", withoutAddress(err))
	}
	answer := page.PlayerResponse
	data, _ := answer["streamingData"].(map[string]any)
	formats, _ := data["adaptiveFormats"].([]any)
	for _, format := range formats {
		f, _ := format.(map[string]any)
		if text, _ := f["url"].(string); f["itag"] == 140.0 && text != "" {
			if v.link, err = url.Parse(text); err != nil {
				return link, errors.New("the link of itag 140 is none")
			}
		}
	}
	if v.link == nil {
		playable, _ := answer["playabilityStatus"].(map[string]any)
		switch playable["status"] {
		case nil:
			return link, errors.New("the watch page says nothing about the video")
		case "OK":
			return link, errors.New("there is no link for itag 140, so the broadcast is probably over")
		case "LOGIN_REQUIRED":
			if reason, _ := playable["reason"].(string); strings.Contains(reason, "not a bot") {
				return link, tooMany("YouTube takes us for a bot")
			}
			return link, errors.New("YouTube wants a login for it")
		case "LIVE_STREAM_OFFLINE":
			return link, errors.New("the video is not live")
		default:
			return link, errors.New("YouTube does not play this video")
		}
	}
	v.query, v.player = v.link.Query(), page.Ytcfg.PlayerURL
	link.binding, link.kind = youtube.GvsContentBinding(v.id, page.Ytcfg, false, "")
	link.secrets = []string{page.Ytcfg.VisitorData, v.link.Hostname()}
	for _, values := range v.query {
		if len(values[0]) > 6 { // the address of this PC is one of them
			link.secrets = append(link.secrets, values[0])
		}
	}
	return link, nil
}

// withoutAddress says why a page did not come. The whole text has its address in it.
func withoutAddress(err error) error {
	switch status := regexp.MustCompile(`HTTP \d{3}`).FindString(err.Error()); status {
	case "":
		return httpx.Plain(err)
	case "HTTP 429":
		return tooMany(status)
	default:
		return errors.New(status)
	}
}

func (v *realVideo) solve(ctx context.Context) error {
	n := v.query.Get("n")
	if n == "" {
		return nil
	}
	raw, err := v.fetch(ctx, request{url: v.player, time: 30 * time.Second, size: 20 << 20})
	if err != nil {
		return fmt.Errorf("the player did not come: %w", err)
	}
	for _, by := range []string{wire.ByPort, wire.ByEjs} {
		compiled, err := v.host.PreparePlayer(ctx, by, raw)
		if err != nil {
			continue
		}
		if err := v.host.LoadPlayer(ctx, by, compiled); err != nil {
			continue
		}
		out, err := v.host.SolvePlayer(ctx, by, nil, []string{n})
		if solved := out.Ns[n]; err == nil && solved != "" && solved != n {
			v.query.Set("n", solved)
			return nil
		}
	}
	return errors.New("nobody solves today's player; the group cipher says more")
}

func (v *realVideo) ask(ctx context.Context, token string) (status int, err error) {
	if v.segment == 0 {
		// An answer says which segment is the newest, but a refusal may not. Then the next one
		// who asks finds it out. The segment before the newest is complete.
		status, head, err := v.get(ctx, token)
		if head == 0 {
			return status, err
		}
		v.segment = head - 1
	}
	status, _, err = v.get(ctx, token)
	return status, err
}

func (v *realVideo) get(ctx context.Context, token string) (status, head int, err error) {
	query := url.Values{"sq": {strconv.Itoa(v.segment)}}
	for name, value := range v.query {
		query[name] = value
	}
	if token != "" {
		query.Set("pot", token)
	}
	link := *v.link
	link.RawQuery = query.Encode()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.String(), nil)
	if err != nil {
		return 0, 0, httpx.Plain(err)
	}
	req.Header.Set("User-Agent", constants.UserAgents.Web)
	resp, err := v.client.Do(req)
	if err != nil {
		return 0, 0, httpx.Plain(err)
	}
	defer resp.Body.Close()
	head, _ = strconv.Atoi(resp.Header.Get("X-Head-Seqnum")) // 0 if it does not say
	n, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<10))
	if resp.StatusCode == http.StatusOK && n == 0 {
		return 0, head, errors.New("status 200, and nothing in it")
	}
	return resp.StatusCode, head, nil
}

// The runner shows why the check has failed, and whoever repairs the tokens begins with that.
// These are the reasons that the check finds by itself.
func TestTheLiveCheckSaysWhatIsWrong(t *testing.T) {
	for name, c := range map[string]struct {
		set    func(w *world, v *madeUpVideo)
		ends   string            // what the error begins with that ends the check
		failed map[string]string // what the reasons begin with, by step
	}{
		"nothing": {func(*world, *madeUpVideo) {}, "", nil},
		"a route gives no integrity token": {func(w *world, _ *madeUpVideo) { w.web.instead["att/log"] = status(403) }, "",
			map[string]string{"att-log": "token 1 of 1: no integrity token by att/log: status 403"}},
		"a homepage without a challenge for att/log": {func(w *world, _ *madeUpVideo) {
			w.web.homepage = func(n int) string { return strings.Replace(homepageWith(n, "a"), `"challenge":`, `"other":`, 1) }
		}, "", map[string]string{"att-log": "token 1 of 1: the homepage has no challenge for att/log"}},
		"too many requests": {func(w *world, _ *madeUpVideo) { w.web.instead["homepage"] = status(429) },
			"too many requests from this address. Wait some hours, and do not try again before that: YouTube's homepage could not be read: ", nil},
		"a token of another size": {func(_ *world, v *madeUpVideo) { v.longer = "att/log" }, "",
			map[string]string{"att-log": "token 1 of 1 by att/log has the wrong size: "}},
		"YouTube refuses a route": {func(_ *world, v *madeUpVideo) { v.refuses = "GenerateIT" }, "",
			map[string]string{"GenerateIT": "YouTube does not accept token 1 of 1 by GenerateIT: status 403"}},
		"the link needs no token": {func(_ *world, v *madeUpVideo) { v.late = 200 }, "",
			map[string]string{"controls": "no link that needs a token: with no token it gives status 200, want 403"}},
		"the link never works": {func(_ *world, v *madeUpVideo) { v.early = 403 }, "no link that needs a token: after ", nil},
		"the network goes down": {func(_ *world, v *madeUpVideo) { v.down = true }, "", map[string]string{
			"controls":   "no answer from YouTube with no token: ",
			"att-log":    "no answer from YouTube with token 1 of 1 by att/log: ",
			"GenerateIT": "no answer from YouTube with token 1 of 1 by GenerateIT: "}},
		// The link is too old for a try without a token when the first answer comes.
		"a slow PC": {func(w *world, v *madeUpVideo) { w.host.takes["run"], v.slow = 9*time.Second, 30*time.Second }, "", nil},
		"a slow PC, and YouTube refuses all": {func(w *world, v *madeUpVideo) {
			w.host.takes["run"], v.slow, v.refuses = 9*time.Second, 30*time.Second, "token"
		}, "no link that needs a token: nothing is served", nil},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				video := &madeUpVideo{fakeHost: w.host, made: map[string]string{}, early: 200, late: 403}
				log := &liveLog{}
				w.maker = New(video, &http.Client{Transport: w.web}, log)
				c.set(w, video)
				check := &liveCheck{maker: w.maker, video: video, log: log, each: 1}
				err := check.run(t.Context())
				if ends := answer(0, err); !strings.HasPrefix(ends, cmp.Or(c.ends, "status 0")) {
					t.Errorf("the check ends with %q, want %q", ends, c.ends)
				}
				if err == nil { // or nobody looks at the steps
					for _, step := range []string{"controls", "GenerateIT", "att-log"} {
						if why, want := check.failed[step], c.failed[step]; !strings.HasPrefix(why, want) || want == "" && why != "" {
							t.Errorf("%s: %q, want %q", step, why, want)
						}
					}
				}
				for _, line := range append(log.all(), answer(0, err)) {
					if check.mustNotSay(line) {
						t.Errorf("there is a secret in %q", line)
					}
				}
			})
		})
	}
}

// An answer says where the stream is, but a refusal may not. On a slow PC the first try can
// already be one that is refused.
func TestTheLiveVideoFindsItsPlace(t *testing.T) {
	var asked []string
	youTube := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		asked = append(asked, q.Get("sq")+q.Get("pot"))
		if q.Get("pot") == "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("X-Head-Seqnum", "1000")
		io.WriteString(w, "media")
	})
	link, _ := url.Parse("https://r1.example/videoplayback")
	v := &realVideo{link: link, client: httpxtest.NewClient(youTube)}
	for _, token := range []string{"", " token", ""} {
		v.ask(t.Context(), token)
	}
	if want := []string{"0", "0 token", "999 token", "999"}; !slices.Equal(asked, want) {
		t.Errorf("YouTube is asked for %q, want %q", asked, want)
	}
}

// madeUpVideo is a video in the fake world, and the script worker's host, because it has to
// know which tokens are real ones.
type madeUpVideo struct {
	*fakeHost
	made        map[string]string // the tokens, with what they were made from
	issued      time.Time
	early, late int           // the status without a token, while the link is new and later
	down        bool          // the network, when the link is not new any more
	longer      string        // tokens that are made from something with this in it are too long
	refuses     string        // and these are refused
	slow        time.Duration // how long the first answer takes
}

func (v *madeUpVideo) MakeToken(ctx context.Context, p jshost.PageID, integrityToken, binding string) (string, error) {
	from, err := v.fakeHost.MakeToken(ctx, p, integrityToken, binding)
	if err != nil {
		return "", err
	}
	size := 12 + len(binding) + len(integrityToken)*3/4 // as bgutils.ITBytes knows it
	if v.longer != "" && strings.Contains(from, v.longer) {
		size++
	}
	token := base64.URLEncoding.EncodeToString(slices.Concat([]byte{0x32, byte(size)}, []byte(fmt.Sprintf("%*s", size, pageName(p)))))
	v.made[token] = from + " page " + pageName(p)
	return token, nil
}

func (v *madeUpVideo) watch(context.Context) (liveLink, error) {
	v.issued = time.Now()
	return liveLink{binding: "video", kind: youtube.BindingVideoID}, nil
}

func (v *madeUpVideo) solve(context.Context) error { return nil }

func (v *madeUpVideo) ask(_ context.Context, token string) (status int, err error) {
	time.Sleep(v.slow)
	v.slow = 0
	if time.Since(v.issued) < 45*time.Second {
		return v.early, nil
	}
	switch from := v.made[token]; {
	case v.down:
		return 0, errors.New("the network is down")
	case from == "":
		return v.late, nil
	case v.refuses != "" && strings.Contains(from, v.refuses):
		return http.StatusForbidden, nil
	default:
		return http.StatusOK, nil
	}
}
