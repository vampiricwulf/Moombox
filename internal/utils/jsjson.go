package utils

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
)

// Port of the loop over the tokens in yt-dlp's js_to_json
// (yt_dlp/utils/_utils.py), without what js_to_json does before it
// (JSLiteralToJSON says why). Go RE2 has no lookahead/lookbehind, so three
// constructs are emulated (all verified output-equivalent by the ported
// upstream test suite, see jsjson_test.go):
//   - the trailing-comma branch consumes ",<skip><bracket>" and re-emits the
//     skip minus comments plus the bracket (Python looks ahead);
//   - the decimal-object-key branch consumes "<digits><skip>:" and emits
//     `"N":` — whitespace between a decimal key and its colon is dropped;
//   - [eE]-led identifier runs and octal integers check the preceding source
//     byte in the handler instead of a lookbehind.
const (
	jsStrSingle = `'(?:\\.|[^\\'])*'`
	jsStrDouble = `"(?:\\.|[^\\"])*"`
	// Backtick string; not a raw literal because it contains backticks.
	jsStrTick = "`(?:\\\\.|[^\\\\`])*`"
	// Python: /\*(?:(?!\*/).)*?\*/ (negative-lookahead-guarded, stops at the
	// first */ even under backtracking pressure from an enclosing pattern).
	// RE2 has no lookahead, and a naive `.*?` is NOT equivalent here: when
	// this comment sub-pattern is embedded inside a larger alternative that
	// requires more input afterward (e.g. the trailing-comma branch's
	// `,` + jsSkip + `[\]\}]`), a non-matching short attempt forces `.*?` to
	// backtrack past the first `*/` and swallow everything up to a *later*
	// `*/`, corrupting unrelated content in between (verified against
	// yt-dlp test/test_utils.py's block-comment-in-array case). The
	// standard lookahead-free C-comment idiom below has no such backtrack
	// path: `\*+` followed by `/` is the only way out of the group, so the
	// match cannot extend past the first close.
	// The line-comment branch ends at any JS line terminator (\r\n, \r, \n,
	// U+2028, U+2029) or at the end of the input, as upstream's COMMENT_RE
	// does since yt-dlp 0e4dc0b04 (#17845); it used to need a trailing \n.
	jsComment = `/\*[^*]*\*+(?:[^/*][^*]*\*+)*/|//[^\r\n\x{2028}\x{2029}]*(?:\r\n|[\r\n\x{2028}\x{2029}]|$)`
	jsSkip    = `\s*(?:` + jsComment + `)?\s*`
)

var (
	jsStringRe = jsStrSingle + `|` + jsStrDouble + `|` + jsStrTick

	// Main dispatch: alternation order mirrors Python exactly (Go regexp is
	// leftmost-first, preserving preference order).
	jsMainRe = regexp.MustCompile(`(?s)` +
		`(?:` + jsStringRe + `)` +
		`|(?:` + jsComment + `)` +
		`|,` + jsSkip + `[\]\}]` +
		`|void\s0` +
		`|(?:[eE]|[a-df-zA-DF-Z_$])[.a-zA-Z_$0-9]*` +
		`|\b(?:0[xX][0-9a-fA-F]+|0+[0-7]+)(?:` + jsSkip + `:)?` +
		`|[0-9]+` + jsSkip + `:` +
		`|!+` +
		// Ours, not Python's: a string or a comment that never closes, to the
		// end of the text. As the last alternative it takes only what the ones
		// above leave, and that is an error (JSLiteralToJSON). Without it the
		// search for the end would start again after every token behind the
		// first quote or /*.
		`|((?:['"` + "`" + `]|/\*).*)`)

	jsHexKeyRe   = regexp.MustCompile(`(?s)^(0[xX][0-9a-fA-F]+)` + jsSkip + `(:?)$`)
	jsOctKeyRe   = regexp.MustCompile(`(?s)^(0+[0-7]+)` + jsSkip + `(:?)$`)
	jsDecKeyRe   = regexp.MustCompile(`(?s)^([0-9]+)` + jsSkip + `:$`)
	jsCommentRe  = regexp.MustCompile(`(?s)` + jsComment)
	jsEscapeRe   = regexp.MustCompile(`(?s)(")|\\(.)`)
	jsTemplateRe = regexp.MustCompile(`\$\{[^}]+\}`)
)

// JSLiteralToJSON converts a plain JavaScript object literal into strict JSON:
// one without calls and without template strings that compute something. It is
// for text out of a page:
//
//   - Strings come out as they are. yt-dlp's js_to_json begins by turning
//     Array(...), new Map(...), new Date(...), any other constructor call,
//     parseInt(...) and a function called in place into JSON, and it does so all
//     over the raw text, strings included: out of the text 'Array(1)' comes
//     "[1]". Here each string is one token. (Only the escapes that yt-dlp does
//     not know either, \v, \0 and octal ones, lose their backslash.)
//   - The time it takes grows with the length of code and no faster, whatever
//     somebody has written into the page, but for one thing: a single octal or
//     hex number that is very long (parseJSInt). An octal one takes 0.1 s at
//     256 KB and more than a second at 1 MB, so the caller has to limit the
//     length.
//
// A call outside of a string does not become JSON, and a template string with an
// expression in it is an error, as is a string or a comment that never closes.
func JSLiteralToJSON(code string) (string, error) {
	var sb strings.Builder
	last := 0
	for _, loc := range jsMainRe.FindAllStringSubmatchIndex(code, -1) {
		start, end := loc[0], loc[1]
		if loc[2] >= 0 { // the last alternative of jsMainRe
			return "", errors.New("js_to_json: a string or a comment never closes")
		}
		if code[start] == '`' && jsTemplateRe.MatchString(code[start:end]) {
			return "", errors.New("js_to_json: a template string with an expression in a plain literal")
		}
		sb.WriteString(code[last:start])
		repl, err := jsFixKV(code, start, code[start:end])
		if err != nil {
			return "", err
		}
		sb.WriteString(repl)
		last = end
	}
	sb.WriteString(code[last:])
	return sb.String(), nil
}

