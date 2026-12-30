// Package botguard reads what YouTube's pages have for BotGuard, the check by Google that
// comes before every token, and decides which script may be fetched and run for it.
//
// A page has the visitor data and a challenge in it, and neither may get into the log. So
// no error and no reason that this package gives quotes anything of a page, with one
// exception: the name of a refused script host (hostNameRe), because somebody has to see
// it if Google moves the script.
package botguard

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/vampiricwulf/Moombox/internal/utils"
)

// Page is what YouTube's homepage has for making tokens. YouTube ties the challenge to
// the session of the page that it is on (EVENT_ID in Ytcfg) and refuses tokens that come
// from a mixture, so all of this has to be used together.
type Page struct {
	// Ytcfg has the page's settings, as YouTube wrote them. It is a part of what
	// ParsePage was given, not a copy: that stays in memory as long as this does, and
	// nobody may write to it.
	Ytcfg json.RawMessage

	Program    string // for the interpreter, which is Google's script
	GlobalName string // the global variable that the interpreter makes

	// InterpreterURL is "https://...", already checked (rule.go). The check is good for
	// this address only: whoever fetches it must not follow a redirect.
	InterpreterURL string

	Challenge string // the page's own challenge, for att/log; "" when the page has none
	PlayerURL string // absolute, from ytcfg's PLAYER_JS_URL; "" when the page names none

	// From Ytcfg too, and also "" when the page has none.
	VisitorData, ClientVersion, HL, GL string
}

