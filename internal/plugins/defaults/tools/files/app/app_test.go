package app

import (
	"encoding/json"
	"strings"
	"testing"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// TestInlineDiffsReadTheValueInUse verifies that inline diffs default to enabled unless explicitly set to false.
func TestInlineDiffsReadTheValueInUse(t *testing.T) {
	for value, want := range map[string]bool{"false": false, `"false"`: false, "true": true, `"true"`: true, "": true, "null": true,
		`"maybe"`: true} {
		if got := inline(toolsapp.Call{Settings: map[string]string{toolsconfig.InlineDiffs: value}}); got != want {
			t.Errorf("inline(%q) = %v, want %v", value, got, want)
		}
	}
}

func TestReadLineClampsEndToActualFileLines(t *testing.T) {
	tests := []struct {
		name string
		call toolsapp.Call
		want string
	}{
		{
			name: "clamps to total lines when file is shorter than requested limit",
			call: toolsapp.Call{
				Arguments: `{"path":"/tmp/defaults.go","offset":9,"limit":40}`,
				Result:    `{"content":"a\nb","total_lines":22}`,
			},
			want: "/tmp/defaults.go, lines 9 to 22",
		},
		{
			name: "uses requested range while still running",
			call: toolsapp.Call{
				Arguments: `{"path":"/tmp/defaults.go","offset":9,"limit":40}`,
			},
			want: "/tmp/defaults.go, lines 9 to 48",
		},
		{
			name: "clamps to next_offset-1 when truncated by budget",
			call: toolsapp.Call{
				Arguments: `{"path":"/tmp/big.go","offset":10,"limit":200}`,
				Result:    `{"content":"a","total_lines":500,"next_offset":86}`,
			},
			want: "/tmp/big.go, lines 10 to 85",
		},
		{
			name: "single line range formats as singular",
			call: toolsapp.Call{
				Arguments: `{"path":"/tmp/defaults.go","offset":22,"limit":40}`,
				Result:    `{"content":"last","total_lines":22}`,
			},
			want: "/tmp/defaults.go, line 22",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := readLine(tc.call); got != tc.want {
				t.Errorf("readLine() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestViewsSanitizePathsAndContents(t *testing.T) {
	hostile := "dir\x1b[31m\x1b]0;pwn\x07\u202e\U000E0041file.go"
	unsafe := func(s string) bool {
		return strings.Contains(s, "\x1b]0;") || strings.ContainsRune(s, 0x07) || strings.ContainsRune(s, '\u202e') || strings.ContainsRune(s, '\U000E0041')
	}
	encoded := func(v any) string {
		b, _ := json.Marshal(v)
		return string(b)
	}

	call := toolsapp.Call{
		Arguments: encoded(map[string]any{"path": hostile, "pattern": hostile}),
		Result:    encoded(map[string]any{"content": "line1 " + hostile, "total_lines": 1}),
	}
	for _, line := range []string{readLine(call), pathLine(call), patchLine(call), searchLine(call)} {
		if unsafe(line) {
			t.Fatalf("summary line leaked control or bidi runes: %q", line)
		}
	}
	shown := readResult(call, 100, theme.Plain())
	for _, line := range append([]string{shown.Head}, shown.Rows...) {
		if unsafe(line) {
			t.Fatalf("readResult leaked control or bidi runes: %q", line)
		}
	}
	searchShown := searchResult(toolsapp.Call{
		Result: encoded(map[string]any{
			"total_count": 1,
			"matches":     []map[string]any{{"path": hostile, "line": 7, "content": "code\t" + hostile}},
		}),
	}, 100, theme.Plain())
	for _, line := range append([]string{searchShown.Head}, searchShown.Rows...) {
		if unsafe(line) {
			t.Fatalf("searchResult leaked control or bidi runes: %q", line)
		}
	}
}
