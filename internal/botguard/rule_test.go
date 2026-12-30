package botguard

import "testing"

// challengeWith returns a challenge whose script is at this address.
func challengeWith(address string) string {
	return `{"program":"P","globalName":"g","interpreterUrl":{` +
		`"privateDoNotAccessOrElseTrustedResourceUrlWrappedValue":"` + address + `"}}`
}

// TestAllowedInterpreterHosts pins the EXACT-host rule. A suffix or a pattern in its place
// was a live bypass on 2026-08-15: storage.googleapis.com serves anyone's uploaded bucket
// objects, sites.google.com hosts third-party content, and google.com.se is a registrable
// third-party domain that merely looks Google-ish.
func TestAllowedInterpreterHosts(t *testing.T) {
	for _, h := range []string{
		"storage.googleapis.com", // anyone's bucket objects
		"sites.google.com",       // third-party site builder
		"i.ytimg.com",            // user-uploaded thumbnails
		"google.com.se",          // live third-party domain
		"google.de",              // regional support intentionally dropped
		"evilgoogle.com", "google.com.evil.tld",
	} {
		wantRefused(t, "the host "+h, homepage(challengeWith("//"+h+"/js/th/a.js")), atnBadInterpHost+": "+h)
	}

	// Userinfo must be refused rather than reasoned about: the authority's
	// real host is not the one a careless reader sees.
	wantRefused(t, "userinfo", homepage(challengeWith("//evil.tld@www.google.com/js/th/a.js")), atnBadInterpHost+": userinfo present")

	// The reason names a refused host, because somebody has to see where to Google moves the
	// script. But a page must not be able to write into the log what it likes.
	wantRefused(t, "no name of a host", homepage(challengeWith("//visitor=data/js/th/a.js")), atnBadInterpHost)
	wantRefused(t, "no address", homepage(challengeWith("//evil .tld/js/th/a.js")), atnBadInterpHost)
}

// The letter in these hosts is a capital I with a dot (U+0130). In lower case it is a
// plain i, and the host looks like one on the list. But it is another one: Go would
// fetch the script here from s.xn--ytimg-9fd.com.
func TestAHostThatOnlyLooksAllowed(t *testing.T) {
	for _, address := range []string{
		"//s.yt\u0130mg.com/js/th/a.js",
		"//s.yt%C4%B0mg.com/js/th/a.js", // the same letter in an address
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
	wantRefused(t, "inline script", homepage(`{"program":"P","globalName":"g",`+
		`"interpreterJavascript":{"privateDoNotAccessOrElseSafeScriptWrappedValue":"alert(1)"}}`), atnNoInterpURL)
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
		{"bare query marker", "//www.google.com/js/th/a.js?", query},
		{"fragment", "//www.google.com/js/th/a.js#payload", query},
		{"non-script path", "//www.google.com/complete/search", atnBadInterpPath},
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
		"//www.google.com/js/th/a%2Fb.js",                     // decoded, it would do
		"//www.google.com/complete/search.js%3Fjsonp=payload", // what comes after the .js counts, too
	} {
		wantRefused(t, value, homepage(challengeWith(value)), atnBadInterpPath)
	}

	// The genuine shape — the real captured URL — must still pass, or the
	// gate has eaten the feature.
	const real = "//www.google.com/js/th/qtyJVB4UpQW6ehm0Eb6anVy7Y_bU8GitWVbp9gjCikM.js"
	if got, err := ParsePage([]byte(homepage(challengeWith(real)))); err != nil || got.InterpreterURL != "https:"+real {
		t.Errorf("ParsePage gives the address %q, %v, want the captured one", got.InterpreterURL, err)
	}
}
