package redact

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dlclark/regexp2/v2"
)

// Longest one run of a hostile input may take. Each input is sized so that its linear run takes 20 ms at most on a slow machine, a
// thousand times under this, while a scan that backtracks without bound on it runs for minutes, so the bound trips on nothing but that
const linearBound = 20 * time.Second

// Fails the test when the run of the hostile input took longer than linearBound
func linearRun(t *testing.T, what string, run func()) {
	t.Helper()
	start := time.Now()
	run()
	if took := time.Since(start); took > linearBound {
		t.Errorf("%s took %v", what, took)
	}
}

// A substitution splices the text by the byte spans of its matches, multi-byte text before and between them kept whole, and a match the
// callback gives back as it found it keeps its bytes, even ones that are not UTF-8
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
		t.Errorf("sub changed a text with no match")
	}
}

// A fullmatch tries every way the pattern can match the whole text, as Python's does, not only the first match a search gives; the twin
// keeps every option the pattern was declared with, and the pattern itself still searches unanchored
func TestFullMatchesTheWholeText(t *testing.T) {
	alternatives := wholeOf(`a|ab`, regexp2.None)
	if !full(alternatives, "ab") {
		t.Errorf("full refused ab, which the second alternative matches whole")
	}
	if full(alternatives, "abc") || full(alternatives, "ab\n") || full(alternatives, "") {
		t.Errorf("full took a text with more than a match")
	}
	if found, _ := alternatives.re.MatchString("xx ab yy"); !found {
		t.Errorf("the pattern of a whole no longer searches")
	}
	if !full(wholeOf(`secret`, regexp2.IgnoreCase), "SeCrEt") {
		t.Errorf("full lost the case folding the pattern was declared with")
	}
	posix := wholeOf(`[[:digit:]]+`, regexp2.RE2)
	if !full(posix, "123") || full(posix, "d:]") {
		t.Errorf("full lost the RE2 syntax the pattern was declared with")
	}
	if full(wholeOf(`[[:digit:]]+`, regexp2.None), "123") {
		t.Errorf("a pattern declared without RE2 syntax read a POSIX class")
	}
	commented := wholeOf("ab # a comment", regexp2.IgnorePatternWhitespace)
	if !full(commented, "ab") || full(commented, "ab # a comment") {
		t.Errorf("full lost a pattern that ends on a comment of its free spacing mode")
	}
	inline := wholeOf("(?x) ab # a comment")
	if !full(inline, "ab") {
		t.Errorf("full lost a pattern whose inline free spacing mode ends on a comment")
	}
}

// A group gives its text and byte span, a numbered group by its number, and one that took no part in the match gives -1
func TestGroupGivesTextAndByteSpan(t *testing.T) {
	re := regexp2.MustCompile(`(?<word>[a-z]+)(?<digits>[0-9]+)?`, regexp2.None)
	m, _ := re.FindStringMatch("ü abc")
	if text, start, end := group(m, "word"); text != "abc" || start != 3 || end != 6 {
		t.Errorf("group gave %q at %d to %d", text, start, end)
	}
	if text, start, end := group(m, "digits"); text != "" || start != -1 || end != -1 {
		t.Errorf("a group that took no part gave %q at %d to %d", text, start, end)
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

// A case folding pattern takes the dotless and the dotted i for an i as Python's re.IGNORECASE does: an i written alone or as an escape,
// a class or range holding one, negated or not. Escapes, group names, conditions, comments and a group that turns folding off keep as
// written, and the rewritten patterns compile and match with regexp2 and with Go's regexp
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
			t.Errorf("the folded scheme refused %q", name)
		}
	}
	if ok, _ := scheme.MatchString("marxadb"); ok {
		t.Errorf("the folded scheme took marxadb")
	}
	// A hyphen that ends a class stays a character of it, and the class takes nothing else in but the two letters
	host := regexp2.MustCompile(pyCase(`\A[A-Za-z0-9.-]+\z`), regexp2.IgnoreCase)
	for _, name := range []string{"prod-01.westus.logic.azure.com", "a-b", "s" + dotless + "te-1." + dotted + "o"} {
		if ok, _ := host.MatchString(name); !ok {
			t.Errorf("the folded host class refused %q", name)
		}
	}
	for _, other := range []string{"a/b", "a:b", "a?b", "a=b", "a_b", "a@b"} {
		if ok, _ := host.MatchString(other); ok {
			t.Errorf("the folded host class took %q", other)
		}
	}
	negated := regexp2.MustCompile(pyCase(`\A[^a-z]\z`), regexp2.IgnoreCase)
	for _, r := range []string{dotless, dotted, "I"} {
		if ok, _ := negated.MatchString(r); ok {
			t.Errorf("a negated class of the letters took %q", r)
		}
	}
	login := regexp.MustCompile(pyCase(`(?i)^login$`))
	if !login.MatchString("LOG"+dotted+"N") || !login.MatchString("log"+dotless+"n") || login.MatchString("logon") {
		t.Errorf("the folded Go pattern misread a login")
	}
	kept := regexp2.MustCompile(pyCase(`\A(?-i:i)\z`), regexp2.IgnoreCase)
	if ok, _ := kept.MatchString(dotted); ok {
		t.Errorf("a group that turns folding off took the dotted i")
	}
}

// Runes decoded once map every match back to the bytes of the text, and a search from any rune still sees what stands before it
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
		t.Errorf("a search from rune 2 did not see the dash before the first ab")
	}
	if s.find(re, len(s.r)+1) != nil {
		t.Errorf("a search past the end found a match")
	}
	if got := runeText([]rune("é" + zeroWidth + "x")); got.slice(1, 3) != zeroWidth+"x" || len(got.at) != 4 {
		t.Errorf("runeText gave %q with %v", got.text, got.at)
	}
	if !strings.HasPrefix(s.slice(0, 2), "ü") {
		t.Errorf("slice gave %q", s.slice(0, 2))
	}
}
