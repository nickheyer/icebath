package app

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// TestTextRowsAreSafeToDraw verifies that Text strips ANSI escapes, control characters, bidi controls, and hidden TAG runes while preserving emoji tag sequences.
func TestTextRowsAreSafeToDraw(t *testing.T) {
	for _, c := range []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"\x07\n\x08\n", nil},
		{"\nplain\n\nrows\n\n", []string{"plain", "", "rows"}},
		{"bell\x07 and back\x08space", []string{"bell and backspace"}},
		{"\x1b]0;pwned\x07\x1b[2Jtitle", []string{"title"}},
		{"10%\r50%\r100% done\r\n", []string{"100% done"}},
		{"c1\u009b31m red\u0085 next", []string{"c1 red next"}},
		{"\x7fdel", []string{"del"}},
		{"bad \xff byte", []string{"bad � byte"}},
		{"a\tb", []string{"a   b"}},
		{"trailing  \x07", []string{"trailing"}},
		{"evil\u202egnp.exe \u2066isolated\u2069", []string{"evilgnp.exe isolated"}},
		{"hidden\U000E0041\U000E0042 tags", []string{"hidden tags"}},
		{"Plan\x1b[31m\x1b]0;x\x07 the\rrelease\u202e\U000E0041", []string{"release"}},
		{"flag \U0001F3F4\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F", []string{"flag \U0001F3F4\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F"}},
	} {
		if got := Text(c.in); !slices.Equal(got, c.want) {
			t.Errorf("Text(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestContentAndDiffSanitizeUntrustedMetadata(t *testing.T) {
	hostile := "bad\x1b[31m\x1b]0;pwn\x07\u202e\U000E0041name"
	unsafe := func(s string) bool {
		return strings.Contains(s, "\x1b]0;") || strings.ContainsRune(s, 0x07) || strings.ContainsRune(s, '\u202e') || strings.ContainsRune(s, '\U000E0041')
	}

	payload, err := json.Marshal(map[string]any{
		hostile: "v",
		"list":  []string{hostile},
		"rows":  []map[string]any{{hostile: hostile}, {hostile: "ok"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	res := &mcp.CallToolResult{
		IsError: true,
		Content: []*mcp.ContentBlock{
			{Type: "audio", MimeType: "audio/" + hostile, URI: "file:///tmp/" + hostile},
			{Type: "resource_link", Name: hostile, URI: "https://example.test/" + hostile, Description: "desc " + hostile},
			{Type: "text", Text: string(payload)},
		},
	}
	shown := Content(res, 100, theme.Plain())
	for _, line := range append([]string{shown.Head}, shown.Rows...) {
		if unsafe(line) {
			t.Fatalf("Content leaked control or bidi runes: %q", line)
		}
	}

	rawDiff := "--- a/" + hostile + "\n+++ b/" + hostile + "\n@@ -1 +1 @@ " + hostile + "\n-" + hostile + "\n+" + hostile + "\n"
	for _, line := range Diff(rawDiff, 100, theme.Plain()) {
		if unsafe(line) {
			t.Fatalf("Diff leaked control or bidi runes: %q", line)
		}
	}
}
