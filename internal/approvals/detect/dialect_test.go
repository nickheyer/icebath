package detect

import (
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// pythonRegexp compiles a Python-syntax regex with rule-table options and a test timeout to catch catastrophic backtracking.
func pythonRegexp(t *testing.T, pattern string) *regexp2.Regexp {
	t.Helper()
	re, err := regexp2.Compile(dialect(pattern), regexp2.IgnoreCase|regexp2.Singleline)
	if err != nil {
		t.Fatalf("%q does not compile as %q: %v", pattern, dialect(pattern), err)
	}
	re.MatchTimeout = 30 * time.Second
	return re
}

// pythonMatches runs re against text and fails the test on timeout or error.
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
		{`[^\S\n]`, `[` + strs.SpaceClass + `-[\n]]`},
		{`[^\S]`, `[` + strs.SpaceClass + `]`},
		{`[\S\n]`, `(?:[^` + strs.SpaceClass + `]|[\n])`},
		{`[\s\S]`, `[\s\S]`},
		{`[^\s\S]`, `(?:(?!))`},
		{`[^\W]`, `[` + wordClass + `]`},
		{`[^\Wa]`, `(?:(?![a])[` + wordClass + `])`},
		{`[\Wa]`, `(?:[^` + wordClass + `]|[a])`},
		{`[^\S\W^]`, `(?:(?=[` + wordClass + `])[` + strs.SpaceClass + `-[\^]])`},
		{`[\u2600-\u27BF]`, `[\x{2600}-\x{27BF}]`},
		{`[\U00020000-\U0002ffff]`, `(?-i:[\x{20000}-\x{2ffff}])`},
		{`[^\U00020000-\U0002ffff]`, `(?-i:[^\x{20000}-\x{2ffff}])`},
		{`[x\U00020000-\U0002ffff]`, `(?:[x]|(?-i:[\x{20000}-\x{2ffff}]))`},
		{`[^x\U00020000-\U0002ffff]`, `(?:(?!(?-i:[\x{20000}-\x{2ffff}]))[^x])`},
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
		// Python's \s includes U+001C..U+001F separators, matching str.isspace.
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
		{`(?<=[^\S\n])x`, "\tx", true},
		{`(?<=[^\S\n])x`, "\nx", false},
		{`^[^\s\S]*$`, "", true},
		{`[^\s\S]`, "a \n", false},
		// A negated class with \W folds the case of its other members like any class.
		{`^[^\Wa]+$`, "bcd_9", true},
		{`^[^\Wa]+$`, "bAd", false},
		{`^[^\Wa]+$`, "b d", false},
		{`(?<=[^\Wa])x`, "bx", true},
		{`(?<=[^\Wa])x`, "Ax", false},
		{`^[\Wa]+$`, " A-", true},
		{`^[\Wa]+$`, "b", false},
		// A range across most of Unicode still folds case: the Kelvin sign in it is another case of k.
		{`^[\x80-\U0010ffff]+$`, "é一\U0001F600k", true},
		{`^[\x80-\U0010ffff]$`, "a", false},
		{`^[^\x80-\U0010ffff]+$`, "ab", true},
		{`^[^\x80-\U0010ffff]$`, "K", false},
		{`^[^\x80-\U0010ffff]$`, "é", false},
		// Possessive quantifiers do not backtrack into earlier alternatives.
		{`^a*+a`, "aaa", false},
		{`^(?:a|ab)++c`, "abc", false},
		{`^(?:ab|a)++c`, "abc", true},
		{`^[a-z]++[a-z]`, "abc", false},
		// Inline (?-i:...) overrides outer case-insensitive compilation.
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
	// Nested quantifiers require possessive conversion to avoid exponential backtracking on failing inputs.
	re := pythonRegexp(t, `^(?:[a-w]++\s*+)*+x`)
	if pythonMatches(t, re, strings.Repeat("a", 5000)+"!") {
		t.Fatal("matched run without trailing x")
	}
	if pythonMatches(t, re, strings.Repeat("ab ", 2000)+"y") {
		t.Fatal("matched word run without trailing x")
	}
	if !pythonMatches(t, re, strings.Repeat("ab ", 2000)+"x") {
		t.Fatal("did not match word run ending in x")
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

func TestWideRangesMatchLikeWholeRanges(t *testing.T) {
	type pair struct {
		python      string
		apart, held *regexp2.Regexp
	}
	var pairs []pair
	for _, c := range []struct{ python, whole string }{
		{`[\x80-\U0010ffff]`, `[\x{80}-\x{10ffff}]`},
		{`[^_\u0100-\uffff]`, `[^_\x{100}-\x{ffff}]`},
	} {
		split := dialect(c.python)
		if !strings.Contains(split, `(?-i:`) {
			t.Fatalf("dialect(%q) = %q keeps the range whole", c.python, split)
		}
		pairs = append(pairs, pair{c.python, regexp2.MustCompile(`\A`+split+`\z`, regexp2.IgnoreCase),
			regexp2.MustCompile(`\A`+c.whole+`\z`, regexp2.IgnoreCase)})
	}
	runs := cased()
	differ := 0
	for r := rune(0); r <= unicode.MaxRune && differ < 20; r++ {
		if r >= 0xd800 && r <= 0xdfff {
			continue
		}
		if unicode.SimpleFold(r) != r || unicode.ToLower(r) != r || unicode.ToUpper(r) != r || unicode.ToTitle(r) != r {
			if !slices.ContainsFunc(runs, func(s stretch) bool { return s.lo < r && r < s.hi }) {
				differ++
				t.Errorf("U+%04X has another case and sits outside every cased stretch", r)
			}
		}
		for _, p := range pairs {
			apart, err := p.apart.MatchRunes([]rune{r})
			if err != nil {
				t.Fatalf("%q on U+%04X: %v", p.python, r, err)
			}
			held, err := p.held.MatchRunes([]rune{r})
			if err != nil {
				t.Fatalf("%q on U+%04X: %v", p.python, r, err)
			}
			if apart != held {
				differ++
				t.Errorf("%q on U+%04X = %v, and %v with the range left whole", p.python, r, apart, held)
			}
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
		t.Error("compiled rule failed case-insensitive multiline match")
	}
	if matches(rules[0].re, "abd") {
		t.Error("compiled rule matched unrelated text")
	}
	if rules[1].re != nil || rules[1].match == nil || rules[1].description != "matcher" || !rules[1].match(shell.Lexer{}, "hit") {
		t.Fatalf("matcher rule compiled as %+v", rules[1])
	}
}
