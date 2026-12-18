package redact

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/dlclark/regexp2/v2"
)

// spanMask wraps matched tokens in angle brackets to highlight masked spans in tests.
func spanMask(token string) string {
	return "<" + token + ">"
}

const (
	sendgridID     = "q7Zr4Lm9Xc2Vb5Nw8Kd3Hf"
	sendgridSecret = "Ab3dE5gH7jK9mN1pQ3sT5vX7zB9dF1hJ3kL5nP7rT9v"
	dottedKey      = "ZQ.Ab8RN6xY3kQ9zLm2xY3kQ9zLm2xY3kQ9zLm2xY3kQ9zLm2xY3kQ9zLm2"
)

// grafanaCloud builds a synthetic Grafana Cloud token from a JSON payload.
func grafanaCloud(payload string) string {
	return "glc_" + base64.StdEncoding.EncodeToString([]byte(payload))
}

// Built-in and declared token shapes match completely and stop before trailing '_' or '-' not permitted by their body class.
func TestNewerPrefixesMatchWhole(t *testing.T) {
	declare(t)
	for _, token := range []string{
		"ZQCSPX-AbCdEfGh1234", "zq47.a0AbCdEfGhIjKlMnOpQrStUv", "zq47.c.AbCdEfGhIjKlMnOpQrStUvWx", dottedKey, "ZQ." + strings.Repeat("B", 48),
		"9//9aS42YiA3ML0Entm5qgXXDNJHdAq", "glsa_AbCdEfGhIjKlMnOpQrStUvWxYz012345_0a1b2c3d",
		grafanaCloud(`{"o":"1234567","n":"stack-xx","k":"Zq9"}`), grafanaCloud(`{"o":"1","n":"stack-x","k":"k>>"}`),
		"SG." + sendgridID + "." + sendgridSecret, "SG." + sendgridID, "SG.rebound_binding_fields." + sendgridSecret,
		"zvly-abcd-efghi-A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8S9t0Qz", "ghp_AbCdEfGhIjKl1234", "AKIAABCDEFGHIJKLMNOP",
		"sk-proj-Ab3dEf6hIj9kLm2nOp5qRs8tUv", "ctx7sk-AbCdEfGhIjKl", "zapp-1-AbCdEfGhIjKl", "zk-lf-1b2c3d4e",
	} {
		for _, text := range []string{token, "key: " + token + " end", `{"key": "` + token + `"}`} {
			if got, want := prefixPass(text, spanMask), strings.Replace(text, token, spanMask(token), 1); got != want {
				t.Errorf("prefixPass(%q) = %q, not %q", text, got, want)
			}
			if spans := Prefixed(text); len(spans) != 1 || text[spans[0][0]:spans[0][1]] != token {
				t.Errorf("Prefixed(%q) = %v", text, spans)
			}
		}
	}
	for text, want := range map[string]string{
		"(ghp_AbCdEfGhIjKl1234_tail":          "(" + spanMask("ghp_AbCdEfGhIjKl1234") + "_tail",
		"(ghp_AbCdEfGhIjKl1234-tail":          "(" + spanMask("ghp_AbCdEfGhIjKl1234") + "-tail",
		"AKIAABCDEFGHIJKLMNOP_x":              spanMask("AKIAABCDEFGHIJKLMNOP") + "_x",
		"glpat-AbCdEfGhIjKl_1234-tail z":      spanMask("glpat-AbCdEfGhIjKl_1234-tail") + " z",
		"sk_live_abcdefghij_xyz":              spanMask("sk_live_abcdefghij") + "_xyz",
		"glsa_AbCdEfGhIjKlMnOp_0a1b2c3d_tail": spanMask("glsa_AbCdEfGhIjKlMnOp_0a1b2c3d") + "_tail",
	} {
		if got := prefixPass(text, spanMask); got != want {
			t.Errorf("prefixPass(%q) = %q, not %q", text, got, want)
		}
	}
}

