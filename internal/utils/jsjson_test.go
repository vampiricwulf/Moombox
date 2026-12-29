package utils

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

func mustJSON(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("invalid JSON %q: %v", s, err)
	}
	return v
}

func TestJSLiteralToJSONExact(t *testing.T) {
	// Cases where yt-dlp asserts the exact output string.
	cases := []struct{ name, in, want string }{
		{"single_quotes", "{\n            'clip':{'provider':'pseudo'}\n        }", "{\n            \"clip\":{\"provider\":\"pseudo\"}\n        }"},
		{"nested_null", "{\n            'playlist':[{'controls':{'all':null}}]\n        }", "{\n            \"playlist\":[{\"controls\":{\"all\":null}}]\n        }"},
		{"escaped_quotes", `"The CW\'s \'Crazy Ex-Girlfriend\'"`, `"The CW's 'Crazy Ex-Girlfriend'"`},
		{"numeric_keys_trailing_comma", "{\n            0:{src:'skipped', type: 'application/dash+xml'},\n            1:{src:'skipped', type: 'application/vnd.apple.mpegURL'},\n        }", "{\n            \"0\":{\"src\":\"skipped\", \"type\": \"application/dash+xml\"},\n            \"1\":{\"src\":\"skipped\", \"type\": \"application/vnd.apple.mpegURL\"}\n        }"},
		{"already_json", `{"foo":101}`, `{"foo":101}`},
		{"duration_string", `{"duration": "00:01:07"}`, `{"duration": "00:01:07"}`},
		{"scientific_notation", `{segments: [{"offset":-3.885780586188048e-16,"duration":39.75000000000001}]}`, `{"segments": [{"offset":-3.885780586188048e-16,"duration":39.75000000000001}]}`},
		{"malformed_42a1", `42a1`, `42"a1"`},
		{"malformed_42a-1", `42a-1`, `42"a"-1`},
		// Regression: Python's (?<!\.) blocks the outer octal alternative
		// here, but the decimal-key alternative's lookahead still finds the
		// trailing ':' and matches just the digits; INTEGER_TABLE re-tests
		// those bare digits (no dot guard there) and still resolves them as
		// octal (63), while the ':' itself passes through unmatched/raw —
		// so the value stays base-8 but is never folded into a quoted key.
		// Python: js_to_json('{1.077:5}') == '{1.63:5}'.
		{"octal_dot_lookbehind_fallthrough", `{1.077:5}`, `{1.63:5}`},
		// Regression: Python's int() is arbitrary-precision, so hex/octal
		// literals beyond int64/uint64 range still convert to their exact
		// decimal digits instead of aborting the whole conversion with a
		// range error (see js_to_json fix_kv: i = int(im.group(1), base)).
		// 0xFFFFFFFFFFFFFFFF (16 Fs) == 2**64-1 as a KEY -> quoted decimal.
		{"hex_key_huge", `{0xFFFFFFFFFFFFFFFF:1}`, `{"18446744073709551615":1}`},
		// Same magnitude (> 2**63, the old int64 ceiling) as a VALUE ->
		// bare decimal, unquoted.
		{"hex_value_large", `{a:0xFFFFFFFFFFFFFFFF}`, `{"a":18446744073709551615}`},
		// Octal literal exceeding even uint64's range (> 2**64-1),
		// forcing the math/big fallback rather than the uint64 fast path.
		{"octal_key_beyond_uint64", `{07777777777777777777777:1}`, `{"73786976294838206463":1}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := JSLiteralToJSON(tc.in)
			if err != nil {
				t.Fatalf("JSLiteralToJSON error: %v", err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestJSLiteralToJSONLoads(t *testing.T) {
	// Cases where yt-dlp asserts json.loads equality only.
	cases := []struct{ name, in, want string }{
		{"escapes_edge", `{abc_def:'1\'\\2\\\'3"4'}`, `{"abc_def": "1'\\2\\'3\"4"}`},
		{"plain_bool", `{"abc": true}`, `{"abc": true}`},
		{"no_value", `{a: undefined, b: void 0, c: null}`, `{"a": null, "b": null, "c": null}`},
		{"trailing_comma_array", `["abc", "def",]`, `["abc","def"]`},
		{"block_comments_array", "[/*comment\n*/\"abc\"/*comment\n*/,/*comment\n*/\"def\",/*comment\n*/]", `["abc","def"]`},
		{"line_comments_array", "[//comment\n\"abc\" //comment\n,//comment\n\"def\",//comment\n]", `["abc","def"]`},
		// yt-dlp 0e4dc0b04 (#17845): a line comment ends at the end of the
		// input or at any JS line terminator, not only at \n.
		{"line_comment_at_eof", "[1]//comment", `[1]`},
		{"line_comment_lf", "[1,//comment\n2,\n3]", `[1,2,3]`},
		{"line_comment_crlf", "[1,//comment\r\n2,\n3]", `[1,2,3]`},
		{"line_comment_cr", "[1,//comment\r2,\n3]", `[1,2,3]`},
		{"line_comment_ls", "[1,//comment\u20282,\n3]", `[1,2,3]`},
		{"line_comment_ps", "[1,//comment\u20292,\n3]", `[1,2,3]`},
		{"trailing_comma_obj", `{"abc": "def",}`, `{"abc":"def"}`},
		{"block_comments_obj", "{/*comment\n*/\"abc\"/*comment\n*/:/*comment\n*/\"def\"/*comment\n*/,/*comment\n*/}", `{"abc":"def"}`},
		{"tricky_comment_key", "{ 0: /* \" \n */ \",]\" , }", `{"0": ",]"}`},
		{"comment_wrapped_key", "{ /*comment\n*/0/*comment\n*/: /* \" \n */ \",]\" , }", `{"0": ",]"}`},
		{"line_comment_value", "{ 0: // comment\n1 }", `{"0": 1}`},
		{"solidus_escape", `["<p>x<\/p>"]`, `["<p>x</p>"]`},
		{"hex_escape", `["\xaa"]`, `["ª"]`},
		{"line_continuation", "['a\\\nb']", `["ab"]`},
		{"comments_everywhere", "/*comment\n*/[/*comment\n*/'a\\\nb'/*comment\n*/]/*comment\n*/", `["ab"]`},
		{"hex_key_value", `{0xff:0xff}`, `{"255": 255}`},
		{"hex_with_comments", "{/*comment\n*/0xff/*comment\n*/:/*comment\n*/0xff/*comment\n*/}", `{"255": 255}`},
		{"octal_key_value", `{077:077}`, `{"63": 63}`},
		{"octal_with_comments", "{/*comment\n*/077/*comment\n*/:/*comment\n*/077/*comment\n*/}", `{"63": 63}`},
		{"decimal_key_value", `{42:42}`, `{"42": 42}`},
		{"decimal_with_comments", "{/*comment\n*/42/*comment\n*/:/*comment\n*/42/*comment\n*/}", `{"42": 42}`},
		{"decimal_key_sci_value", `{42:4.2e1}`, `{"42": 42.0}`},
		{"hex_lookalike_strings", `{ "0x40": "0x40" }`, `{"0x40": "0x40"}`},
		{"octal_lookalike_strings", `{ "040": "040" }`, `{"040": "040"}`},
		{"comment_containing_braces", "[1,//{},\n2]", `[1,2]`},
		{"unnecessary_escapes", `"\^\$\#"`, `"^$#"`},
		{"quote_escape_normalize", "'\"\\\"\"'", `"\"\"\""`},
		{"float_zeroes", `[0.077, 7.06, 29.064, 169.0072]`, `[0.077, 7.06, 29.064, 169.0072]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := JSLiteralToJSON(tc.in)
			if err != nil {
				t.Fatalf("JSLiteralToJSON error: %v", err)
			}
			if !reflect.DeepEqual(mustJSON(t, got), mustJSON(t, tc.want)) {
				t.Errorf("loads mismatch:\n got  %s\n want %s", got, tc.want)
			}
		})
	}
}

