package potoken

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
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
//	bash .github/scripts/live-tests.sh --video <ID of a video that is live> tokens
//
// YouTube serves any link at first, and looks at its token when the link is about 45 s old.
// So all tokens are tried on one link that is older than that. No token at all and a damaged
// one are tried as well, and YouTube has to refuse both. If it does not, the link needs no
// token, and then this proves nothing.
//
// It is signed out, because YouTube wants no token from an account with Premium.
//
// Every token has a BotGuard run of its own, and all of them come from one homepage. So it
// also shows whether att/log takes the challenge on a homepage more than once. The maker
// relies on that for two hours, the time for which it uses a homepage. With
// MOOMBOX_LIVE_TOKENS_AGE=60,115 there are two more rounds, when the homepage is 60 and 115
// minutes old: as many new tokens from the old homepage, tried on a new link.
//
// YouTube blocks whoever asks too much. With two tokens by each route this makes 22
// requests: one each for the homepage, Google's script, the watch page and the player, four
// for integrity tokens, and 14 for small pieces of one stream. Every further round makes 19,
// because it needs no homepage, script or player. Leave ten minutes between two runs, and
// make few of them: five within an hour are too many, and the next one gets status 429.
//
// It prints counts, sizes, routes, times and fixed texts, and never what is on a page, a
// token or an address.
func TestLiveTokensAreAccepted(t *testing.T) {
	id := utils.ExtractVideoID(os.Getenv("MOOMBOX_LIVE_TOKENS_VIDEO"))
	if id == "" {
		t.Skip("MOOMBOX_LIVE_TOKENS_VIDEO does not name a video that is live")
	}
	each := 2
	if text := os.Getenv("MOOMBOX_LIVE_TOKENS"); text != "" {
		var err error
		if each, err = strconv.Atoi(text); err != nil || each < 1 {
			t.Fatal("MOOMBOX_LIVE_TOKENS is not the number of tokens for each route")
		}
	}
	ages, err := liveAges(os.Getenv("MOOMBOX_LIVE_TOKENS_AGE"))
	if err != nil {
		t.Fatal(err)
	}
	// go test does not say why it ends a test. So this one ends itself before that, and does
	// not even begin if there is too little time for the last round.
	limit := ages[len(ages)-1] + 9*time.Minute
	if end, ok := t.Deadline(); ok && time.Until(end) < limit {
		t.Fatalf("go test gives it too little time: it needs -timeout %v", limit+time.Minute)
	}
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()

	log := &liveLog{}
	host := jshost.New(jshost.Options{Exe: jshost.SelfPath, Args: []string{wire.Arg, wire.Protocol}, Idle: 5 * time.Minute, Logger: log})
	defer host.Close()
	maker := New(host, &http.Client{}, log)
	c := &liveCheck{maker: maker, video: &realVideo{id: id, host: host, fetch: maker.fetch, client: &http.Client{}}, log: log, each: each}
	c.report(t, c.round(ctx, ages[0])) // if this one ends early, there is no homepage to wait for
	for _, age := range ages[1:] {
		t.Run(fmt.Sprintf("%d min", age/time.Minute), func(t *testing.T) { c.report(t, c.round(ctx, age)) })
	}
}

// liveAges reads MOOMBOX_LIVE_TOKENS_AGE: how old the homepage has to be for each round after
// the first one, in minutes. The first one begins at once.
func liveAges(text string) ([]time.Duration, error) {
	ages := []time.Duration{0}
	if text == "" {
		return ages, nil
	}
	for word := range strings.SplitSeq(text, ",") {
		minutes, err := strconv.Atoi(strings.TrimSpace(word))
		age := time.Duration(minutes) * time.Minute
		if err != nil || age <= ages[len(ages)-1] || age >= dataTime {
			return nil, fmt.Errorf("MOOMBOX_LIVE_TOKENS_AGE is not a list like 60,115: minutes, each more than the one before, and less than %.0f, when the maker loads a new homepage", dataTime.Minutes())
		}
		ages = append(ages, age)
	}
	return ages, nil
}

// liveCheck makes tokens by both routes and has YouTube look at them.
type liveCheck struct {
	maker *Maker
	video liveVideo
	log   *liveLog
	each  int // how many tokens by each route

	page    *homepage         // which all tokens have to come from; nil before the first one
	secrets []string          // what must not be in any text
	failed  map[string]string // why, by step: "controls" or a route. For the last round only.
}

