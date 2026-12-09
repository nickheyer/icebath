package detect

import (
	"strings"
	"testing"
	"time"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A Python pattern compiled as the rule tables compile theirs, with a generous bound on each match so a pattern that backtracks without
// end fails its test with an error instead of holding the run
func pythonRegexp(t *testing.T, pattern string) *regexp2.Regexp {
	t.Helper()
	re, err := regexp2.Compile(dialect(pattern), regexp2.IgnoreCase|regexp2.Singleline)
	if err != nil {
		t.Fatalf("%q does not compile as %q: %v", pattern, dialect(pattern), err)
	}
	re.MatchTimeout = 30 * time.Second
	return re
}

// Whether the compiled pattern matches somewhere in text, failing the test when the match ran out of its bound
func pythonMatches(t *testing.T, re *regexp2.Regexp, text string) bool {
	t.Helper()
	ok, err := re.MatchString(text)
	if err != nil {
		t.Fatalf("%.60q: %v", text, err)
	}
	return ok
}

func TestDialectRewritesPythonSyntax(t *testing.T) {
	for _, c := range []struct{ python, want string }{
		{`a*+`, `(?>a*)`},
		{`a++`, `(?>a+)`},
		{`a?+`, `(?>a?)`},
		{`a{2,3}+`, `(?>a{2,3})`},
		{`a{2}+`, `(?>a{2})`},
		{`a{2,}+b`, `(?>a{2,})b`},
		{`(?:ab|c)*+d`, `(?>(?:ab|c)*)d`},
		{`x(?:a(?:b)++)*+`, `x(?>(?:a(?>(?:b)+))*)`},
		{`[^)]++`, `(?>[^)]+)`},
		{`[]a]*+`, `(?>[\]a]*)`},
		{`\d++`, `(?>\d+)`},
		{`\x41++`, `(?>\x41+)`},
		{`\.\.?+/`, `\.(?>\.?)/`},
		{`é++`, `(?>é+)`},
		{`a*?b+?c??d{1,2}?`, `a*?b+?c??d{1,2}?`},
		{`a{,3}`, `a{0,3}`},
		{`a{,}`, `a{0,}`},
		{`a{x}b{}`, `a\{x}b\{}`},
		{`(?P<name>x)(?P=name)`, `(?<name>x)\k<name>`},
		{`x\Z`, `x\z`},
		{`\u200b\U000e0001`, `\x{200b}\x{000e0001}`},
		{`[\u2000-\u200a]`, `[\x{2000}-\x{200a}]`},
		{`a(?#note)++`, `(?>a+)`},
		{`[[]`, `[\[]`},
		{`[^]x]`, `[^\]x]`},
		{`\_\é`, `_é`},
		{`(?u)x`, `x`},
		{`(?i)x(?-i:Y)`, `(?i)x(?-i:Y)`},
		{`(?<!\bgit)(?<=a)(?=b)(?!c)(?>d)`, `(?<!` + wordBoundary + `git)(?<=a)(?=b)(?!c)(?>d)`},
		{`\0\012\1`, `\0\012\1`},
		{`\s`, `[` + strs.SpaceClass + `]`},
		{`\S++`, `(?>[^` + strs.SpaceClass + `]+)`},
		{`[^\s;]`, `[^` + strs.SpaceClass + `;]`},
		{`[^\S\n]`, `[^` + nonSpaceClass + `\n]`},
	} {
		if got := dialect(c.python); got != c.want {
			t.Errorf("dialect(%q) = %q, want %q", c.python, got, c.want)
		}
	}
}

func TestDialectMatchesWhatPythonMatches(t *testing.T) {
	for _, c := range []struct {
		pattern, text string
		want          bool
	}{
		// Python's \s holds the four separators U+001C to U+001F, which str.isspace also counts as blanks
		{`a\sb`, "a\x1cb", true},
		{`a\sb`, "a　b", true},
		{`a\Sb`, "a\x1fb", false},
		{`a\Sb`, "aéb", true},
		{`^[^\S\n]+$`, " \t\x1d ", true},
		{`^[^\S\n]+$`, " \n ", false},
		{`^[^\S\n]+$`, " x", false},
		{`^[\s\S]+$`, "a\n\x00\U0001F600", true},
		{`(?<![<\S])0<`, " 0<", true},
		{`(?<![<\S])0<`, "x0<", false},
		// A possessive run gives nothing back, not even an alternative it chose inside
		{`^a*+a`, "aaa", false},
		{`^(?:a|ab)++c`, "abc", false},
		{`^(?:ab|a)++c`, "abc", true},
		{`^[a-z]++[a-z]`, "abc", false},
		// The case-sensitive group keeps its case under the case folding the tables compile with
		{`(?-i:-D)\b`, "branch -D x", true},
		{`(?-i:-D)\b`, "branch -d x", false},
		{`x\Z`, "x\n", false},
		{`x$`, "x\n", true},
		{`(?P<q>['"])a(?P=q)`, `"a"`, true},
		{`(?P<q>['"])a(?P=q)`, `"a'`, false},
		{`a{,2}c`, "aac", true},
		{`^a{,2}c`, "aaac", false},
		{`a{x}`, "a{x}", true},
		{`[[]x`, "[x", true},
	} {
		if got := pythonMatches(t, pythonRegexp(t, c.pattern), c.text); got != c.want {
			t.Errorf("%q on %q = %v, want %v (as %q)", c.pattern, c.text, got, c.want, dialect(c.pattern))
		}
	}
}

func TestPossessiveRunsStayLinear(t *testing.T) {
	// Nested runs, which split a failing input again in exponentially many ways unless each run is possessive
	re := pythonRegexp(t, `^(?:[a-w]++\s*+)*+x`)
	if pythonMatches(t, re, strings.Repeat("a", 5000)+"!") {
		t.Fatal("a run without x matched")
	}
	if pythonMatches(t, re, strings.Repeat("ab ", 2000)+"y") {
		t.Fatal("a run of words without x matched")
	}
	if !pythonMatches(t, re, strings.Repeat("ab ", 2000)+"x") {
		t.Fatal("a run of words ending in x did not match")
	}
}

func TestNonSpaceClassIsTheComplementOfSpace(t *testing.T) {
	re := pythonRegexp(t, `^[\S]$`)
	for _, r := range []rune{0, '\t', '\n', 0x1c, 0x1f, ' ', '!', 0x84, 0x85, 0xa0, 0xa1, 0x1680, 0x2000, 0x200a, 0x200b, 0x2028, 0x2029,
		0x202f, 0x205f, 0x3000, 0x3001, 0x10ffff} {
		if got := pythonMatches(t, re, string(r)); got == strs.Space(r) {
			t.Errorf("U+%04X: \\S in a class is %v, strs.Space is %v", r, got, strs.Space(r))
		}
	}
}

func TestCompileKeepsMatchersAndFoldsCase(t *testing.T) {
	matcher := func(l shell.Lexer, text string) bool { return text == "hit" }
	rules := compile([]rule{
		{pattern: `abc.d`, description: "pattern"},
		{description: "matcher", match: matcher},
	})
	if rules[0].re == nil || rules[0].match != nil || rules[0].description != "pattern" {
		t.Fatalf("pattern rule compiled as %+v", rules[0])
	}
	if !matches(rules[0].re, "ABC\nD") {
		t.Error("the compiled rule neither folds case nor reaches across lines")
	}
	if matches(rules[0].re, "abd") {
		t.Error("the compiled rule matched text without its pattern")
	}
	if rules[1].re != nil || rules[1].match == nil || rules[1].description != "matcher" || !rules[1].match(shell.Lexer{}, "hit") {
		t.Fatalf("matcher rule compiled as %+v", rules[1])
	}
}