func TestJSLiteralToJSONBangPrefix(t *testing.T) {
	got, err := JSLiteralToJSON("{\n            a: !0,\n            b: !1,\n            c: !!0,\n            d: !!42.42,\n            e: !!![],\n            f: !\"abc\",\n            g: !\"\",\n            !42: 42\n        }")
	if err != nil {
		t.Fatalf("JSLiteralToJSON error: %v", err)
	}
	want := `{"a": 0, "b": 1, "c": 0, "d": 42.42, "e": [], "f": "abc", "g": "", "42": 42}`
	if !reflect.DeepEqual(mustJSON(t, got), mustJSON(t, want)) {
		t.Errorf("loads mismatch:\n got  %s\n want %s", got, want)
	}
}

// TestJSLiteralToJSONLeavesTextAlone: a string comes out as it is, as a key
// and as a value and in either kind of quotes, also when it holds what yt-dlp's
// js_to_json rewrites: that goes over the raw text and so into strings.
//
// Mutant: any of js_to_json's six replacements run first.
func TestJSLiteralToJSONLeavesTextAlone(t *testing.T) {
	for _, text := range []string{
		"Array(1)", "new Array(1)", "new Map([[1,2]])", "new Map([1])", `new Date("x")`, "new Foo(bar)",
		`parseInt(" 12 ")`, `(function(a){return a})("x")`,
		"a // b", "/* c */", "`x` ${y}", "it's", `a "quote"`, `back\slash`, "void 0", "!0", "0x10:", "a,]", "ü€😀",
	} {
		for _, quote := range []string{"'", `"`} {
			quoted := quote + strings.NewReplacer(`\`, `\\`, quote, `\`+quote).Replace(text) + quote
			code := "{" + quoted + ": " + quoted + ", k: [" + quoted + ",],}"
			got, err := JSLiteralToJSON(code)
			if err != nil {
				t.Errorf("%s: %v", code, err)
				continue
			}
			var back any
			want := map[string]any{text: text, "k": []any{text}}
			if json.Unmarshal([]byte(got), &back) != nil || !reflect.DeepEqual(back, want) {
				t.Errorf("%s became %s", code, got)
			}
		}
	}
	// Outside of a string it is no literal, and nothing makes one of it.
	for _, code := range []string{"{a: Array(1)}", "{a: new Map([[1,2]])}", "{a: new Foo(1)}", `{a: parseInt(" 12 ")}`} {
		if got, err := JSLiteralToJSON(code); err != nil || json.Valid([]byte(got)) {
			t.Errorf("%s became %s, %v", code, got, err)
		}
	}
	// A template string is text as long as there is nothing to compute in it.
	if got, err := JSLiteralToJSON("{a: `$Array(1) {b}`}"); err != nil || got != `{"a": "$Array(1) {b}"}` {
		t.Errorf("a template string became %s, %v", got, err)
	}
	if got, err := JSLiteralToJSON("{a: `Array(1) ${b}`}"); err == nil {
		t.Errorf("a template string with a variable became %s", got)
	}
}

// TestUnclosedStringsAndComments: they are an error. Python leaves them as they
// are, and what comes out is not JSON either.
//
// Mutant: the check for the last alternative of jsMainRe removed (a panic, for
// a quote at the end).
func TestUnclosedStringsAndComments(t *testing.T) {
	for _, code := range []string{"'", "{a: 'b}", `{a: "b\"}`, "{a: `b}", "{a: 1 /* b}", "{a: 1, /* b}", "{a: 1 /*/}"} {
		if got, err := JSLiteralToJSON(code); err == nil {
			t.Errorf("JSLiteralToJSON made %s of %s", got, code)
		}
	}
}

// TestJSLiteralToJSONIsNotSlowedDown: what this reads can have text of others in
// it. A video's description, 5,000 characters, must not make it search on to
// the end of the text after every token.
//
// Mutant: the last alternative of jsMainRe removed (more than 100 times as long
// as plain text).
func TestJSLiteralToJSONIsNotSlowedDown(t *testing.T) {
	object := func(unit string) string {
		const length = 245 << 10
		description := strings.Repeat(unit, 5000/len(unit))
		return "{" + description + strings.Repeat("ab 12 ", (length-len(description))/len("ab 12 ")) + "}"
	}
	convert := func(code string) (time.Duration, error) {
		start := time.Now()
		_, err := JSLiteralToJSON(code)
		return time.Since(start), err
	}
	for _, unit := range []string{"a/*", "a/*\n", "a,/*", `a\'`, `a\"`, "a\\`"} {
		var took, plain time.Duration
		var err error
		for range 3 { // the machine may have something else to do
			plain, _ = convert(object("ab "))
			took, err = convert(object(unit))
			if took <= 10*plain || took > 100*plain {
				break
			}
		}
		if err == nil || took > 10*plain {
			t.Errorf("a description of %q took %v and plain text %v; the error is %v", unit, took, plain, err)
		}
	}
}