// Short bodies, prose, code aliases of a dotted prefix, placeholders, and non-opaque glued identifiers stay intact.
func TestLookalikesKeep(t *testing.T) {
	declare(t)
	for _, text := range []string{
		"SG.short", "        rebound = SG.rebound_binding_fields(", "value = SG.rebound_binding_fields",
		"x = SG.selector_unchanged(a)", "value = SG.REBOUND_BINDING_FIELDS", "SG.reboundBindingFieldsXX(a)",
		"zvly-your-key-here", "ZQ." + strings.Repeat("B", 10), "See the ZQ. section for the full project spec.",
		"pip install scikit-learn", "backup-sk-learn-config", "my-sk-a.\n", "x = 9 // 9", "glc_notbase64",
	} {
		if got := prefixPass(text, spanMask); got != text {
			t.Errorf("prefixPass(%q) = %q", text, got)
		}
		if got := Prefixed(text); got != nil {
			t.Errorf("Prefixed(%q) = %v", text, got)
		}
	}
}

// Glued tokens mask when their body is opaque or their shape is declared as glued, while Prefixed ignores glued matches.
func TestGluedTokens(t *testing.T) {
	declare(t)
	opaque := "sk-AbCdEfGh12345678IjKl"
	refresh := "9//9abcdefghijklmnopqrstuv"
	for text, want := range map[string]string{
		"backup-" + opaque:           "backup-" + spanMask(opaque),
		"x_" + opaque + " y":         "x_" + spanMask(opaque) + " y",
		"log-" + refresh:             "log-" + spanMask(refresh),
		"backup-sk-learn-config":     "backup-sk-learn-config",
		"word" + opaque:              "word" + opaque,
		"x-ZQCSPX-abcdefgh-ijkl end": "x-" + spanMask("ZQCSPX-abcdefgh-ijkl") + " end",
	} {
		if got := prefixPass(text, spanMask); got != want {
			t.Errorf("prefixPass(%q) = %q, not %q", text, got, want)
		}
	}
	if got := Prefixed("backup-" + opaque); got != nil {
		t.Errorf("Prefixed matched a glued token: %v", got)
	}
}

// Prefixed returns accurate byte spans on multibyte UTF-8 text.
func TestPrefixedByteSpans(t *testing.T) {
	declare(t)
	text := "é ghp_AbCdEfGhIjKl1234 ü " + dottedKey
	got := Prefixed(text)
	if len(got) != 2 || text[got[0][0]:got[0][1]] != "ghp_AbCdEfGhIjKl1234" || text[got[1][0]:got[1][1]] != dottedKey {
		t.Errorf("Prefixed gave %v", got)
	}
}

// Strict excludes generic sk- tokens and reports the longest match at each start even when a shorter pattern matches first.
func TestStrictFurthestEnds(t *testing.T) {
	declare(t)
	text := "x rk_live_abcdefghij_xyz and x-ghp_AbCdEfGhIjKl1234"
	starts, ends := Strict(text)
	if len(starts) != 2 || starts[0] != 2 || ends[0] != 24 || text[starts[1]:ends[1]] != "ghp_AbCdEfGhIjKl1234" {
		t.Errorf("Strict gave %v %v", starts, ends)
	}
	if starts, _ := Strict("https://news.example/sk-hynix-to-build-new-fab"); starts != nil {
		t.Errorf("Strict matched a generic sk- slug at %v", starts)
	}
}

// Generic matches complete sk- tokens and excludes trailing dots or "..".
func TestGeneric(t *testing.T) {
	for token, want := range map[string]bool{
		"sk-proj-Ab3dEf6hIj9kLm2": true, "sk-hynix-to-build-new-fab": true, "sk-sp-abc.def.ghij": true,
		"sk-short": false, "sk-abcdefghijk.": false, "sk-abc..defghijkl": false, "x sk-abcdefghijkl": false,
	} {
		if got := Generic(token); got != want {
			t.Errorf("Generic(%q) = %v, not %v", token, got, want)
		}
	}
}

