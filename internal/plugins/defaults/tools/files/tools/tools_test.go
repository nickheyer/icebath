package tools

import (
	"slices"
	"testing"
)

// A read of a transcript with previews keeps a write and an edit whole, since they draw the change they made, and cuts a read and a search
// inside their JSON object with the counts, flags and path kept (upstream WHOLE_CARD_TOOL_NAMES, GENERIC_LARGE_TEXT_TOOL_NAMES and
// TOOL_PREVIEW_ENVELOPE_FAMILIES, persistence/conversation/messages.py)
func TestFileToolsDeclareTheirPreviews(t *testing.T) {
	want := map[string]struct {
		whole, long     bool
		bodies, scalars []string
	}{
		ReadFile: {long: true, bodies: []string{"content"}, scalars: []string{"total_lines", "file_size", "path", "truncated", "next_offset",
			"is_binary"}},
		SearchFiles: {long: true, bodies: []string{"matches_text"}, scalars: []string{"total_count", "count", "truncated"}},
		WriteFile:   {whole: true},
		Patch:       {whole: true},
	}
	defs := (&registrant{}).Tools()
	if len(defs) != len(want) {
		t.Fatalf("the plugin declares %d tools, want %d", len(defs), len(want))
	}
	for _, def := range defs {
		w, known := want[def.Name]
		if p := def.Preview; !known || p.Whole != w.whole || p.Long != w.long || !slices.Equal(p.Bodies, w.bodies) ||
			!slices.Equal(p.Scalars, w.scalars) {
			t.Errorf("%s previews its results as %+v", def.Name, p)
		}
	}
}
