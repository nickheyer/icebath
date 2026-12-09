package redact

import (
	"encoding/base64"
	"strings"
	"testing"
)

// A mask that shows what it was given, so a test sees each span a pass masked
func spanMask(token string) string {
	return "<" + token + ">"
}

const (
	sendgridID     = "q7Zr4Lm9Xc2Vb5Nw8Kd3Hf"
	sendgridSecret = "Ab3dE5gH7jK9mN1pQ3sT5vX7zB9dF1hJ3kL5nP7rT9v"
	geminiKey      = "AQ.Ab8RN6xY3kQ9zLm2xY3kQ9zLm2xY3kQ9zLm2xY3kQ9zLm2xY3kQ9zLm2"
)

// Grafana Cloud token of a JSON payload: glc_ and its standard base64
func grafanaCloud(payload string) string {
	return "glc_" + base64.StdEncoding.EncodeToString([]byte(payload))
}

// Every newer token shape is one token whole: Google OAuth client secrets, access and refresh tokens, Gemini AQ. keys, Grafana service
// account and Cloud tokens, both SendGrid forms and segmented Tavily keys; a token followed by the _ or - its body class can't hold ends
// before it
func TestNewerPrefixesMatchWhole(t *testing.T) {
	for _, token := range []string{
		"GOCSPX-AbCdEfGh1234", "ya29.a0AbCdEfGhIjKlMnOpQrStUv", "ya29.c.AbCdEfGhIjKlMnOpQrStUvWx", geminiKey, "AQ." + strings.Repeat("B", 48),
		"1//0aS42YiA3ML0Entm5qgXXDNJHdAq", "glsa_AbCdEfGhIjKlMnOpQrStUvWxYz012345_0a1b2c3d",
		grafanaCloud(`{"o":"1234567","n":"stack-xx","k":"Zq9"}`), grafanaCloud(`{"o":"1","n":"stack-x","k":"k>>"}`),
		"SG." + sendgridID + "." + sendgridSecret, "SG." + sendgridID, "SG.rebound_binding_fields." + sendgridSecret,
		"tvly-abcd-efghi-A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8S9t0Qz", "ghp_AbCdEfGhIjKl1234", "AKIAABCDEFGHIJKLMNOP",
		"sk-proj-Ab3dEf6hIj9kLm2nOp5qRs8tUv", "ctx7sk-AbCdEfGhIjKl", "xapp-1-AbCdEfGhIjKl", "pk-lf-1b2c3d4e",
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

// What only looks like a token keeps: short bodies, prose, SendGrid aliases in code, a Tavily docs sample, and a glued identifier whose
// body is not opaque
func TestLookalikesKeep(t *testing.T) {
	for _, text := range []string{
		"SG.short", "        rebound = SG.rebound_binding_fields(", "value = SG.rebound_binding_fields",
		"x = SG.selector_unchanged(a)", "value = SG.REBOUND_BINDING_FIELDS", "SG.reboundBindingFieldsXX(a)",
		"tvly-your-key-here", "AQ." + strings.Repeat("B", 10), "See the AQ. section for the full project spec.",
		"pip install scikit-learn", "backup-sk-learn-config", "my-sk-a.\n", "x = 1 // 0", "glc_notbase64",
	} {
		if got := prefixPass(text, spanMask); got != text {
			t.Errorf("prefixPass(%q) = %q", text, got)
		}
		if got := Prefixed(text); got != nil {
			t.Errorf("Prefixed(%q) = %v", text, got)
		}
	}
}

// A token glued to an identifier by - or _ masks when its body is opaque or it is a Google OAuth token, which the plain matcher alone
// refuses
func TestGluedTokens(t *testing.T) {
	opaque := "sk-AbCdEfGh12345678IjKl"
	refresh := "1//0abcdefghijklmnopqrstuv"
	for text, want := range map[string]string{
		"backup-" + opaque:           "backup-" + spanMask(opaque),
		"x_" + opaque + " y":         "x_" + spanMask(opaque) + " y",
		"log-" + refresh:             "log-" + spanMask(refresh),
		"backup-sk-learn-config":     "backup-sk-learn-config",
		"word" + opaque:              "word" + opaque,
		"x-GOCSPX-abcdefgh-ijkl end": "x-" + spanMask("GOCSPX-abcdefgh-ijkl") + " end",
	} {
		if got := prefixPass(text, spanMask); got != want {
			t.Errorf("prefixPass(%q) = %q, not %q", text, got, want)
		}
	}
	if got := Prefixed("backup-" + opaque); got != nil {
		t.Errorf("Prefixed took a glued token: %v", got)
	}
}

// Prefixed gives byte spans of plain matches, left to right, in multi-byte text
func TestPrefixedByteSpans(t *testing.T) {
	text := "é ghp_AbCdEfGhIjKl1234 ü " + geminiKey
	got := Prefixed(text)
	if len(got) != 2 || text[got[0][0]:got[0][1]] != "ghp_AbCdEfGhIjKl1234" || text[got[1][0]:got[1][1]] != geminiKey {
		t.Errorf("Prefixed gave %v", got)
	}
}

// Strict reports every start of a pattern but the generic sk- one, glued or not, with the furthest end a pattern of the same first
// character reaches there, though a shorter one wins the alternation
func TestStrictFurthestEnds(t *testing.T) {
	text := "x sk_live_abcdefghij_xyz and x-ghp_AbCdEfGhIjKl1234"
	starts, ends := Strict(text)
	if len(starts) != 2 || starts[0] != 2 || ends[0] != 24 || text[starts[1]:ends[1]] != "ghp_AbCdEfGhIjKl1234" {
		t.Errorf("Strict gave %v %v", starts, ends)
	}
	if starts, _ := Strict("https://news.example/sk-hynix-to-build-new-fab"); starts != nil {
		t.Errorf("Strict took a generic sk- slug at %v", starts)
	}
}

// The generic sk- pattern matches a whole token only, and never ends on a dot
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

// Query masks the value of each credential parameter of the one list, by its name in any case, and keeps every other pair as it is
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

// Patterns registrants add join the matcher in force: one taken masks and labels its tokens, one refused gives why, a duplicate is taken
// once, and a match of an added pattern masks only when a secret could be that long and it holds no blank
func TestJoinedPatterns(t *testing.T) {
	was := inForceMatcher.Load()
	t.Cleanup(func() { inForceMatcher.Store(was) })
	added := []string{
		`acmetok-[A-Za-z0-9]{8,}`, `ab|cd`, `abc(d+)+`, `a[0-9]+`, `abc(`, `abc(?<icebathAdded>x)`, prefixPatterns[2],
		`acmetok-[A-Za-z0-9]{8,}`, `zz[0-9]{2}`, `acme [a-z]{3}`, `acmeslash-[a-z0-9]{8,}(?=/)`, `acmeglued_[A-Za-z0-9]{16,}`,
	}
	refused := joinPrefixes(added)
	for i, why := range refused {
		if want := i >= 1 && i <= 5; (why != "") != want {
			t.Errorf("pattern %q refused as %q", added[i], why)
		}
	}
	p := inForce()
	if p.added != 5 || len(p.patterns) != len(prefixPatterns)+5 {
		t.Errorf("the matcher holds %d added of %d patterns", p.added, len(p.patterns))
	}
	if got := prefixPass("key acmetok-Zq7x9LmP2 end", spanMask); got != "key <acmetok-Zq7x9LmP2> end" {
		t.Errorf("an added pattern masked as %q", got)
	}
	if got := p.label("acmetok-Zq7x9LmP2"); got != "acmetok-" {
		t.Errorf("an added token was labelled %q", got)
	}
	// A match of an added pattern too short, too long or holding a blank to mask still counts for the URL guard, whose refusal masks
	// nothing; the masking pass keeps it as it is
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
		t.Errorf("Prefixed took a lookahead pattern's text that its lookahead refuses: %v", got)
	}
	if got := Prefixed("acmeslash-abcd1234/x"); len(got) != 1 || got[0] != [2]int{0, 18} {
		t.Errorf("a lookahead pattern gave %v", got)
	}
	if got := maskSplit("key: \x1b[32macmetok-Zq7x"+zeroWidth+"9LmP2\x1b[0m", spanMask, p); got != "key: \x1b[32m<acmetok-Zq7x9LmP2>\x1b[0m" {
		t.Errorf("a split added token masked as %q", got)
	}
	if starts, _ := Strict("x-acmeglued_AbCdEfGh12345678"); len(starts) != 1 || starts[0] != 2 {
		t.Errorf("Strict missed a glued added token: %v", starts)
	}
	joinPrefixes(nil)
	if inForce().added != 0 || Prefixed("key acmetok-Zq7x9LmP2") != nil {
		t.Errorf("an added pattern stayed in force after its registrant left")
	}
}

// A pattern joins the token matcher only when it stays whole in the sum, and one refused keeps none of the others out of force. Refused,
// each with the reason it would break or change the sum: an unclosed class, which compiles wrapped as the wrapper's own text; a trailing
// backslash and a class opened at the end, which do not compile as written; free spacing whose comment would take in every pattern after
// it; an unclosed comment; a named group, which another registrant could name too; and a group captured for a number that refers back to
// it or a condition on it, as the number would point at another pattern's group in the sum. Taken: an inline flag scoped to its group and
// a comment closed where it is written
func TestJoinableKeepsTheSumWhole(t *testing.T) {
	was := inForceMatcher.Load()
	t.Cleanup(func() { inForceMatcher.Store(was) })
	const unreadable, captures = "It is not a regular expression the token matcher reads", "It captures a group"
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
	why := joinPrefixes(added)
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
			t.Errorf("a token of %q masked as %q", c.expr, got)
		}
	}
	if p := inForce(); p.added != len(taken) {
		t.Errorf("the matcher holds %d added patterns, not %d", p.added, len(taken))
	}
}

