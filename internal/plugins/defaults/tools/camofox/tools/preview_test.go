package tools

import (
	"slices"
	"testing"
)

// A read of a transcript with previews cuts a page snapshot inside its JSON object with the page's address, title and counts kept, and
// declares nothing for the other Camofox tools (upstream GENERIC_LARGE_TEXT_TOOL_NAMES and TOOL_PREVIEW_ENVELOPE_FAMILIES,
// persistence/conversation/messages.py)
func TestSnapshotDeclaresItsPreview(t *testing.T) {
	found := false
	for _, def := range (&registrant{}).Tools() {
		p := def.Preview
		if def.Name != Snapshot {
			if p.Whole || p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
				t.Errorf("%s previews its results as %+v, want nothing declared", def.Name, p)
			}
			continue
		}
		found = true
		if p.Whole || !p.Long || !slices.Equal(p.Bodies, []string{"snapshot"}) ||
			!slices.Equal(p.Scalars, []string{"url", "title", "truncated", "count", "total_count"}) {
			t.Errorf("%s previews its results as %+v", Snapshot, p)
		}
	}
	if !found {
		t.Errorf("the plugin declares no %s", Snapshot)
	}
}
