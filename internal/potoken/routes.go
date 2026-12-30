package potoken

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"time"
)

// route is a way from BotGuard's answer to an integrity token. Each wants an answer of its
// own, and so a page of its own. YouTube accepts the tokens of both, and there are two so
// that Moombox goes on working when one of them is closed.
type route string

const (
	generateIT route = "GenerateIT" // Google's service, the current one at first
	attLog     route = "att/log"    // YouTube's, which its own page uses
)

const (
	generateITURL = "https://jnn-pa.googleapis.com/$rpc/google.internal.waa.v1.Waa/GenerateIT"
	generateITKey = "AIzaSyDyT5W0Jh49F30Pqqtyfdf7pDLFKLJoAnw" // public, bgutils-js has it too
	requestKey    = "O43z0dpjhgX20SCx4KAo"                    // YouTube's name at that service

	attLogURL  = "https://www.youtube.com/youtubei/v1/att/log?prettyPrint=false"
	engagement = "ENGAGEMENT_TYPE_INTEGRITY_GENERATION"

	exchangeTime = 10 * time.Second
	exchangeSize = 1 << 20
)

func (r route) other() route {
	if r == attLog {
		return generateIT
	}
	return attLog
}

// routeError says that a route gave no integrity token.
type routeError struct {
	route route
	why   error
}

func (e *routeError) Error() string {
	return fmt.Sprintf("no integrity token by %s: %v", e.route, e.why)
}

// Unwrap lets others see whether the connection has failed, which is how a download tells an
// outage from an answer (httpx.Plain).
func (e *routeError) Unwrap() error { return e.why }

// origin is where a token comes from.
type origin struct {
	route route // by which its integrity token came
	made  time.Time
}

// remembered is how long the maker knows where a token comes from. Others keep tokens for up
// to six hours before they go into a link, and a refusal there counts for five minutes. The
// rest is for what comes in between.
const remembered = 6*time.Hour + 15*time.Minute

// remember notes where a token comes from, and forgets those that nobody can report any
// more. The caller holds m.mu.
func (m *Maker) remember(token string, r route) {
	maps.DeleteFunc(m.tokens, func(_ string, o origin) bool { return m.age(o.made) > remembered })
	m.tokens[token] = origin{r, m.now()}
}

// speaksAgainstRoute reports whether a link that was refused just now speaks against the
// current route. YouTube may have closed that, and then many links are refused one after the
// other. The first of them has to lead to the other route, and none of the rest may lead
// back. So what counts is the token that the link carried:
//
//   - It came by the current route. One by the other route says nothing about this one,
//     however late its link is refused, and GenerateIT also makes tokens when it only stands
//     in for att/log. Nor does a token count that the maker does not know. It is from before
//     Moombox was started.
//   - The link is at least 30 s old. YouTube looks at the token when the link is about 45 s
//     old, and from then on with every request. A younger link was refused for something
//     else, and on an older one a new token is judged at once. So is the token of a playlist
//     or a manifest that a setup asks for, however new that is, and there linkSince is the
//     zero time, which was long ago.
//   - The link has had it for 5 minutes at most. After that it had been accepted, and it is
//     the link or the stream that has come to its end. A refused playlist is reported after
//     71 to 76 s, and a whole file, whose next chunk is refused, after two minutes on a slow
//     line. A stream that ends or breaks off sooner than that looks the same, and changes the
//     route for nothing: the longer this time, the more often.
//
// YouTube can also refuse all links at once, however old they are. Those that have had their
// token for longer get one more by the closed route then, and that one counts.
//
// The caller holds m.mu.
func (m *Maker) speaksAgainstRoute(token string, since, linkSince time.Time) bool {
	o, known := m.tokens[token]
	return known && o.route == m.route &&
		m.age(linkSince) >= 30*time.Second &&
		m.age(since) <= 5*time.Minute
}

// canTake reports whether a route can be taken with this data. att/log wants YouTube's own
// challenge back, as long as that is good.
func (m *Maker) canTake(r route, d *homepage) bool {
	return r == generateIT || d.Challenge != "" && m.age(d.loaded) <= dataTime
}

