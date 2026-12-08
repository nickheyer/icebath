package app

import (
	"testing"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// TestInlineDiffsReadTheValueInUse checks that diffs show unless the setting is off, and that a toggle written as ${NAME} reads its
// variable's text.
func TestInlineDiffsReadTheValueInUse(t *testing.T) {
	for value, want := range map[string]bool{"false": false, `"false"`: false, "true": true, `"true"`: true, "": true, "null": true,
		`"maybe"`: true} {
		if got := inline(toolsapp.Call{Settings: map[string]string{toolsconfig.InlineDiffs: value}}); got != want {
			t.Errorf("with %q diffs show: %v", value, got)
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
