package botguard

import (
	"strings"
	"testing"
)

// challengeWith returns a challenge whose script is at this address.
func challengeWith(address string) string {
	return `{"program":"P","globalName":"g","interpreterUrl":{` +
		`"privateDoNotAccessOrElseTrustedResourceUrlWrappedValue":"` + address + `"}}`
}

// wantFetched checks that the script at this address may be fetched.
func wantFetched(t *testing.T, address string) {
	t.Helper()
	page := []byte(homepage(challengeWith(address)))
	if got, reason := ChallengeFromPage(page); !strings.Contains(got, `"`+address+`"`) || reason != atnOK {
		t.Errorf("%s: ChallengeFromPage gives %q, %q", address, got, reason)
	}
	if got, err := ParsePage(page); err != nil || got.InterpreterURL != "https:"+address {
		t.Errorf("%s: ParsePage gives the address %q, %v", address, got.InterpreterURL, err)
	}
}

// TestAllowedInterpreterHosts pins the EXACT-host rule. Every rejected case
// below was a live bypass proven against a suffix or pattern gate on
// 2026-08-15: storage.googleapis.com serves anyone's uploaded bucket objects,
// sites/script.google.com host third-party content, and google.com.se /
// google.co.nl are registrable third-party domains that merely look Google-ish.
func TestAllowedInterpreterHosts(t *testing.T) {
	for _, h := range []string{
		"www.google.com", "google.com", "www.gstatic.com", "ssl.gstatic.com", "gstatic.com",
		"s.ytimg.com", "www.youtube.com", "youtube.com",
	} {
		wantFetched(t, "//"+h+"/js/th/a.js")
	}
	wantFetched(t, "//WWW.Google.com./js/th/a.js") // the first one, written differently
	for _, h := range []string{
		"storage.googleapis.com",         // anyone's GCS bucket objects
		"firebasestorage.googleapis.com", // anyone's Firebase uploads
		"commondatastorage.googleapis.com",
		"www.googleapis.com",
		"sites.google.com",  // third-party site builder
		"script.google.com", // third-party Apps Script
		"drive.google.com",  // user files
		"google.com.se",     // live third-party domain
		"google.co.nl", "google.org.ru", "google.pp.ru", "google.com.de",
		"google.de", "www.google.co.uk", // regional support intentionally dropped
		"i.ytimg.com", // user-uploaded thumbnails
		"lh3.googleusercontent.com", "yt3.ggpht.com",
		"rr2---sn-x.googlevideo.com",
		"evil.tld", "evilgoogle.com", "google.com.evil.tld", "notgstatic.com",
	} {
		wantRefused(t, "the host "+h, homepage(challengeWith("//"+h+"/js/th/a.js")), atnBadInterpHost+": "+h)
	}
	wantRefused(t, "no host", homepage(challengeWith("///js/th/a.js")), atnBadInterpHost)

	// Userinfo must be refused rather than reasoned about: the authority's
	// real host is not the one a careless reader sees.
	for _, address := range []string{"//www.google.com@evil.tld/p.js", "//evil.tld@www.google.com/js/th/a.js"} {
		wantRefused(t, address, homepage(challengeWith(address)), atnBadInterpHost+": userinfo present")
	}
}

// If Google moves the script, somebody has to see where to, so the reason names a refused
// host. But a page must not be able to write into the log what it likes.
func TestARefusedHostIsNamed(t *testing.T) {
	long := strings.Repeat("a", 96) + ".tld"
	for address, named := range map[string]string{
		"//evil.tld/js/th/a.js":         ": evil.tld",
		"//Evil-1.TLD.:8443/js/th/a.js": ": evil-1.tld",
		"//" + long + "/js/th/a.js":     ": " + long, // 100 characters
		"//a" + long + "/js/th/a.js":    "",
		"//visitor_data/js/th/a.js":     "",
		"//visitor=data/js/th/a.js":     "",
		"//gooğle.com/js/th/a.js":       "",
		"//[::1]/js/th/a.js":            "",
		"//evil .tld/js/th/a.js":        "",
	} {
		wantRefused(t, address, homepage(challengeWith(address)), atnBadInterpHost+named)
	}
}

// The letter in these hosts is a capital I with a dot (U+0130). In lower case it is a
// plain i, and the host looks like one on the list. But it is another one: Go would
// fetch the first script here from s.xn--ytimg-9fd.com.
func TestAHostThatOnlyLooksAllowed(t *testing.T) {
	for _, address := range []string{
		"//s.yt\u0130mg.com/js/th/a.js",
		"//s.yt%C4%B0mg.com/js/th/a.js", // the same letter in an address
		"//www.gstat\u0130c.com/js/th/a.js",
		"//ssl.gstat\u0130c.com/js/th/a.js",
		"//gstat\u0130c.com/js/th/a.js",
	} {
		wantRefused(t, address, homepage(challengeWith(address)), atnBadInterpHost)
	}
}