// liveVideo is a video that is live now.
type liveVideo interface {
	// watch reads the watch page, which has a link that is new.
	watch(ctx context.Context) (liveLink, error)
	// solve makes the link usable, for which it takes the script worker. It returns whose
	// solver did it.
	solve(ctx context.Context) (by string, err error)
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

	betweenPasses   = 20 * time.Second
	betweenRequests = 250 * time.Millisecond
)

// liveTry is one token, or what stands in the place of one, and what YouTube said to it.
type liveTry struct {
	step  string // "controls" or a route
	name  string
	token string
	want  int
	got   []int // by pass; 0 for no answer
}

// round has YouTube look at new tokens, which are made when the homepage is dataAge old. An
// error is for a step without which the round cannot go on. Whatever else fails is in
// c.failed afterwards.
func (c *liveCheck) round(ctx context.Context, dataAge time.Duration) error {
	c.failed = map[string]string{}
	if c.page != nil {
		if err := pause(ctx, dataAge-c.maker.age(c.page.loaded)); err != nil {
			return err
		}
	}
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
	by, err := c.video.solve(ctx)
	if err != nil {
		return fmt.Errorf("no link that needs a token: %w", err)
	}
	c.log.add("the link's n is solved by: %s", by)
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

	first := tries[0].token
	tries = append(tries,
		&liveTry{step: "controls", name: "no token", want: http.StatusForbidden},
		&liveTry{step: "controls", name: "a damaged token", token: damaged(first), want: http.StatusForbidden})
	c.secrets = append(c.secrets, damaged(first))
	wait := time.Until(issued.Add(lookedAt))
	for range 2 {
		if err := pause(ctx, wait); err != nil {
			return err
		}
		c.log.add("the link is %d s old", time.Since(issued)/time.Second)
		for _, i := range rand.Perm(len(tries)) {
			status, err := c.video.ask(ctx, tries[i].token)
			if err != nil { // once more: a run is dear, and the network has its moods
				status, _ = c.video.ask(ctx, tries[i].token)
			}
			tries[i].got = append(tries[i].got, status)
			works = works || status == http.StatusOK
			if err := pause(ctx, betweenRequests); err != nil {
				return err
			}
		}
		wait = betweenPasses
	}
	for _, try := range tries {
		c.log.add("%s: %v", try.name, try.got)
	}
	if !works { // so nobody can say whether it is the tokens or the link
		return errors.New("no link that needs a token: nothing is served, and it was too old by then to see whether it works at first")
	}
	c.judge(tries, dataAge)
	return nil
}

// report shows what the round has said, and why it has failed, if it has.
func (c *liveCheck) report(t *testing.T, err error) {
	// The runner shows the last line of whatever has failed. So the reasons come last.
	for _, line := range c.log.take() {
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
}

// makeTokens makes tokens by both routes, each from a BotGuard run of its own and all of them
// from the homepage of the first round. That a route gives none is noted for the route, and
// any other error ends the round.
func (c *liveCheck) makeTokens(ctx context.Context, binding string) (tries []*liveTry, err error) {
	// att/log comes first: that it takes one challenge several times is the harder question.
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
			if c.page == nil {
				c.page = d
			}
			if d != c.page {
				return nil, errors.New("the maker has loaded another homepage, so nothing can be said about the old one")
			}
			if mt.route != r { // the maker has gone on by the other one
				c.failed[step] = fmt.Sprintf("token %d of %d: %s", i+1, c.each, c.log.last("no integrity token by "+string(r)))
				break
			}
			name := fmt.Sprintf("token %d of %d by %s", i+1, c.each, r)
			size := len(strings.TrimRight(mt.integrityToken, "=")) * 3 / 4
			if n, ok := bgutils.ITBytes(token, binding); !ok || n != size {
				c.failed[step] = fmt.Sprintf("%s has the wrong size: %d characters, with an integrity token of %d bytes", name, len(token), size)
				break
			}
			c.log.add("%s: %d characters, integrity token of %d bytes, made in %v", name, len(token), size, took)
			tries = append(tries, &liveTry{step: step, name: name, token: token, want: http.StatusOK})
		}
	}
	c.log.add("all of them come from the same homepage")
	began := time.Now()
	if _, err := c.maker.Mint(ctx, "somebody else", false); err != nil {
		return nil, err
	}
	c.log.add("one more from the page that is there: made in %v", time.Since(began).Round(100*time.Microsecond))
	return tries, nil
}

