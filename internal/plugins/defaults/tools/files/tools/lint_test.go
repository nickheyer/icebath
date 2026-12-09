package tools

import (
	"slices"
	"strings"
	"testing"
)

// TestNotUsableTrimsLikeUpstream checks the message for a linter that could not run against upstream strip_ansi(output).strip(): escape
// sequences go, the output and its first line that is not blank lose the whitespace that Python's str.strip() trims, the separators
// U+001C to U+001F included, and a long line is cut to 200 characters.
func TestNotUsableTrimsLikeUpstream(t *testing.T) {
	for _, c := range []struct{ output, want string }{
		{"\x1b[31mnpm ERR!\x1b[0m could not determine executable to run\n", "npx not usable: npm ERR! could not determine executable to run"},
		{"\x1c\x1d \n\x1e  \x1b]0;title\x07  first error \x1f\nsecond", "npx not usable: first error"},
		{"\u0085 banner\r\nnext", "npx not usable: banner"},
		{"\x1f\x1f", "npx not usable: "},
		{"", "npx not usable: "},
		{strings.Repeat("x", 250), "npx not usable: " + strings.Repeat("x", 200)},
		{strings.Repeat("é", 201) + "\nnext", "npx not usable: " + strings.Repeat("é", 200)},
	} {
		if got := notUsable("npx", c.output); got != c.want {
			t.Errorf("for %q the message is %q, want %q", c.output, got, c.want)
		}
	}
}

// TestIntroducedComparesStrippedLines checks that a lint line after a write counts as new only when no line before it matches once
// both lose the whitespace that Python's str.strip() trims, and that new lines keep their text and order.
func TestIntroducedComparesStrippedLines(t *testing.T) {
	before := "a.go:1: unused x\n\x1c  a.go:2: bad y \x1f\n"
	after := "  a.go:1: unused x\x1f\na.go:3: new z \na.go:2: bad y\n\n\x1e\na.go:4: also new\n"
	if got, want := introduced(before, after), []string{"a.go:3: new z ", "a.go:4: also new"}; !slices.Equal(got, want) {
		t.Fatalf("the new lines are %q, want %q", got, want)
	}
	if got := introduced(after, after); len(got) != 0 {
		t.Fatalf("an unchanged output reports %q as new", got)
	}
	if got, want := introduced("", "\n only\x1d"), []string{" only"}; !slices.Equal(got, want) {
		t.Fatalf("with nothing before, the new lines are %q, want %q", got, want)
	}
}
