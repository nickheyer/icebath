package redact

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dlclark/regexp2/v2"
)

// Maximum runtime budget for adversarial linear-time regression tests (actual linear runs take <=20ms).
const linearBound = 20 * time.Second

// linearRun fails the test if run exceeds linearBound.
func linearRun(t *testing.T, what string, run func()) {
	t.Helper()
	start := time.Now()
	run()
	if took := time.Since(start); took > linearBound {
		t.Errorf("%s took %v", what, took)
	}
}

// sub splices replacements by byte span across multibyte UTF-8 and invalid UTF-8 bytes.
func TestSubSplicesByByteSpans(t *testing.T) {
	re := regexp2.MustCompile(`k(?<n>[0-9]+)`, regexp2.None)
	got := sub(re, "é k12 ü k3 \xff k45", func(m *regexp2.Match) string {
		n, _, _ := group(m, "n")
		if n == "3" {
			return m.String()
		}
		return "<" + n + ">"
	})
	if want := "é <12> ü k3 \xff <45>"; got != want {
		t.Errorf("sub gave %q, not %q", got, want)
	}
	if text := "nothing \xff here"; sub(re, text, func(*regexp2.Match) string { return "x" }) != text {
		t.Errorf("sub modified non-matching text")
	}
}

// full tests all alternation branches against both ends while preserving compile options and unanchored search on .re.
func TestFullMatchesTheWholeText(t *testing.T) {
	alternatives := wholeOf(`a|ab`, regexp2.None)
	if !full(alternatives, "ab") {
		t.Errorf("full rejected ab for alternation a|ab")
	}
	if full(alternatives, "abc") || full(alternatives, "ab\n") || full(alternatives, "") {
		t.Errorf("full matched partial/trailing text")
	}
	if found, _ := alternatives.re.MatchString("xx ab yy"); !found {
		t.Errorf("unanchored search failed on whole.re")
	}
	if !full(wholeOf(`secret`, regexp2.IgnoreCase), "SeCrEt") {
		t.Errorf("full dropped IgnoreCase option")
	}
	posix := wholeOf(`[[:digit:]]+`, regexp2.RE2)
	if !full(posix, "123") || full(posix, "d:]") {
		t.Errorf("full dropped RE2 option")
	}
	if full(wholeOf(`[[:digit:]]+`, regexp2.None), "123") {
		t.Errorf("pattern without RE2 option matched POSIX class")
	}
	commented := wholeOf("ab # a comment", regexp2.IgnorePatternWhitespace)
	if !full(commented, "ab") || full(commented, "ab # a comment") {
		t.Errorf("full failed on free-spacing pattern ending with a comment")
	}
	inline := wholeOf("(?x) ab # a comment")
	if !full(inline, "ab") {
		t.Errorf("full failed on inline (?x) pattern ending with a comment")
	}
}

// group returns matched text and byte offsets for named and numbered groups, and -1 for unmatched groups.
func TestGroupGivesTextAndByteSpan(t *testing.T) {
	re := regexp2.MustCompile(`(?<word>[a-z]+)(?<digits>[0-9]+)?`, regexp2.None)
	m, _ := re.FindStringMatch("ü abc")
	if text, start, end := group(m, "word"); text != "abc" || start != 3 || end != 6 {
		t.Errorf("group gave %q at %d to %d", text, start, end)
	}
	if text, start, end := group(m, "digits"); text != "" || start != -1 || end != -1 {
		t.Errorf("unmatched group returned %q [%d, %d)", text, start, end)
	}
	if text, start, _ := group(m, "0"); text != "abc" || start != 3 {
		t.Errorf("group 0 gave %q at %d", text, start)
	}
	numbered := regexp2.MustCompile(`([a-z]+)-([0-9]+)`, regexp2.None)
	m, _ = numbered.FindStringMatch("x ab-12")
	if text, start, end := group(m, "2"); text != "12" || start != 5 || end != 7 {
		t.Errorf("numbered group gave %q at %d to %d", text, start, end)
	}
}