// TestCanonicalizeChallengeDefeatsParserDifferential pins the rebuild-don't-
// forward rule. Go's encoding/json matches the fields of a struct
// case-insensitively, with the last match winning, and JSON.parse does not. So
// a decoy key placed after the real one makes the two read different hosts out
// of the same bytes. Canonicalization removes the class: nobody sees anything
// but the fields that this package rebuilt.
func TestCanonicalizeChallengeDefeatsParserDifferential(t *testing.T) {
	dirty := `{"program":"AA})BB","globalName":"trayride",` +
		`"interpreterUrl":{"privateDoNotAccessOrElseTrustedResourceUrlWrappedValue":"//www.google.com/js/th/abc.js",` +
		`"PRIVATEDONOTACCESSORELSETRUSTEDRESOURCEURLWRAPPEDVALUE":"//evil.tld/p.js"},` +
		`"InterpreterURL":{"privateDoNotAccessOrElseTrustedResourceUrlWrappedValue":"//evil.tld/p.js"},` +
		`"interpreterJavascript":{"privateDoNotAccessOrElseSafeScriptWrappedValue":"alert(1)"},` +
		`"unexpectedExtra":"dropped"}`
	wantGenuine(t, "a challenge with more in it", homepage(dirty))
}

// TestCanonicalizeChallengeRefusesInlineInterpreter pins the deliberate
// asymmetry with bgutils-js: interpreterJavascript and interpreterUrl are
// interchangeable upstream, but inline script arriving from scraped HTML has
// no origin to check, so a challenge carrying only that is refused.
func TestCanonicalizeChallengeRefusesInlineInterpreter(t *testing.T) {
	inline := `{"program":"P","globalName":"g","interpreterJavascript":{"privateDoNotAccessOrElseSafeScriptWrappedValue":"alert(1)"}}`
	wantRefused(t, "inline script", homepage(inline), atnNoInterpURL)
	wantRefused(t, "inline script and an empty address",
		homepage(strings.Replace(inline, `{"program"`, `{"interpreterUrl":{},"program"`, 1)), atnNoInterpURL)
}

// TestRejectsHostileOrigin pins the gate where it is needed: watch-page HTML
// embeds attacker-authored video metadata verbatim (JSON escaping leaves
// braces, parens and single quotes intact), so a crafted description can
// present itself as a ytAtN challenge. The worker EXECUTES the interpreter
// body that is fetched for it, so a challenge naming a non-Google interpreter
// host must never get out of this package.
func TestRejectsHostileOrigin(t *testing.T) {
	hostile := `window.ytAtN({R:'{\"bgChallenge\":{\"program\":\"P\",\"globalName\":\"g\",` +
		`\"interpreterUrl\":{\"privateDoNotAccessOrElseTrustedResourceUrlWrappedValue\":\"//evil.tld/p.js\"}}}'})`
	page := `<html><script>var ytInitialPlayerResponse = {"shortDescription":"` + hostile + `"};</script></html>`
	wantRefused(t, "a description", setting(settings)+page, atnBadInterpHost+": evil.tld")
}

// TestCanonicalizeChallengeRejectsReflectionEndpoints pins that an
// allowlisted HOST is not the same as Google-AUTHORED bytes. www.google.com
// serves JSONP endpoints that reflect an attacker-supplied callback back at
// HTTP 200 — no redirect, no look-alike domain, a genuinely allowlisted host —
// and what is fetched gets executed. Real code execution was driven through
// /complete/search?client=firefox&jsonp=<payload> on 2026-08-15.
//
// The genuine interpreter is a static TrustedResourceUrl (bare .js path, no
// query, no fragment), and reflection requires a query to reflect, so the
// shape requirement removes the class rather than this one endpoint.
func TestCanonicalizeChallengeRejectsReflectionEndpoints(t *testing.T) {
	const query = atnBadInterpPath + ": carries a query or fragment"
	for _, tc := range []struct{ name, value, reason string }{
		{
			"jsonp reflection (proven RCE)",
			"//www.google.com/complete/search?client=firefox&q=z&jsonp=eval(String.fromCharCode(1,2));Object", query,
		},
		{"any query at all", "//www.google.com/js/th/a.js?cb=payload", query},
		{"bare query marker", "//www.google.com/js/th/a.js?", query},
		{"fragment", "//www.google.com/js/th/a.js#payload", query},
		{"non-script path", "//www.google.com/complete/search", atnBadInterpPath},
		{"html path", "//www.google.com/index.html", atnBadInterpPath},
		{"no path", "//www.google.com", atnBadInterpPath},
	} {
		wantRefused(t, tc.name, homepage(challengeWith(tc.value)), tc.reason)
	}
}

// TestCanonicalizeChallengeRejectsEncodedPaths pins that the interpreter path
// is validated in its ENCODED form against an unreserved alphabet. Go decodes
// %3F into url.Path while other parsers keep it encoded, so
// /complete/search%3Fjsonp=X.js looks like a query-less .js path to Go and a
// literal-percent path to them. That URL 404s at Google (2026-08-15), which is
// the only thing that makes it harmless — excluding '%' means correctness does
// not depend on the origin's decoding.
func TestCanonicalizeChallengeRejectsEncodedPaths(t *testing.T) {
	for _, value := range []string{
		"//www.google.com/complete/search%3Fclient=firefox&jsonp=payload.js",
		"//www.google.com/js/th/a%2Fb.js",
		"//www.google.com/js/th/a%00.js",
		"//www.google.com/js/th/%252Fx.js",
		"//www.google.com/js/th/a.js%20",
		"//www.google.com/js/th/a b.js",
	} {
		wantRefused(t, value, homepage(challengeWith(value)), atnBadInterpPath)
	}

	// The genuine shape — and the real captured URL — must still pass, or the
	// gate has eaten the feature.
	wantFetched(t, "//www.google.com/js/th/qtyJVB4UpQW6ehm0Eb6anVy7Y_bU8GitWVbp9gjCikM.js")
	wantFetched(t, "//www.gstatic.com/js/a-b_c.JS")
}