// binding is what BotGuard's answer has to be for, nil for nothing.
func (r route) binding(d *homepage) json.RawMessage {
	if r == generateIT {
		return nil
	}
	return toJSON(map[string]string{"c": d.Challenge, "e": engagement})
}

// exchange gets an integrity token for BotGuard's answer. life is how long it is good. Every
// error is a *routeError.
//
// The first route that a mint tries gets at most half of the time that the caller has left,
// unless the other one cannot be taken anyway. If it never answers, the other one still has
// its turn. Otherwise callers with little time would fail one after the other, and none of
// them would find the route that works.
func (m *Maker) exchange(ctx context.Context, r route, first bool, d *homepage, answer string) (token string, life time.Duration, err error) {
	ask, read := askGenerateIT(answer), readGenerateIT
	if r == attLog {
		ask, read = askAttLog(d, answer), readAttLog
	}
	ask.time, ask.size = exchangeTime, exchangeSize
	if end, ok := ctx.Deadline(); ok && first && m.canTake(r.other(), d) {
		ask.time = min(ask.time, time.Until(end)/2)
	}
	body, err := m.fetch(ctx, ask)
	if err != nil {
		return "", 0, &routeError{r, err}
	}
	token, seconds := read(body)
	if token == "" {
		return "", 0, &routeError{r, errors.New("the answer has none")}
	}
	return token, lifetime(seconds), nil
}

func askGenerateIT(answer string) request {
	return request{
		url: generateITURL,
		header: map[string]string{
			"Content-Type":   "application/json+protobuf",
			"X-User-Agent":   "grpc-web-javascript/0.1",
			"X-Goog-Api-Key": generateITKey,
		},
		body: toJSON([]string{requestKey, answer}),
	}
}

// readGenerateIT reads [integrity token, its life in seconds, ...]. When Google does not
// believe the answer, the first one is null, and there is a token further on that YouTube
// does not accept.
func readGenerateIT(body []byte) (token string, seconds json.RawMessage) {
	var fields []json.RawMessage
	if json.Unmarshal(body, &fields) != nil || len(fields) == 0 || json.Unmarshal(fields[0], &token) != nil {
		return "", nil
	}
	if len(fields) > 1 {
		seconds = fields[1]
	}
	return token, seconds
}

func askAttLog(d *homepage, answer string) request {
	return request{
		url: attLogURL,
		header: map[string]string{
			"Content-Type":             "application/json",
			"Origin":                   "https://www.youtube.com",
			"Referer":                  "https://www.youtube.com/",
			"X-Goog-Visitor-Id":        d.VisitorData,
			"X-Youtube-Client-Name":    "1",
			"X-Youtube-Client-Version": d.ClientVersion,
		},
		body: toJSON(map[string]any{
			"context": map[string]any{"client": map[string]string{
				"clientName": "WEB", "clientVersion": d.ClientVersion, "visitorData": d.VisitorData,
				"platform": "DESKTOP", "hl": d.HL, "gl": d.GL,
			}},
			"challenge":            d.Challenge,
			"engagementType":       engagement,
			"webResponse":          answer,
			"returnIntegrityToken": true,
		}),
	}
}

func readAttLog(body []byte) (token string, seconds json.RawMessage) {
	var answer struct {
		IntegrityToken struct {
			IntegrityToken   string          `json:"integrityToken"`
			EstimatedTTLSecs json.RawMessage `json:"estimatedTtlSecs"`
		} `json:"integrityToken"`
	}
	if json.Unmarshal(body, &answer) != nil {
		return "", nil
	}
	return answer.IntegrityToken.IntegrityToken, answer.IntegrityToken.EstimatedTTLSecs
}

// lifetime reads how long an integrity token is good, a number of seconds. When an answer
// does not say it, or says something impossible, that is an hour.
func lifetime(seconds json.RawMessage) time.Duration {
	var n json.Number
	if json.Unmarshal(seconds, &n) == nil {
		if life, err := time.ParseDuration(n.String() + "s"); err == nil && life > 0 {
			return life
		}
	}
	return time.Hour
}

// toJSON is for values that always become JSON: texts, and what is made of them.
func toJSON(v any) []byte {
	text, _ := json.Marshal(v)
	return text
}