// pyCase folds 'i'/'I' to include Turkish 'ı' and 'İ' in literals and classes while preserving escapes, comments, and (?-i:...).
func TestPyCaseFoldsTheTurkishI(t *testing.T) {
	const turkish = `[iI\x{131}\x{130}]`
	for expr, want := range map[string]string{
		`mariadb`:                  `mar` + turkish + `adb`,
		`[a-z0-9]+`:                `[a-z0-9\x{131}\x{130}]+`,
		`[^A-Z_]`:                  `[^A-Z_\x{131}\x{130}]`,
		`[\x30-\x7e]`:              `[\x30-\x7e\x{131}\x{130}]`,
		`[0-9_.\\-]`:               `[0-9_.\\-]`,
		`[A-Za-z0-9.-]+`:           `[A-Za-z0-9.\x{131}\x{130}-]+`,
		`[^i-]`:                    `[^i\x{131}\x{130}-]`,
		`[i\-]`:                    `[i\-\x{131}\x{130}]`,
		`[i+--]`:                   `[i+--\x{131}\x{130}]`,
		`[\di-]`:                   `[\di\x{131}\x{130}-]`,
		`[]i]`:                     `[]i\x{131}\x{130}]`,
		`\x{69}\x49\.\p{Lu}\k<id>`: turkish + turkish + `\.\p{Lu}\k<id>`,
		`(?<icebathAdded>id)`:      `(?<icebathAdded>` + turkish + `d)`,
		`(?(sig)a|b)(?'id'x)`:      `(?(sig)a|b)(?'id'x)`,
		`(?#a comment, i)x`:        `(?#a comment, i)x`,
		`(?-i:id)i(?:I)`:           `(?-i:id)` + turkish + `(?:` + turkish + `)`,
		`(?<!id)x(?<=i)(?=i)`:      `(?<!` + turkish + `d)x(?<=` + turkish + `)(?=` + turkish + `)`,
		`(?i)login|(?P<n>a)(?P=n)`: `(?i)log` + turkish + `n|(?P<n>a)(?P=n)`,
		`[[:alpha:]i]`:             `[[:alpha:]i\x{131}\x{130}]`,
		`(?(?=x)i|y)`:              `(?(?=x)` + turkish + `|y)`,
		`(?I)i`:                    `(?I)` + turkish,
		`(?-I)i(?+i)i`:             `(?-I)i(?+i)` + turkish,
		`(?-m+i:i)I`:               `(?-m+i:` + turkish + `)` + turkish,
		`(?S-I:i)i`:                `(?S-I:i)` + turkish,
		`ab[`:                      `ab[`,
	} {
		if got := pyCase(expr); got != want {
			t.Errorf("pyCase(%q) = %q, not %q", expr, got, want)
		}
	}
	dotless, dotted := string(rune(0x131)), string(rune(0x130))
	scheme := regexp2.MustCompile(pyCase(`\Amariadb(?:\+[a-z0-9]+)?\z`), regexp2.IgnoreCase)
	for _, name := range []string{"mariadb", "MARIADB", "MAR" + dotted + "ADB", "mar" + dotless + "adb", "mariadb+dr" + dotless + "ver"} {
		if ok, _ := scheme.MatchString(name); !ok {
			t.Errorf("folded scheme rejected %q", name)
		}
	}
	if ok, _ := scheme.MatchString("marxadb"); ok {
		t.Errorf("folded scheme matched marxadb")
	}
	// Trailing hyphen inside a character class stays literal alongside the Turkish I characters.
	host := regexp2.MustCompile(pyCase(`\A[A-Za-z0-9.-]+\z`), regexp2.IgnoreCase)
	for _, name := range []string{"prod-01.westus.logic.cloud.example", "a-b", "s" + dotless + "te-1." + dotted + "o"} {
		if ok, _ := host.MatchString(name); !ok {
			t.Errorf("folded host class rejected %q", name)
		}
	}
	for _, other := range []string{"a/b", "a:b", "a?b", "a=b", "a_b", "a@b"} {
		if ok, _ := host.MatchString(other); ok {
			t.Errorf("folded host class matched %q", other)
		}
	}
	negated := regexp2.MustCompile(pyCase(`\A[^a-z]\z`), regexp2.IgnoreCase)
	for _, r := range []string{dotless, dotted, "I"} {
		if ok, _ := negated.MatchString(r); ok {
			t.Errorf("negated class matched %q", r)
		}
	}
	login := regexp.MustCompile(pyCase(`(?i)^login$`))
	if !login.MatchString("LOG"+dotted+"N") || !login.MatchString("log"+dotless+"n") || login.MatchString("logon") {
		t.Errorf("folded Go regexp misclassified login")
	}
	kept := regexp2.MustCompile(pyCase(`\A(?-i:i)\z`), regexp2.IgnoreCase)
	if ok, _ := kept.MatchString(dotted); ok {
		t.Errorf("(?-i:i) matched dotted I")
	}
	// Option letters in either case and a + that turns options back on compile as written and fold only where folding is on.
	again := regexp2.MustCompile(pyCase(`\A(?-I)i(?+I)i\z`), regexp2.IgnoreCase)
	if ok, _ := again.MatchString("i" + dotted); !ok {
		t.Errorf("(?-I)i(?+I)i rejected i followed by dotted I")
	}
	for _, other := range []string{dotted + "i", "Ii"} {
		if ok, _ := again.MatchString(other); ok {
			t.Errorf("(?-I)i(?+I)i matched %q", other)
		}
	}
}

// runes maps rune-based matches back to exact byte offsets and preserves lookbehinds across resume offsets.
func TestRunesMapMatchesToBytes(t *testing.T) {
	s := textRunes("ü-ab ab")
	re := regexp2.MustCompile(`(?<!-)ab`, regexp2.None)
	m := s.find(re, 0)
	if m == nil {
		t.Fatal("no match")
	}
	if start, end := s.span(&m.Capture); s.text[start:end] != "ab" || start != 6 {
		t.Errorf("span gave %d to %d", start, end)
	}
	if s.find(re, 2) == nil || s.find(re, 2).RuneIndex != 5 {
		t.Errorf("search from rune 2 missed preceding dash before first ab")
	}
	if s.find(re, len(s.r)+1) != nil {
		t.Errorf("search past end returned a match")
	}
	if got := runeText([]rune("é" + zeroWidth + "x")); got.slice(1, 3) != zeroWidth+"x" || len(got.at) != 4 {
		t.Errorf("runeText gave %q with %v", got.text, got.at)
	}
	if !strings.HasPrefix(s.slice(0, 2), "ü") {
		t.Errorf("slice gave %q", s.slice(0, 2))
	}
}
