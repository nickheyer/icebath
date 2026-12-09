package sessions

import (
	"strings"
	"testing"
)

// A title is cleaned as upstream's sanitize_title cleans it: a blank one reads empty, runs of spaces, tabs and line ends become one space,
// control characters and the invisible marks, zero width, bidirectional, object replacement and byte order, are dropped, bytes that are no
// UTF-8 become one replacement character, letters keep their case and their accents, and a title of invisible marks alone reads empty
// (upstream test_sanitize_title_table)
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

// The length limit counts the title after cleaning: invisible marks can't push a title past it, and a run of spaces between words can't
// bring one under it (upstream test_sanitize_title_length_is_measured_after_cleaning)
func TestSessionsContractSanitizeTitleMeasuresTheCleanTitle(t *testing.T) {
	full := strings.Repeat("a", MaxTitle)
	if got, err := SanitizeTitle(full + strings.Repeat(string(rune(0x200b)), 10)); err != nil || got != full {
		t.Errorf("a full title padded with invisible marks gave %q, %v, want the full title", got, err)
	}
	for _, long := range []string{strings.Repeat("a", MaxTitle+1), strings.TrimSpace(strings.Repeat("ab   ", MaxTitle))} {
		if got, err := SanitizeTitle(long); err == nil {
			t.Errorf("a title longer than %d characters after cleaning gave %q with no refusal", MaxTitle, got)
		}
	}
}
