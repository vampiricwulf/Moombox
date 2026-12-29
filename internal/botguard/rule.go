package botguard

import (
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// This file decides which script may be fetched and run because a page names it. The
// reader (page.go) keeps nobody out: a page embeds attacker-authored text verbatim, such
// as titles and descriptions, and JSON escaping leaves braces, parens and single quotes in
// it intact. So a crafted description can present itself as a challenge, and on a watch
// page it even comes before the genuine one (seen 2026-08-15). Nothing here may be relaxed.
//
// What gets through is a script by Google. A forged challenge that names one fails in it
// (tried 2026-08-24): there is no token then, and no other harm.

// staticScriptPathRe is the shape a genuine interpreter path takes: an
// unreserved-character path ending in .js (observed
// /js/th/qtyJVB4UpQW6ehm0Eb6anVy7Y_bU8GitWVbp9gjCikM.js). Percent-encoding is
// excluded deliberately — see the call site — as are query and fragment
// markers, which cannot appear in a path this alphabet allows.
var staticScriptPathRe = regexp.MustCompile(`^/[A-Za-z0-9._~/-]+\.[Jj][Ss]$`)

// allowedInterpreterHosts gates which hosts may serve a BotGuard interpreter
// referenced by a page-sourced challenge. The script worker executes what is
// fetched, so a challenge is only accepted when its interpreter lives on a
// Google-owned host.
//
// EXACT hosts only — never suffix matches, never patterns. An adversarial
// review (2026-08-15) defeated both weaker forms:
//
//   - Suffix matching `.googleapis.com` / `.google.com` re-admits the very
//     user-content class it is meant to exclude: storage.googleapis.com and
//     firebasestorage.googleapis.com serve anyone's uploaded bucket objects,
//     and sites/script/drive.google.com host third-party content. Registering
//     a bucket and pointing a video description at it reached code execution
//     end-to-end.
//   - A "regional Google" pattern (^google\.[a-z]{2,3}(\.[a-z]{2})?$) matches
//     SHAPE, not ownership: google.com.se is a live third-party site, as are
//     google.co.nl and google.org.ru. Anyone can register one.
//
// So the rule is membership in this list and nothing else. Regional Google
// domains are unsupported: the interpreter is served from a global host
// (observed: www.google.com), and a genuinely-Google host missing here fails
// closed — the challenge is dropped and the rejected host is named in the
// reason string (atnBadInterpHost) so it can be added deliberately rather
// than guessed at by a pattern.
var allowedInterpreterHosts = []string{
	"www.google.com",
	"google.com",
	"www.gstatic.com",
	"ssl.gstatic.com",
	"gstatic.com",
	"s.ytimg.com",
	"www.youtube.com",
	"youtube.com",
}

// hostNameRe is what a host has to look like to be compared with the list, and to be named
// when it is refused. A page can have any text in the place of a host, and that must not
// get into the log.
var hostNameRe = regexp.MustCompile(`^[A-Za-z0-9.-]{1,100}$`)

// checkedChallenge is a challenge that canonicalizeChallenge has let through.
type checkedChallenge struct {
	program, globalName string
	interpreter         string // the script's address, "//host/path" as YouTube has it
}

// canonical is the challenge as compact JSON, in YouTube's own form.
func (c checkedChallenge) canonical() string {
	// Text always becomes JSON, so there is no error to look at.
	out, _ := json.Marshal(map[string]any{
		"program":    c.program,
		"globalName": c.globalName,
		"interpreterUrl": map[string]string{
			"privateDoNotAccessOrElseTrustedResourceUrlWrappedValue": c.interpreter,
		},
	})
	return string(out)
}

// canonicalizeChallenge validates a page-sourced challenge and REBUILDS it
// from only the fields that are needed, rather than forwarding the
// attacker-adjacent original.
//
// Rebuilding is the point. Forwarding the raw object would make the gate's
// guarantee false wherever another parser reads it again: Go's encoding/json
// matches a struct's field names case-insensitively and lets the LAST match
// win, so with a decoy `PRIVATEDONOTACCESS…` key placed after the real one it
// validates www.google.com while a JSON.parse (case-sensitive, also last-wins)
// reads a different host from the same bytes. Every such parser differential —
// and any extra key, including an inline interpreterJavascript riding
// alongside a valid URL — disappears when nothing is handed on but the three
// fields that were read here.
//
// Keys are looked up EXACTLY (case-sensitively) via a RawMessage map, so a
// case-variant decoy is ignored rather than preferred.
//
// The interpreter has to be a URL. A challenge carrying inline
// interpreterJavascript instead is REFUSED rather than honoured: bgutils-js
// treats the two fields as interchangeable, but inline script from HTML we
// scraped would be executed with no origin to check at all.
func canonicalizeChallenge(raw json.RawMessage) (checked checkedChallenge, reason string) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil { // nil: it is null
		return checkedChallenge{}, atnChallengeShape
	}

	var program, globalName string
	if json.Unmarshal(fields["program"], &program) != nil || program == "" {
		return checkedChallenge{}, atnNoProgram
	}
	// globalName is optional in bgutils-js's type; absence is not fatal here.
	_ = json.Unmarshal(fields["globalName"], &globalName)

	rawURL, ok := fields["interpreterUrl"]
	if !ok {
		return checkedChallenge{}, atnNoInterpURL
	}
	var urlFields map[string]json.RawMessage
	if json.Unmarshal(rawURL, &urlFields) != nil {
		return checkedChallenge{}, atnInterpURLShape
	}
	var value string
	if json.Unmarshal(urlFields["privateDoNotAccessOrElseTrustedResourceUrlWrappedValue"], &value) != nil || value == "" {
		return checkedChallenge{}, atnNoInterpURL
	}
	// YouTube ships this protocol-relative ("//host/path"); it is fetched with
	// "https:" before it, so parse it the same way.
	u, err := url.Parse("https:" + value)
	if err != nil || u.Hostname() == "" {
		return checkedChallenge{}, atnBadInterpHost
	}
	if u.User != nil {
		// Userinfo means the authority's host is not what a careless reader
		// sees; refuse rather than reason about it.
		return checkedChallenge{}, atnBadInterpHost + ": userinfo present"
	}
	// Look at the host BEFORE it is in lower case: ToLower makes an ASCII i of
	// a capital I with a dot (U+0130), so s.ytİmg.com would pass for
	// s.ytimg.com. But the DNS knows it as s.xn--ytimg-9fd.com, and that is
	// where the script would come from.
	host := strings.TrimSuffix(u.Hostname(), ".")
	if !hostNameRe.MatchString(host) {
		return checkedChallenge{}, atnBadInterpHost
	}
	host = strings.ToLower(host)
	if !slices.Contains(allowedInterpreterHosts, host) {
		return checkedChallenge{}, atnBadInterpHost + ": " + host
	}
	// An allowlisted host is NOT the same as Google-authored bytes. www.google.com
	// serves JSONP endpoints that reflect an attacker-supplied callback back at
	// HTTP 200 — e.g. /complete/search?client=firefox&jsonp=<payload> — and what
	// is fetched gets executed. That reached RCE through a fully "valid"
	// allowlisted host with no redirect involved (adversarial review, round 2,
	// 2026-08-15).
	//
	// The genuine interpreter is a static TrustedResourceUrl: a bare .js path
	// with no query and no fragment (observed //www.google.com/js/th/<hash>.js).
	// Requiring exactly that shape removes every reflection endpoint on the
	// allowlisted hosts, since reflection needs a query to reflect.
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return checkedChallenge{}, atnBadInterpPath + ": carries a query or fragment"
	}
	// Validate the RAW (still-encoded) path, not the decoded one. Go decodes
	// %3F into u.Path while others keep it encoded, so a URL like
	// /complete/search%3Fjsonp=<payload>.js reads as a query-less .js path here
	// and as a literal-percent path there. That particular URL 404s at Google
	// (2026-08-15), which is the only reason it is not exploitable — safety
	// should not rest on the origin's decoding behaviour, so the allowed
	// alphabet simply excludes '%' (adversarial review round 3).
	if !staticScriptPathRe.MatchString(u.EscapedPath()) {
		return checkedChallenge{}, atnBadInterpPath
	}
	return checkedChallenge{program, globalName, value}, atnOK
}

// playerURL returns the address of the player that a page names, or "" if that is no
// address. The player is a script that is fetched and run, too, so whatever host the page
// may state, it comes from YouTube's. internal/youtube has the same rule for the pages that
// it reads (onYouTubeHost); it imports this package, so it cannot be asked.
func playerURL(stated string) string {
	u, err := url.Parse(stated)
	if err != nil || !strings.HasPrefix(u.Path, "/") {
		return ""
	}
	u.Scheme, u.Host, u.User = "https", "www.youtube.com", nil
	return u.String()
}
