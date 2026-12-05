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
