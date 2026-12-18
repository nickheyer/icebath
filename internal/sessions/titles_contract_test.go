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

// TestSessionsContractPlainTitle verifies Markdown links and chat tokens unwrap to their labels and leading symbol prefixes are dropped.
func TestSessionsContractPlainTitle(t *testing.T) {
	for _, c := range []struct{ raw, want string }{
		{"[Release notes](docs/notes.md)", "Release notes"},
		{"Ping <@U123|alice> about <https://example.com|the docs>", "Ping alice about the docs"},
		{"<@U123> hello", "hello"},
		{"→ ★ Deploy now", "Deploy now"},
	} {
		if got := plainTitle(c.raw); got != c.want {
			t.Errorf("plainTitle(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}

// TestSessionsContractTitleable verifies messages holding only @file or @folder references and attached context footers are not titled.
func TestSessionsContractTitleable(t *testing.T) {
	for message, want := range map[string]bool{
		"@file:main.go":     false,
		"Fix @file:main.go": true,
		"@folder:`src dir`\n\n--- Attached Context ---\nbody":    false,
		"Plan the release\n--- Context Warnings ---\nlarge file": true,
	} {
		if got := Titleable(message); got != want {
			t.Errorf("Titleable(%q) = %t, want %t", message, got, want)
		}
	}
}

// TestSessionsContractDeriveTitleFromPreview verifies a message of bare attachment references yields to the pasted preview for its title.
func TestSessionsContractDeriveTitleFromPreview(t *testing.T) {
	for _, c := range []struct{ message, preview, want string }{
		{"@file:notes.txt", "Quarterly plan\nmore", "Quarterly plan"},
		{"Summarize this", "Quarterly plan", "Summarize this"},
	} {
		if got := DeriveTitle(c.message, c.preview); got != c.want {
			t.Errorf("DeriveTitle(%q, %q) = %q, want %q", c.message, c.preview, got, c.want)
		}
	}
}

// TestSessionsContractOpeningWords verifies opening words drop a context footer collapsed onto the same line.
func TestSessionsContractOpeningWords(t *testing.T) {
	message := "Plan the release --- Attached Context --- notes.md"
	if got, want := openingWords(message), "Plan the release"; got != want {
		t.Errorf("openingWords(%q) = %q, want %q", message, got, want)
	}
}

// TestSessionsContractReplyTitle verifies titles are read from fenced JSON replies and from truncated JSON.
func TestSessionsContractReplyTitle(t *testing.T) {
	if got, want := replyTitle("```json\n{\"title\": \"Fix the build\"}\n```"), "Fix the build"; got != want {
		t.Errorf("replyTitle(fenced JSON) = %q, want %q", got, want)
	}
	if got, ok := jsonTitle(`{"title": "Fix \"quoted\" build", "extra": `); !ok || got != `Fix "quoted" build` {
		t.Errorf("jsonTitle(truncated JSON) = %q, %t, want %q, true", got, ok, `Fix "quoted" build`)
	}
	if got, ok := jsonTitle("no title here"); ok || got != "" {
		t.Errorf("jsonTitle(prose) = %q, %t, want empty, false", got, ok)
	}
}

// TestSessionsContractProvisional verifies greeting titles match regardless of case and surrounding punctuation.
func TestSessionsContractProvisional(t *testing.T) {
	for title, want := range map[string]bool{
		"  Friendly greeting!  ":      true,
		"*Friendly greeting in chat*": true,
		"Fix the build":               false,
	} {
		if got := Provisional(title); got != want {
			t.Errorf("Provisional(%q) = %t, want %t", title, got, want)
		}
	}
}

// TestSessionsContractAnswerShaped verifies a mid-length CJK reply counts as an answer only when it has sentence punctuation.
func TestSessionsContractAnswerShaped(t *testing.T) {
	han := strings.Repeat("字", 10)
	for title, want := range map[string]bool{
		han + han + "字":        false,
		han + "。" + han:        true,
		han + han + "字Node.js": false,
	} {
		if got := answerShaped(title); got != want {
			t.Errorf("answerShaped(%q) = %t, want %t", title, got, want)
		}
	}
}

// TestSessionsContractDescribeSkill verifies skill turns are described by their skill slash command.
func TestSessionsContractDescribeSkill(t *testing.T) {
	for _, c := range []struct {
		content, want string
		ok            bool
	}{
		{SkillPrefix + `"deploy" skill.`, "/deploy", true},
		{AutoSkillPrefix + `review" skill is loaded.`, "/review", true},
		{"plain text", "", false},
	} {
		if got, ok := DescribeSkill(c.content, " "); got != c.want || ok != c.ok {
			t.Errorf("DescribeSkill(%q) = %q, %t, want %q, %t", c.content, got, ok, c.want, c.ok)
		}
	}
}
