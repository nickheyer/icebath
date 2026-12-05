package gateway

import (
	"strings"
	"testing"
)

func TestSplit(t *testing.T) {
	same := func(text string) string { return text }
	count := func(text string) int { return len([]rune(text)) }
	if got := Split("  ", 10, same, count); got != nil {
		t.Errorf("empty text gave %q", got)
	}
	if got := Split("short", 0, same, count); len(got) != 1 || got[0] != "short" {
		t.Errorf("no limit gave %q", got)
	}
	text := "first paragraph here\n\nsecond paragraph here\n\nthird paragraph here"
	parts := Split(text, 30, same, count)
	if len(parts) != 3 || parts[0] != "first paragraph here" || parts[2] != "third paragraph here" {
		t.Errorf("paragraphs gave %q", parts)
	}
	for _, part := range Split(strings.Repeat("word ", 200), 64, same, count) {
		if count(part) > 64 {
			t.Errorf("part of %d characters is past the limit: %q", count(part), part)
		}
	}
	code := "intro\n\n```go\n" + strings.Repeat("line of code\n", 20) + "```\n\noutro"
	parts = Split(code, 120, same, count)
	if len(parts) < 3 {
		t.Fatalf("code gave %d parts", len(parts))
	}
	for i, part := range parts {
		if count(part) > 120 {
			t.Errorf("part %d is %d characters, past the limit", i, count(part))
		}
		if strings.Count(part, "```")%2 != 0 {
			t.Errorf("part %d leaves a block of code open: %q", i, part)
		}
	}
	if !strings.HasPrefix(parts[1], "```go\n") {
		t.Errorf("a block cut in two does not open again with its language: %q", parts[1])
	}
	// The limit counts what the app is sent, so a rendering that grows the text cuts sooner
	doubled := func(text string) string { return text + text }
	for _, part := range Split(strings.Repeat("ab ", 100), 40, doubled, count) {
		if count(part) > 40 {
			t.Errorf("rendered part of %d characters is past the limit", count(part))
		}
	}
	if got := Split(strings.Repeat("x", 25), 10, same, count); len(got) != 3 || got[0] != strings.Repeat("x", 10) {
		t.Errorf("text with no place to cut gave %q", got)
	}
}

func TestCommand(t *testing.T) {
	for text, want := range map[string][2]string{
		"/new":                {"new", ""},
		"/Stop@icebath_bot":   {"stop", ""},
		"/model model-a fast": {"model", "model-a fast"},
		"hello /new":          {"", "hello /new"},
		"  /reset\nand more":  {"reset", ""},
	} {
		word, rest := command(text)
		if word != want[0] || (want[0] == "" || want[1] != "") && rest != want[1] {
			t.Errorf("command(%q) = %q, %q, want %q, %q", text, word, rest, want[0], want[1])
		}
	}
}

func TestNumbered(t *testing.T) {
	choices := []string{"red", "green", "blue"}
	if got := numbered("2", choices, false); len(got) != 1 || got[0] != "green" {
		t.Errorf("one number gave %q", got)
	}
	if got := numbered("1, 3", choices, true); len(got) != 2 || got[0] != "red" || got[1] != "blue" {
		t.Errorf("several numbers gave %q", got)
	}
	for _, text := range []string{"1 3", "4", "0", "red", "2 apples"} {
		if got := numbered(text, choices, false); got != nil {
			t.Errorf("numbered(%q) = %q, want none", text, got)
		}
	}
}

func TestKindOfFile(t *testing.T) {
	for name, want := range map[string]string{"a.PNG": Image, "b.ogg": Audio, "c.mp4": Video, "d.gif": Animation, "e.pdf": Document, "f": Document} {
		if got := KindOf(name); got != want {
			t.Errorf("KindOf(%q) = %q, want %q", name, got, want)
		}
	}
}