// Query masks sensitive parameter values case-insensitively while preserving other parameters.
func TestQueryMasksCredentialParameters(t *testing.T) {
	for query, want := range map[string]string{
		"a=1&token=abc&userToken=x&X-Amz-Signature=s&flag": "a=1&token=***&userToken=***&X-Amz-Signature=***&flag",
		"code=&state=xyz&sig=":                             "code=***&state=xyz&sig=***",
		"":                                                 "",
		"page=2":                                           "page=2",
	} {
		if got := Query(query); got != want {
			t.Errorf("Query(%q) = %q, not %q", query, got, want)
		}
	}
}

// Extension-added patterns join the active matcher, label nonreusable masks, reject invalid shapes,
// deduplicate expressions, and enforce length/whitespace bounds on masked values.
func TestJoinedPatterns(t *testing.T) {
	was := inForceMatcher.Load()
	t.Cleanup(func() { inForceMatcher.Store(was) })
	added := []string{
		`acmetok-[A-Za-z0-9]{8,}`, `ab|cd`, `abc(d+)+`, `a[0-9]+`, `abc(`, `abc(?<icebathAdded>x)`, prefixPatterns[2],
		`acmetok-[A-Za-z0-9]{8,}`, `zz[0-9]{2}`, `acme [a-z]{3}`, `acmeslash-[a-z0-9]{8,}(?=/)`, `acmeglued_[A-Za-z0-9]{16,}`,
	}
	_, refused := joinPrefixes(nil, added)
	for i, why := range refused {
		if want := i >= 1 && i <= 5; (why != "") != want {
			t.Errorf("pattern %q refused as %q", added[i], why)
		}
	}
	p := inForce()
	if p.added != 5 || len(p.patterns) != len(prefixPatterns)+5 {
		t.Errorf("matcher has %d added of %d total patterns", p.added, len(p.patterns))
	}
	if got := prefixPass("key acmetok-Zq7x9LmP2 end", spanMask); got != "key <acmetok-Zq7x9LmP2> end" {
		t.Errorf("added pattern redacted as %q", got)
	}
	if got := p.label("acmetok-Zq7x9LmP2"); got != "acmetok-" {
		t.Errorf("added token was labeled %q", got)
	}
	// Matches of added patterns that are too short, too long, or contain spaces still trigger URL guards,
	// even though prefixPass leaves them unmasked.
	long := "acmetok-" + strings.Repeat("Q", 600)
	for text, want := range map[string][2]int{"zz12 here": {0, 4}, "acme abc here": {0, 8}, long + " here": {0, len(long)}} {
		if got := Prefixed(text); len(got) != 1 || got[0] != want {
			t.Errorf("Prefixed(%q) = %v, not %v", text, got, want)
		}
		if starts, ends := Strict("x-" + text); len(starts) != 1 || starts[0] != 2 || ends[0] != 2+want[1] {
			t.Errorf("Strict(%q) = %v %v", "x-"+text, starts, ends)
		}
		if got := prefixPass(text, spanMask); got != text {
			t.Errorf("prefixPass masked %q as %q", text, got)
		}
	}
	if got := Prefixed("acmeslash-abcd1234 x"); got != nil {
		t.Errorf("Prefixed matched despite failing lookahead: %v", got)
	}
	if got := Prefixed("acmeslash-abcd1234/x"); len(got) != 1 || got[0] != [2]int{0, 18} {
		t.Errorf("lookahead pattern returned %v", got)
	}
	if got := maskSplit("key: \x1b[32macmetok-Zq7x"+zeroWidth+"9LmP2\x1b[0m", spanMask, p); got != "key: \x1b[32m<acmetok-Zq7x9LmP2>\x1b[0m" {
		t.Errorf("split added token redacted as %q", got)
	}
	if starts, _ := Strict("x-acmeglued_AbCdEfGh12345678"); len(starts) != 1 || starts[0] != 2 {
		t.Errorf("Strict missed a glued added token: %v", starts)
	}
	joinPrefixes(nil, nil)
	if inForce().added != 0 || Prefixed("key acmetok-Zq7x9LmP2") != nil {
		t.Errorf("added pattern remained active after removal")
	}
}

