package sessions

import (
	"strings"
	"testing"
)

// TestSessionsContractSanitizeTitleTable verifies whitespace collapse, control/invisible stripping, invalid UTF-8 replacement, and case/accent preservation.
func TestSessionsContractSanitizeTitleTable(t *testing.T) {
	zeroWidth, rightMark, override, object, order := string(rune(0x200b)), string(rune(0x200f)), string(rune(0x202e)), string(rune(0xfffc)),
		string(rune(0xfeff))
	accented := "U" + string(rune(0x308)) + "n" + string(rune(0xef)) + "code " + string(rune(0x1f680)) + " keeps CASE"
	for _, c := range []struct{ raw, want string }{
		{"", ""},
		{"   \t\n  ", ""},
		{"  Hello   world ", "Hello world"},
		{"tab\tsep\nline", "tab sep line"},
		{"nul\x00bell\x07x", "nulbellx"},
		{"zero" + zeroWidth + "width" + rightMark + " bidi" + override + " obj" + object + " feff" + order, "zerowidth bidi obj feff"},
		{"\xed\xa0\x80lone", string(rune(0xfffd)) + "lone"},
		{accented, accented},
		{strings.Repeat(zeroWidth, 50), ""},
	} {
		if got, err := SanitizeTitle(c.raw); err != nil || got != c.want {
			t.Errorf("SanitizeTitle(%q) = %q, %v, want %q", c.raw, got, err, c.want)
		}
	}
}

// TestSessionsContractSanitizeTitleMeasuresTheCleanTitle verifies MaxTitle is enforced on the cleaned title rather than raw input.
func TestSessionsContractSanitizeTitleMeasuresTheCleanTitle(t *testing.T) {
	full := strings.Repeat("a", MaxTitle)
	if got, err := SanitizeTitle(full + strings.Repeat(string(rune(0x200b)), 10)); err != nil || got != full {
		t.Errorf("SanitizeTitle with invisible padding = %q, %v, want %q", got, err, full)
	}
	for _, long := range []string{strings.Repeat("a", MaxTitle+1), strings.TrimSpace(strings.Repeat("ab   ", MaxTitle))} {
		if got, err := SanitizeTitle(long); err == nil {
			t.Errorf("SanitizeTitle accepted title exceeding %d runes: %q", MaxTitle, got)
		}
	}
}