// The trailing guard of a branch refuses _ and - after a token only when its body class takes them
func TestTrailingGuard(t *testing.T) {
	for pattern, want := range map[string]string{
		`ghp_[A-Za-z0-9]{10,}`:                      `(?![A-Za-z0-9])`,
		`glpat-[A-Za-z0-9_\-]{10,}`:                 `(?![A-Za-z0-9_-])`,
		`fal_[A-Za-z0-9_-]{10,}`:                    `(?![A-Za-z0-9_-])`,
		`xox[baprs]-[A-Za-z0-9-]{10,}`:              `(?![A-Za-z0-9-])`,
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
		t.Errorf("lastClass gave %q for a class opening on ]", got)
	}
}

// A literal is what every match starts with: up to the first metacharacter, without a last character a quantifier makes optional
func TestLiteral(t *testing.T) {
	for pattern, want := range map[string]string{
		`ghp_[A-Za-z0-9]{10,}`: "ghp_", `SG\.x`: "SG", `ya29\.(?:[a-z]\.)?`: "ya29", `1//0[a-z]`: "1//0", `xapp-\p{Nd}+-`: "xapp-",
		`am_(?:org_)?`: "am_", `ab?c`: "a", `abc*`: "ab", `ab+c`: "ab", `abc{0,2}`: "ab", `acmetok`: "acmetok", `\$abc`: "",
	} {
		if got := literal(pattern); got != want {
			t.Errorf("literal(%q) = %q, not %q", pattern, got, want)
		}
	}
	for _, lit := range carriedMatcher.literals {
		if len(lit) < 2 {
			t.Errorf("a carried pattern has the literal %q", lit)
		}
	}
	for token, want := range map[string]string{
		"ghp_x": "ghp_", "sk_live_abc": "sk_live_", "sk_abc": "sk_", "SG.abc": "SG", "ctx7sk-a": "ctx7sk-", "nothing": "",
	} {
		if got := carriedMatcher.label(token); got != want {
			t.Errorf("label(%q) = %q, not %q", token, got, want)
		}
	}
}

// The shape test finds an alternation outside every group and an unbounded repeat of a group that itself repeats without bound
func TestPatternShape(t *testing.T) {
	for _, c := range []struct {
		pattern             string
		alternation, nested bool
	}{
		{`ab|cd`, true, false}, {`ab(?:x|y)`, false, false}, {`ab(c+)+`, false, true}, {`ab(c{2,})*`, false, true},
		{`ab(c+){2}`, false, false}, {`ab(c{2,3})+`, false, false}, {`ab[|(]+`, false, false}, {`ab\|cd`, false, false},
		{`ab((c+)d)+`, false, true}, {`ab(c+)d+`, false, false},
		// A count is digits as Python's str.isdigit reads them, a superscript two among them, and none at all is no count
		{"ab(c{" + string(rune(0x00b2)) + ",})*", false, true}, {`ab(c{,})*`, false, false}, {`ab(c{x,})*`, false, false},
	} {
		if alternation, nested := patternShape(c.pattern); alternation != c.alternation || nested != c.nested {
			t.Errorf("patternShape(%q) = %v, %v", c.pattern, alternation, nested)
		}
	}
}