var (
	// ytcfgAnchors finds the calls that hand over settings in one object. The page sets
	// some by their names as well, which is of no use here.
	ytcfgAnchors = []*regexp.Regexp{regexp.MustCompile(`ytcfg\.set\(\s*\{`)}

	// ytAtNOpenRe locates the opening of a window.ytAtN(...) call. Only the
	// call prefix is matched here; the object literal's extent is found by
	// scanning balanced braces (utils.ScanBalancedJSONObject) rather than by a
	// non-greedy regex. moonarchive's INITIAL_ATTESTATION_PATTERN uses the
	// regex form, but a `})` sequence anywhere inside the opaque challenge
	// payload truncates that match into an unbalanced fragment, which then
	// fails to parse and is indistinguishable from "page had no challenge".
	ytAtNOpenRe = regexp.MustCompile(`window\.ytAtN\(\s*\{`)

	// globalNameRe is the shape of a global variable's name.
	globalNameRe = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]{0,63}$`)
)

// Attestation-challenge extraction outcomes. Every failure mode is distinct so
// a silently-disabled feature is never mistaken for "YouTube sent no
// challenge": they are there to diagnose 403s, which a single catch-all reason
// would defeat.
const (
	atnOK             = "ok"
	atnNoCall         = "no ytAtN call on page"
	atnUnbalanced     = "ytAtN argument never closes"
	atnTooLong        = "ytAtN argument is too long"
	atnNoRoom         = "ytAtN argument not read, the calls before it were too long"
	atnJSConvert      = "JS-to-JSON conversion failed"
	atnOuterParse     = "outer object is not JSON"
	atnNoRKey         = "no R key"
	atnRParse         = "R payload is not JSON"
	atnNoChallenge    = "no bgChallenge in R payload"
	atnChallengeShape = "bgChallenge is not an object"
	atnNoProgram      = "bgChallenge has no program"
	atnNoGlobalName   = "bgChallenge has no usable globalName"
	atnNoInterpURL    = "bgChallenge has no interpreterUrl (inline interpreterJavascript is refused from page-sourced challenges)"
	atnInterpURLShape = "bgChallenge interpreterUrl is not an object"
	atnBadInterpHost  = "bgChallenge interpreter host not allowed"
	atnBadInterpPath  = "bgChallenge interpreter URL is not a static script"
)

// ParsePage reads YouTube's homepage. A page without settings, or without a challenge
// that BotGuard can be given, is an error.
func ParsePage(html []byte) (Page, error) {
	var settings map[string]json.RawMessage
	ytcfg, ok := utils.FindJSONObjectCandidate(html, ytcfgAnchors, func(obj []byte) bool {
		return json.Unmarshal(obj, &settings) == nil && len(settings) > 0
	})
	if !ok {
		return Page{}, errors.New("no ytcfg on page")
	}
	setting := func(name string) (value string) {
		_ = json.Unmarshal(settings[name], &value) // or it stays ""
		return value
	}

	found, reason := readAttestation(html)
	if reason != atnOK {
		return Page{}, errors.New(reason)
	}
	checked, reason := canonicalizeChallenge(found.bgChallenge)
	if reason != atnOK {
		return Page{}, errors.New(reason)
	}
	// The interpreter makes a global variable of this name, and BotGuard is started
	// through that.
	if name := checked.globalName; !globalNameRe.MatchString(name) || name == "__proto__" {
		return Page{}, errors.New(atnNoGlobalName)
	}
	return Page{
		Ytcfg:          ytcfg,
		Program:        checked.program,
		GlobalName:     checked.globalName,
		InterpreterURL: "https:" + checked.interpreter,
		Challenge:      found.own,
		PlayerURL:      playerURL(setting("PLAYER_JS_URL")),
		VisitorData:    setting("VISITOR_DATA"),
		ClientVersion:  setting("INNERTUBE_CLIENT_VERSION"),
		HL:             setting("HL"),
		GL:             setting("GL"),
	}, nil
}

// ChallengeFromPage pulls the BotGuard bgChallenge out of a page's
// window.ytAtN(...) blob. Returns compact JSON of it, rebuilt by
// canonicalizeChallenge, and "ok"; or "" and the reason on any miss or parse
// failure. Absence is a normal result, never an error: for a watch page the
// challenge is diagnostic only (youtube.WatchPageResult).
func ChallengeFromPage(html []byte) (canonical, reason string) {
	found, reason := readAttestation(html)
	if reason != atnOK {
		return "", reason
	}
	checked, reason := canonicalizeChallenge(found.bgChallenge)
	if reason != atnOK {
		return "", reason
	}
	return checked.canonical(), atnOK
}

// maxCalls is how many calls of ytAtN on a page are looked at, and maxCallBytes is how long
// their objects may be, all together, to be read. YouTube has one call, of about 40 KB. But
// somebody can put hundreds into a description. One that never ends is searched to the end
// of the page. And if the description is on the page twice, one can begin in the first copy
// and end in the second. To read a megabyte takes up to half a second, or more if it is one
// long number (utils.JSLiteralToJSON). maxCallBytes keeps that to a fraction of a second
// too.
const (
	maxCalls     = 10
	maxCallBytes = 256 << 10
)

// attestation is what a page hands to ytAtN under the name R.
type attestation struct {
	own         string          // the page's own challenge
	bgChallenge json.RawMessage // BotGuard's, which canonicalizeChallenge has yet to judge
}

// readAttestation returns what a page hands to ytAtN, and atnOK or the reason why there
// is nothing.
//
// Text of others on the page, such as a title, can look like such a call. One that makes
// no sense is passed over, because it would hide the page's own behind it. But the first
// that has a bgChallenge is taken for the page's, and if that one is refused later, no
// other is tried: on the homepage YouTube's own call comes before the text of others
// (seen 2026-08-24), so what comes after it is hardly YouTube's.
func readAttestation(html []byte) (found attestation, reason string) {
	reason = atnNoCall
	room := maxCallBytes
	for _, loc := range ytAtNOpenRe.FindAllIndex(html, maxCalls) {
		// The regex ends on the literal '{'; rescan from there so the object's
		// true extent comes from brace balancing, not from the first `})`.
		obj, ok := utils.ScanBalancedJSONObject(html[loc[1]-1:])
		switch {
		case !ok:
			reason = atnUnbalanced
			continue
		case len(obj) > maxCallBytes:
			reason = atnTooLong
			continue
		case len(obj) > room:
			reason = atnNoRoom
			continue
		}
		room -= len(obj)
		if found, reason = readCall(obj); reason == atnOK {
			break
		}
	}
	return found, reason
}

// readCall reads the object that one call hands to ytAtN. It is a JS object literal
// whose "R" key holds a JSON string, or the object itself on some pages; inside that are
// the two challenges.
func readCall(obj []byte) (attestation, string) {
	// One small copy: the ytAtN literal is kilobytes, and the converter takes a
	// string. It leaves text alone that looks like code, unlike the function of
	// yt-dlp's that it is made from: BotGuard has to get its program and the
	// challenge as YouTube wrote them.
	jsonStr, err := utils.JSLiteralToJSON(string(obj))
	if err != nil {
		return attestation{}, atnJSConvert
	}
	var outer map[string]json.RawMessage
	if json.Unmarshal([]byte(jsonStr), &outer) != nil {
		return attestation{}, atnOuterParse
	}
	payload, ok := outer["R"]
	if !ok {
		return attestation{}, atnNoRKey
	}
	var text string
	if json.Unmarshal(payload, &text) == nil {
		payload = json.RawMessage(text)
	}
	var r map[string]json.RawMessage
	if json.Unmarshal(payload, &r) != nil {
		return attestation{}, atnRParse
	}
	found := attestation{bgChallenge: r["bgChallenge"]}
	if len(found.bgChallenge) == 0 {
		return attestation{}, atnNoChallenge
	}
	_ = json.Unmarshal(r["challenge"], &found.own) // or it stays ""
	// YouTube can have escaped the & in it once more than JSON needs.
	found.own = strings.ReplaceAll(found.own, `\u0026`, "&")
	return found, atnOK
}