// judge notes for each step what YouTube's answers mean, the first thing that is wrong.
func (c *liveCheck) judge(tries []*liveTry, dataAge time.Duration) {
	right := map[string]int{}
	for _, try := range tries {
		if !slices.ContainsFunc(try.got, func(status int) bool { return status != try.want }) {
			right[try.step]++
			continue
		}
		if c.failed[try.step] != "" {
			continue
		}
		c.failed[try.step] = fmt.Sprintf("YouTube does not accept %s: %v, want %d each time", try.name, try.got, try.want)
		if try.step == "controls" { // then the others prove nothing either
			c.failed[try.step] = fmt.Sprintf("no link that needs a token: %s gives %v, want %d each time", try.name, try.got, try.want)
		}
	}
	c.log.add("accepted with a homepage %d min old: %d of %d by att/log, %d of %d by GenerateIT; refused, as they have to be: %d of 2",
		dataAge/time.Minute, right["att-log"], c.each, right["GenerateIT"], c.each, right["controls"])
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

// take returns all lines, and none of them stays.
func (l *liveLog) take() (lines []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	lines, l.lines = l.lines, nil
	return lines
}

// last returns the last thing that was said about something, from there on.
func (l *liveLog) last(about string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range slices.Backward(l.lines) {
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

	player  string // the address of the player
	script  []byte // the player itself, once it was needed
	link    *url.URL
	query   url.Values
	segment int // the one to ask for; 0 as long as nobody knows where the stream is
}

func (v *realVideo) watch(ctx context.Context) (link liveLink, err error) {
	page, err := youtube.FetchWatchPage(ctx, v.id, constants.SignedOutYouTubePageCookie)
	if err != nil {
		return link, fmt.Errorf("the watch page did not come: %s", withoutAddress(err))
	}
	return v.read(page)
}

// read takes the link from a watch page. Of the page before nothing stays but the player, if
// that is still the same.
func (v *realVideo) read(page *youtube.WatchPageResult) (link liveLink, err error) {
	v.link, v.segment = nil, 0
	if page.Ytcfg.PlayerURL != v.player {
		v.player, v.script = page.Ytcfg.PlayerURL, nil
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
		case "OK":
			return link, fmt.Errorf("the video has no link for itag 140 among its %d formats", len(formats))
		case "LOGIN_REQUIRED":
			return link, errors.New("YouTube wants a login, or takes us for a bot")
		case "LIVE_STREAM_OFFLINE":
			return link, errors.New("the video is not live")
		default:
			return link, errors.New("YouTube does not play this video")
		}
	}
	v.query = v.link.Query()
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
func withoutAddress(err error) string {
	if status := regexp.MustCompile(`HTTP \d{3}`).FindString(err.Error()); status != "" {
		return status
	}
	return plain(err).Error()
}

func (v *realVideo) solve(ctx context.Context) (by string, err error) {
	n := v.query.Get("n")
	if n == "" {
		return "nobody, there is none", nil
	}
	if v.script == nil {
		if v.script, err = v.fetch(ctx, request{url: v.player, time: 30 * time.Second, size: 20 << 20}); err != nil {
			return "", fmt.Errorf("the player did not come: %w", err)
		}
	}
	for _, by := range []string{wire.ByPort, wire.ByEjs} {
		compiled, err := v.host.PreparePlayer(ctx, by, v.script)
		if err != nil {
			continue
		}
		if err := v.host.LoadPlayer(ctx, by, compiled); err != nil {
			continue
		}
		out, err := v.host.SolvePlayer(ctx, by, nil, []string{n})
		if solved := out.Ns[n]; err == nil && solved != "" && solved != n {
			v.query.Set("n", solved)
			return by, nil
		}
	}
	return "", errors.New("nobody solves today's player; the group cipher says more")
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
		return 0, 0, plain(err)
	}
	req.Header.Set("User-Agent", constants.UserAgents.Web)
	resp, err := v.client.Do(req)
	if err != nil {
		return 0, 0, plain(err)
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
// So every way to fail is tried here, with a made-up YouTube.
func TestTheLiveCheckSaysWhatIsWrong(t *testing.T) {
	withoutToken := map[string]string{"controls": "no link that needs a token: "}
	for name, c := range map[string]struct {
		set    func(w *world, v *madeUpVideo)
		ends   string            // what the error begins with that ends the check
		failed map[string]string // what the reasons begin with, by step
	}{
		"nothing": {func(*world, *madeUpVideo) {}, "", nil},

		"the watch page": {func(_ *world, v *madeUpVideo) { v.watches = errors.New("HTTP 429") }, "no link that needs a token: HTTP 429", nil},
		"the homepage":   {func(w *world, _ *madeUpVideo) { w.web.instead["homepage"] = text("<html>") }, "YouTube's homepage could not be read: it lacks what BotGuard needs: ", nil},
		"BotGuard": {func(w *world, _ *madeUpVideo) {
			w.host.fails["run 1.1"] = wire.NewError(wire.KindTime, "asking BotGuard did not finish")
		}, "BotGuard: asking BotGuard did not finish", nil},
		"both routes":             {func(w *world, _ *madeUpVideo) { w.web.noRoute(status(403)) }, "no integrity token by att/log: status 403; no integrity token by GenerateIT: status 403", nil},
		"the player":              {func(_ *world, v *madeUpVideo) { v.solves = errors.New("nobody solves it") }, "no link that needs a token: nobody solves it", nil},
		"a link that never works": {func(_ *world, v *madeUpVideo) { v.early = 403 }, "no link that needs a token: after ", nil},

		"att/log": {func(w *world, _ *madeUpVideo) { w.web.instead["att/log"] = status(403) }, "",
			map[string]string{"att-log": "token 1 of 3: no integrity token by att/log: status 403"}},
		"att/log, the second time": {func(w *world, _ *madeUpVideo) {
			w.web.instead["att/log"] = func(rw http.ResponseWriter, r *http.Request) {
				w.web.instead["att/log"] = status(403)
				io.WriteString(rw, w.web.usual("att/log", 1, r, w.web.last["att/log"].body))
			}
		}, "", map[string]string{"att-log": "token 2 of 3: no integrity token by att/log: status 403"}},
		"GenerateIT": {func(w *world, _ *madeUpVideo) { w.web.instead["GenerateIT"] = text(`[null,1,1,"x"]`) }, "",
			map[string]string{"GenerateIT": "token 1 of 3: no integrity token by GenerateIT: the answer has none"}},
		"a token of another size": {func(_ *world, v *madeUpVideo) { v.longer = "att/log" }, "",
			map[string]string{"att-log": "token 1 of 3 by att/log has the wrong size: "}},
		"YouTube refuses one of them": {func(_ *world, v *madeUpVideo) { v.refuses = "page 1.2" }, "",
			map[string]string{"att-log": "YouTube does not accept token 2 of 3 by att/log: [403 403]"}},
		"YouTube refuses a route": {func(_ *world, v *madeUpVideo) { v.refuses = "GenerateIT" }, "",
			map[string]string{"GenerateIT": "YouTube does not accept token 1 of 3 by GenerateIT: [403 403]"}},
		"YouTube refuses a route, but not at once": {func(_ *world, v *madeUpVideo) { v.refuses, v.from = "att/log", time.Minute }, "",
			map[string]string{"att-log": "YouTube does not accept token 1 of 3 by att/log: [200 403]"}},
		"YouTube refuses all": {func(_ *world, v *madeUpVideo) { v.refuses = "token" }, "", map[string]string{
			"att-log": "YouTube does not accept token 1 of 3 by att/log: [403 403]", "GenerateIT": "YouTube does not accept token 1 of 3 by GenerateIT: [403 403]"}},
		"a slow PC": {func(w *world, _ *madeUpVideo) { w.host.takes["run"] = 9 * time.Second }, "", nil},
		"a slow PC, and YouTube refuses all": {func(w *world, v *madeUpVideo) {
			w.host.takes["run"], v.refuses = 9*time.Second, "token"
		}, "no link that needs a token: nothing is served, and it was too old by then to see whether it works at first", nil},
		"YouTube takes its time at first": {func(_ *world, v *madeUpVideo) { v.slow = 45 * time.Second }, "", nil},
		"a link without a token":          {func(_ *world, v *madeUpVideo) { v.late = 200 }, "", withoutToken},
		"no answer without one":           {func(_ *world, v *madeUpVideo) { v.late = 0 }, "", withoutToken},
	} {
		t.Run(name, func(t *testing.T) {
			inWorld(t, func(t *testing.T, w *world) {
				video := &madeUpVideo{fakeHost: w.host, made: map[string]string{}, early: 200, late: 403}
				log := &liveLog{}
				w.maker = New(video, &http.Client{Transport: w.web}, log)
				c.set(w, video)
				check := &liveCheck{maker: w.maker, video: video, log: log, each: 3}
				check.wantRound(t, 0, c.ends, c.failed)
			})
		})
	}
}

// wantRound does a round and checks how it ends. ends and the reasons in failed are what the
// texts have to begin with.
func (c *liveCheck) wantRound(t *testing.T, dataAge time.Duration, ends string, failed map[string]string) {
	t.Helper()
	err := c.round(t.Context(), dataAge)
	if got := answer(0, err); !strings.HasPrefix(got, cmp.Or(ends, "status 0")) {
		t.Errorf("the round ends with %q, want %q", got, ends)
	}
	for step, why := range c.failed {
		if want := failed[step]; want == "" || !strings.HasPrefix(why, want) {
			t.Errorf("%s: %q, want %q", step, why, want)
		}
	}
	if len(c.failed) != len(failed) {
		t.Errorf("%d steps have failed, want %d: %q", len(c.failed), len(failed), c.failed)
	}
	lines := c.log.take()
	result := fmt.Sprintf("accepted with a homepage %.0f min old: ", dataAge.Minutes())
	if err == nil && !strings.HasPrefix(lines[len(lines)-1], result) {
		t.Errorf("the last line is %q, want %q", lines[len(lines)-1], result)
	}
	for _, line := range slices.Concat(lines, slices.Collect(maps.Values(c.failed)), []string{answer(0, err)}) {
		if c.mustNotSay(line) {
			t.Errorf("there is a secret in %q", line)
		}
		if _, age, ok := strings.Cut(line, "dataAge="); ok {
			age, _, _ = strings.Cut(age, " ")
			if age, err := time.ParseDuration(age); err != nil || age < dataAge || age > dataAge+time.Minute {
				t.Errorf("a token is made when the homepage is %v old, want %v", age, dataAge)
			}
		}
	}
}

// In a later round only the homepage is old. What is wrong then is said of that round, and
// the one after it still has its turn.
func TestTheLiveCheckWithAnOldHomepage(t *testing.T) {
	inWorld(t, func(t *testing.T, w *world) {
		video, log := &madeUpVideo{fakeHost: w.host, made: map[string]string{}, early: 200, late: 403}, &liveLog{}
		clock := w.maker.now // which sleep puts forward
		w.maker = New(video, &http.Client{Transport: w.web}, log)
		w.maker.now = clock
		check := &liveCheck{maker: w.maker, video: video, log: log, each: 2}

		check.wantRound(t, 0, "", nil)
		w.wantWeb(t, "at first", "homepage", "interpreter", "att/log", "att/log", "GenerateIT", "GenerateIT")

		w.host.workerEnds() // as it does when it has nothing to do
		w.web.instead["att/log"] = status(400)
		check.wantRound(t, time.Hour, "", map[string]string{"att-log": "token 1 of 2: no integrity token by att/log: status 400"})
		w.wantWeb(t, "after an hour", "att/log", "GenerateIT", "GenerateIT", "GenerateIT")

		delete(w.web.instead, "att/log")
		video.refuses = "att/log"
		check.wantRound(t, 115*time.Minute, "", map[string]string{"att-log": "YouTube does not accept token 1 of 2 by att/log: [403 403]"})
		w.wantWeb(t, "after 115 minutes", "att/log", "att/log", "GenerateIT", "GenerateIT")

		w.sleep(time.Hour)
		if err := check.round(t.Context(), 118*time.Minute); err == nil || !strings.HasPrefix(err.Error(), "the maker has loaded another homepage") {
			t.Errorf("when the PC has slept too long, the round ends with %v", err)
		}
	})
}

func TestLiveAges(t *testing.T) {
	for text, want := range map[string]string{
		"": "[0s]", "60": "[0s 1h0m0s]", "60, 115": "[0s 1h0m0s 1h55m0s]", "119": "[0s 1h59m0s]",
		"0,60": "", "60,60": "", "115,60": "", "-5": "", "120": "", "60,": "", "1h": "",
	} {
		ages, err := liveAges(text)
		if want == "" && err == nil || want != "" && fmt.Sprint(ages) != want {
			t.Errorf("%q gives %v, %v, want %s", text, ages, err, cmp.Or(want, "an error"))
		}
	}
}

// An answer says where the stream is, but a refusal may not. When the tokens take long, the
// first try can already be one that is refused. And for the next watch page all begins anew,
// because the stream has gone on.
func TestTheLiveVideoFindsItsPlace(t *testing.T) {
	var asked []string
	newest := 1000
	youTube := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		asked = append(asked, q.Get("link")+q.Get("sq")+q.Get("pot"))
		switch q.Get("pot") {
		case " good":
			w.Header().Set("X-Head-Seqnum", strconv.Itoa(newest))
			io.WriteString(w, "media")
		case " empty":
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	})
	v := &realVideo{client: httpxtest.NewClient(youTube)}
	read := func(player string, links ...string) error {
		formats := []any{map[string]any{"itag": 137.0, "url": "https://r1.example/another"}}
		for _, link := range links {
			formats = append(formats, map[string]any{"itag": 140.0, "url": "https://r1.example/videoplayback?link=" + link})
		}
		_, err := v.read(&youtube.WatchPageResult{
			PlayerResponse: map[string]any{"streamingData": map[string]any{"adaptiveFormats": formats}},
			Ytcfg:          &youtube.YtcfgData{PlayerURL: player},
		})
		return err
	}
	if err := read("one player"); err == nil {
		t.Error("a watch page without a link gives no error")
	}
	if err := read("one player", ""); err != nil {
		t.Fatal(err)
	}
	v.script = []byte("one player")
	for _, try := range []struct {
		token string
		want  int
	}{{"", 403}, {" bad", 403}, {" good", 200}, {"", 403}, {" good", 200}} {
		if status, err := v.ask(t.Context(), try.token); err != nil || status != try.want {
			t.Errorf("with the token %q: %d, %v, want %d", try.token, status, err, try.want)
		}
	}
	if want := []string{"0", "0 bad", "0 good", "999 good", "999", "999 good"}; !slices.Equal(asked, want) {
		t.Errorf("YouTube is asked for %q, want %q", asked, want)
	}
	if status, err := v.ask(t.Context(), " empty"); err == nil || status == http.StatusOK {
		t.Errorf("a 200 with nothing in it counts as %d, %v", status, err)
	}

	asked, newest = nil, 2000
	if err := read("one player", "next "); err != nil || v.script == nil {
		t.Errorf("with the next watch page: %v, and the player is %q", err, v.script)
	}
	v.ask(t.Context(), " good")
	if want := []string{"next 0 good", "next 1999 good"}; !slices.Equal(asked, want) {
		t.Errorf("with the next watch page YouTube is asked for %q, want %q", asked, want)
	}
	if err := read("another player"); err == nil || v.script != nil {
		t.Errorf("with a watch page without a link: %v, and the player is still %q", err, v.script)
	}
}

// madeUpVideo is a video in the fake world, and the script worker's host, because it has to
// know which tokens are real ones.
type madeUpVideo struct {
	*fakeHost
	made            map[string]string // the tokens, with what they were made from
	issued          time.Time
	watches, solves error
	early, late     int           // the status without a token, while the link is new and later
	longer          string        // tokens that are made from something with this in it are too long
	refuses         string        // and these are refused
	from            time.Duration // when the link is this old
	slow            time.Duration // how long the first answer takes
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
	return liveLink{binding: "video", kind: youtube.BindingVideoID}, v.watches
}

func (v *madeUpVideo) solve(context.Context) (by string, err error) { return "nobody", v.solves }

func (v *madeUpVideo) ask(_ context.Context, token string) (status int, err error) {
	time.Sleep(v.slow)
	v.slow = 0
	if time.Since(v.issued) < 45*time.Second {
		return v.early, nil
	}
	switch from := v.made[token]; {
	case from == "":
		return v.late, nil
	case v.refuses != "" && strings.Contains(from, v.refuses) && time.Since(v.issued) >= v.from:
		return http.StatusForbidden, nil
	default:
		return http.StatusOK, nil
	}
}