// jsFixKV is the port of Python's fix_kv closure. code+start give access to
// the byte preceding the match for the lookbehind emulations.
func jsFixKV(code string, start int, v string) (string, error) {
	switch v {
	case "true", "false", "null":
		return v, nil
	case "undefined", "void 0":
		return "null", nil
	}
	if strings.HasPrefix(v, "/*") || strings.HasPrefix(v, "//") || strings.HasPrefix(v, "!") {
		return "", nil
	}
	if v[0] == ',' {
		// Trailing-comma branch: ",<skip><bracket>" — drop the comma and any
		// comments, keep whitespace + bracket (see divergence note above).
		return jsCommentRe.ReplaceAllString(v[1:], ""), nil
	}
	if c := v[0]; c == '\'' || c == '"' || c == '`' {
		escaped := jsEscapeRe.ReplaceAllStringFunc(v[1:len(v)-1], jsProcessEscape)
		return `"` + escaped + `"`, nil
	}
	if m := jsHexKeyRe.FindStringSubmatch(v); m != nil {
		n, err := parseJSInt(m[1][2:], 16)
		if err != nil {
			return "", fmt.Errorf("js_to_json: hex %q: %w", m[1], err)
		}
		return jsIntOut(n, m[2] == ":"), nil
	}
	if m := jsOctKeyRe.FindStringSubmatch(v); m != nil {
		n, err := parseJSInt(m[1], 8)
		if err != nil {
			return "", fmt.Errorf("js_to_json: octal %q: %w", m[1], err)
		}
		if start > 0 && code[start-1] == '.' {
			if m[2] != ":" {
				// Python (?<!\.): the outer octal alternative doesn't match
				// at all here, and the decimal-key alternative's lookahead
				// for a trailing ":" also fails with nothing to look ahead
				// at — so Python's whole regex leaves these digits entirely
				// unmatched (no conversion).
				return v, nil
			}
			// Python (?<!\.): the outer octal alternative doesn't match, but
			// the decimal-key alternative's lookahead still finds the ":"
			// and matches just the digits (its match never includes the
			// skip+":" — that's a lookahead, not a consumption). fix_kv then
			// re-tests those bare digits against INTEGER_TABLE, which has no
			// dot guard, and still recognizes the octal shape — so the
			// *value* stays base-8 — but since Python's match never included
			// skip+":", it was never folded into a quoted `"N":` key; it
			// stays raw, unmatched source text. Go's regex has no lookbehind
			// so it greedily consumed skip+":" as part of this match;
			// splice it back in unconverted instead of producing a key form.
			return n + v[len(m[1]):], nil
		}
		return jsIntOut(n, m[2] == ":"), nil
	}
	if m := jsDecKeyRe.FindStringSubmatch(v); m != nil {
		return `"` + m[1] + `":`, nil
	}
	if (v[0] == 'e' || v[0] == 'E') && start > 0 && code[start-1] >= '0' && code[start-1] <= '9' {
		return v, nil // Python (?<![0-9])[eE]: exponent of a numeric literal
	}
	b, _ := json.Marshal(v)
	return string(b), nil
}

// parseJSInt mirrors Python's int(text, base): arbitrary precision, so a
// hex/octal literal of any width converts to its exact decimal digits and
// never errors on magnitude alone (only on malformed digits, which the
// caller's regex already excludes). The fast path handles the overwhelming
// common case — literals that fit in 64 bits — at strconv cost; math/big
// only engages for oversized literals like 0xFFFFFFFFFFFFFFFFF that exceed
// even uint64's range.
func parseJSInt(digits string, base int) (string, error) {
	if n, err := strconv.ParseUint(digits, base, 64); err == nil {
		return strconv.FormatUint(n, 10), nil
	}
	bi, ok := new(big.Int).SetString(digits, base)
	if !ok {
		return "", fmt.Errorf("invalid integer literal %q (base %d)", digits, base)
	}
	return bi.String(), nil
}

func jsIntOut(n string, isKey bool) string {
	if isKey {
		return `"` + n + `":`
	}
	return n
}

// jsProcessEscape ports Python's process_escape: m is either a bare `"` or a
// two-character escape sequence `\X`.
func jsProcessEscape(m string) string {
	if m == `"` {
		return `\"`
	}
	esc := m[1:]
	if len(esc) == 1 && strings.ContainsAny(esc, "\"\\bfnrtu") {
		return `\` + esc
	}
	if esc == "x" {
		return `\u00` // \xAB → «
	}
	if esc == "\n" {
		return "" // line continuation
	}
	return esc
}