// joinable rejects patterns that fail to compile, leave unclosed constructs, or capture groups
// while accepting scoped inline flags and closed comments without blocking valid sibling patterns.
func TestJoinableKeepsTheSumWhole(t *testing.T) {
	was := inForceMatcher.Load()
	t.Cleanup(func() { inForceMatcher.Store(was) })
	const unreadable, captures = "Invalid regular expression", "Captures a group"
	refused := []struct{ expr, why string }{
		{`nvapi-[unclosed`, unreadable},
		{`zzkey-[a-z]{10,}\`, unreadable},
		{`zzkey-[a-z]{10,}[`, unreadable},
		{`zzkey(?x)-[a-z]{10,} # a note`, ""},
		{`zzkey-[a-z]{10,}(?#unclosed`, ""},
		{`zzkey-(?<tail>[a-z]{10,})`, captures},
		{`zzkey-(?-n:([a-z]))\1{9,}`, ""},
		{`zzkey-(?-n:(x))?(?(1)[a-z]{10,}|[0-9]{10,})`, ""},
	}
	taken := []struct{ expr, token string }{
		{`zzflag-(?i:[a-z]{10,})`, "zzflag-AbCdEfGhIjK"},
		{`zzcomment-[a-z]{10,}(?# a [ bracket)`, "zzcomment-abcdefghijk"},
		{`okkey-[A-Za-z0-9]{10,}`, "okkey-Zq7x9LmP2kk"},
	}
	var added []string
	for _, c := range refused {
		added = append(added, c.expr)
	}
	for _, c := range taken {
		added = append(added, c.expr)
	}
	_, why := joinPrefixes(nil, added)
	for i, c := range refused {
		if why[i] == "" || !strings.HasPrefix(why[i], c.why) {
			t.Errorf("%q was refused as %q", c.expr, why[i])
		}
	}
	for i, c := range taken {
		if got := why[len(refused)+i]; got != "" {
			t.Errorf("%q was refused: %s", c.expr, got)
		}
		if got := prefixPass("key "+c.token+" end", spanMask); got != "key <"+c.token+"> end" {
			t.Errorf("%q token redacted as %q", c.expr, got)
		}
	}
	if p := inForce(); p.added != len(taken) {
		t.Errorf("matcher has %d added patterns, want %d", p.added, len(taken))
	}
}

// trailingGuard forbids '_' and '-' only when the pattern's body character class includes them.
func TestTrailingGuard(t *testing.T) {
	for pattern, want := range map[string]string{
		`ghp_[A-Za-z0-9]{10,}`:                      `(?![A-Za-z0-9])`,
		`glpat-[A-Za-z0-9_\-]{10,}`:                 `(?![A-Za-z0-9_-])`,
		`zal_[A-Za-z0-9_-]{10,}`:                    `(?![A-Za-z0-9_-])`,
		`zox[baprs]-[A-Za-z0-9-]{10,}`:              `(?![A-Za-z0-9-])`,
		`github_pat_[A-Za-z0-9_]{10,}`:              `(?![A-Za-z0-9_])`,
		`glsa_[A-Za-z0-9]{10,}(?:_[A-Fa-f0-9]{8})?`: `(?![A-Za-z0-9])`,
		`acmetok`:      `(?![A-Za-z0-9_-])`,
		`acme(?#[)tok`: `(?![A-Za-z0-9_-])`,
		`acme[^\s]+`:   `(?![A-Za-z0-9_-])`,
	} {
		if got := trailingGuard(pattern); got != want {
			t.Errorf("trailingGuard(%q) = %q, not %q", pattern, got, want)
		}
	}
	if got := lastClass(`a[\]x][b]c`); got != "[b]" {
		t.Errorf("lastClass gave %q", got)
	}
	if got := lastClass(`a[]x]`); got != "[]x]" {
		t.Errorf("lastClass returned %q for class starting with ']'", got)
	}
}

// literal extracts the fixed prefix before the first metacharacter or optional quantifier.
func TestLiteral(t *testing.T) {
	for pattern, want := range map[string]string{
		`ghp_[A-Za-z0-9]{10,}`: "ghp_", `SG\.x`: "SG", `zq47\.(?:[a-z]\.)?`: "zq47", `9//9[a-z]`: "9//9", `zapp-\p{Nd}+-`: "zapp-",
		`am_(?:org_)?`: "am_", `ab?c`: "a", `abc*`: "ab", `ab+c`: "ab", `abc{0,2}`: "ab", `acmetok`: "acmetok", `\$abc`: "",
	} {
		if got := literal(pattern); got != want {
			t.Errorf("literal(%q) = %q, not %q", pattern, got, want)
		}
	}
	for _, lit := range carriedMatcher().literals {
		if len(lit) < 2 {
			t.Errorf("built-in pattern has short literal %q", lit)
		}
	}
	for token, want := range map[string]string{
		"ghp_x": "ghp_", "sk_live_abc": "sk_live_", "sk_abc": "", "SG.abc": "SG", "ctx7sk-a": "ctx7sk-", "nothing": "",
	} {
		if got := carriedMatcher().label(token); got != want {
			t.Errorf("label(%q) = %q, not %q", token, got, want)
		}
	}
	// A declared shape labels its own tokens, and a built-in shape with a longer prefix keeps its own.
	declare(t)
	for token, want := range map[string]string{"rk_abc": "rk_", "rk_live_abc": "rk_live_", "zq47.x": "zq47", "9//9x": "9//9"} {
		if got := inForce().label(token); got != want {
			t.Errorf("label(%q) = %q with declared shapes, not %q", token, got, want)
		}
	}
}

// patternShape detects top-level alternations and nested unbounded repetitions.
func TestPatternShape(t *testing.T) {
	for _, c := range []struct {
		pattern             string
		alternation, nested bool
	}{
		{`ab|cd`, true, false}, {`ab(?:x|y)`, false, false}, {`ab(c+)+`, false, true}, {`ab(c{2,})*`, false, true},
		{`ab(c+){2}`, false, false}, {`ab(c{2,3})+`, false, false}, {`ab[|(]+`, false, false}, {`ab\|cd`, false, false},
		{`ab((c+)d)+`, false, true}, {`ab(c+)d+`, false, false},
		// Python str.isdigit accepts Unicode superscript digits such as U+00B2.
		{"ab(c{" + string(rune(0x00b2)) + ",})*", false, true}, {`ab(c{,})*`, false, false}, {`ab(c{x,})*`, false, false},
	} {
		if alternation, nested := patternShape(c.pattern); alternation != c.alternation || nested != c.nested {
			t.Errorf("patternShape(%q) = %v, %v", c.pattern, alternation, nested)
		}
	}
}

// TestNarrowedPatternsMatchTheSame compiles each pattern as written and as narrowRE2 rewrites it, and checks that both find the same
// matches and groups in every probe text, under case-insensitivity too.
func TestNarrowedPatternsMatchTheSame(t *testing.T) {
	var probes []string
	for r := rune(0); r < 0x80; r++ {
		probes = append(probes, string(r))
	}
	for _, r := range []rune{0x85, 0xa0, 0xdf, 0xe9, 0x130, 0x131, 0x17f, 0x1680, 0x1e9e, 0x2000, 0x200a, 0x2028, 0x2126, 0x212a, 0x212b,
		0x3000, 0xfeff, 0xfffd, 0x10ffff} {
		probes = append(probes, string(r))
	}
	probes = append(probes, "tok_  abc def", "aXb y", "AyxK\tz", "ızİkſ", "key=Kelvin K", "ab\ncd", "x\u00a0yx", "a1_b-2", "eyx ix")
	for _, c := range []struct {
		pattern string
		options regexp2.RegexOptions
	}{
		{`\S`, prefixOptions}, {`\W`, prefixOptions}, {`\D`, prefixOptions}, {`(?i)\S`, prefixOptions}, {`(?i)\W`, prefixOptions},
		{`(?i)\D`, prefixOptions}, {`\W`, prefixOptions | regexp2.IgnoreCase}, {`(?-i:\W)\W`, prefixOptions | regexp2.IgnoreCase},
		{`[\S]`, prefixOptions}, {`[a\S]`, prefixOptions}, {`[^\S\n]`, prefixOptions}, {`(?i)[^\S\n]`, prefixOptions},
		{`[\W_]`, prefixOptions}, {`(?i)[\W_]`, prefixOptions}, {`(?i)[\Wk]`, prefixOptions}, {`(?i)[\Wi]`, prefixOptions},
		{`(?i)[^\W]`, prefixOptions}, {`[\D.]`, prefixOptions}, {`(?i)[\D.]`, prefixOptions}, {`[\S\W]`, prefixOptions},
		{`(?i)[^\S\W]`, prefixOptions}, {`(?i)[^\W\d]`, prefixOptions}, {`[[:^alpha:]]`, prefixOptions}, {`(?i)[[:^alpha:]0]`, prefixOptions},
		{`(?i)[[:^lower:]]`, prefixOptions}, {`(?i)[^[:^space:]]`, prefixOptions}, {`(?i)[[:^alpha]x]`, prefixOptions},
		{`[\S-[x]]`, prefixOptions}, {`(?i)[\S-[x]]`, prefixOptions}, {`(?i)[\W-[aeiou]]`, prefixOptions},
		{`(?i)[^\W-[aeiou]]`, prefixOptions}, {`(?i)[a\W-[A]]`, prefixOptions},
		{`[a-\x{10FFFF}]`, prefixOptions}, {`[\x{80}-\x{10FFFF}]+`, prefixOptions}, {`[^\x{80}-\x{10FFFF}]`, prefixOptions},
		{`(?i:[\S])x`, prefixOptions}, {"(?x) \\S # c [", prefixOptions}, {`\\S\S`, prefixOptions}, {`\c[\S`, prefixOptions},
		{`tok_\s*(\S+)`, prefixOptions}, {`(?<=\S)x`, prefixOptions}, {`(?i)(?<=[\W-[aeiou]])x`, prefixOptions},
		{`(?i)y(?=[\W-[aeiou]])`, prefixOptions}, {`(?i)[\W-[aeiou]]+x`, prefixOptions}, {`(?#\S[)\S`, prefixOptions},
		{`(?<word>\w+)\W(?P=word)`, regexp2.RE2}, {`(?i)(?:\s*\S){2}`, prefixOptions},
		{`(?i)(?(?=a)\W|[\Wx])`, prefixOptions}, {`(?i)(?(?=a)[^\S\n]|[\S-[y]])`, prefixOptions}, {`[\Dx]`, prefixOptions},
		{`(?i)[\Dx]`, prefixOptions}, {`[\S\t\n\r]`, prefixOptions}, {`(?i)[\S\t\n\r]`, prefixOptions}, {`(?i)[\Wa-z0-9_]`, prefixOptions},
		{`(?i)[\WB]`, prefixOptions}, {`(?i)[\x{80}-\x{10FFFF}]`, prefixOptions}, {`(?i)[^\x{80}-\x{10FFFF}]`, prefixOptions},
		{`(?i)[^\Wk]`, prefixOptions}, {`(?i)[\W\p{Lu}]`, prefixOptions},
		{`(?i)[\WJL]`, prefixOptions}, {`(?i)[\WJL]+x`, prefixOptions}, {`(?i)[A-JL-Z\x{2100}-\x{3200}]`, prefixOptions},
		{`(?i)a\D+`, prefixOptions}, {`(?i)(?(?=a)\D|x)`, prefixOptions},
	} {
		narrow := narrowRE2(c.pattern, c.options)
		written, err := regexp2.Compile(c.pattern, c.options)
		if err != nil {
			t.Fatalf("%q does not compile: %v", c.pattern, err)
		}
		rewritten, err := regexp2.Compile(narrow, c.options)
		if err != nil {
			t.Fatalf("%q narrowed to %q, which does not compile: %v", c.pattern, narrow, err)
		}
		for _, probe := range probes {
			want, _ := written.FindStringMatch(probe)
			got, _ := rewritten.FindStringMatch(probe)
			if (want == nil) != (got == nil) || want != nil && (want.RuneIndex != got.RuneIndex || want.RuneLength != got.RuneLength ||
				want.GroupCount() != got.GroupCount()) {
				t.Errorf("%q and its narrowed %q differ on %q: %v, %v", c.pattern, narrow, probe, want, got)
				continue
			}
			for i := 1; want != nil && i < want.GroupCount(); i++ {
				if nth(want, i) != nth(got, i) {
					t.Errorf("%q and its narrowed %q capture %q and %q in group %d of %q", c.pattern, narrow, nth(want, i), nth(got, i), i,
						probe)
				}
			}
		}
	}
}

// TestNarrowingLeavesNarrowPatterns checks which patterns narrowRE2 rewrites: the built-in token patterns and narrow classes stay as
// written, and the wide shorthands become the negated classes of what they leave out.
func TestNarrowingLeavesNarrowPatterns(t *testing.T) {
	for _, pattern := range prefixPatterns {
		if got := narrowRE2(pattern, prefixOptions); got != pattern {
			t.Errorf("built-in %q narrowed to %q", pattern, got)
		}
	}
	for pattern, want := range map[string]string{
		`ab_\S+`:                 `ab_[^\s]+`,
		`ab_\W\D`:                `ab_[^\w][^\d]`,
		`(?i)ab_\W`:              `(?i)ab_[^0-9A-JL-RT-Z_a-jl-rt-z]`,
		`ab_[\S]`:                `ab_[^\x{9}-\x{a}\x{c}-\x{d}\x{20}]`,
		`ab_[^\S\n]`:             `ab_[^\S\n]`,
		`ab_[\x{80}-\x{10FFFF}]`: `ab_[^\x{0}-\x{7f}]`,
		`ab_[a-z\s]{8,}`:         `ab_[a-z\s]{8,}`,
		`ab_\\S`:                 `ab_\\S`,
		`(?i)ab_[\S-[x]]`:        `(?i)ab_(?:(?=[\s\S-[x]])(?-i:[^\x{9}-\x{a}\x{c}-\x{d}\x{20}]))`,
		`(?i)ab_[^\S\W]`:         `(?i)ab_` + re2Never,
		`(?i)ab_[z-\W]`:          `(?i)ab_[z-\W]`,
		`(?i)ab_\D`:              `(?i)ab_` + re2FoldedNonDigits(),
	} {
		if got := narrowRE2(pattern, prefixOptions); got != want {
			t.Errorf("narrowRE2(%q) = %q, not %q", pattern, got, want)
		}
	}
}

// TestFoldedNonDigitsMatchAsRegexp2Does checks re2FoldedNonDigits against regexp2 compiling \D case-insensitively in RE2 mode on every
// rune up to U+1FFFF, past the last rune with a case orbit, and on the last runes.
func TestFoldedNonDigitsMatchAsRegexp2Does(t *testing.T) {
	written := regexp2.MustCompile(`(?i)\A\D\z`, prefixOptions)
	rewritten := regexp2.MustCompile(`(?i)\A`+re2FoldedNonDigits()+`\z`, prefixOptions)
	for _, span := range [][2]rune{{0, 0xd7ff}, {0xe000, 0x1ffff}, {0x10fffe, 0x10ffff}} {
		for r := span[0]; r <= span[1]; r++ {
			want, _ := written.MatchString(string(r))
			got, _ := rewritten.MatchString(string(r))
			if want != got {
				t.Fatalf("(?i)\\D matches U+%04X: %v, its rewrite: %v", r, want, got)
			}
		}
	}
}
