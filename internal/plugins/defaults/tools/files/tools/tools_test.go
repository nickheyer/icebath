package tools

import (
	"slices"
	"testing"
)

// TestFileToolsDeclareTheirPreviews verifies preview settings: edits render whole, while reads and searches truncate body fields.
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
		t.Fatalf("got %d tools, want %d", len(defs), len(want))
	}
	for _, def := range defs {
		w, known := want[def.Name]
		if p := def.Preview; !known || p.Whole != w.whole || p.Long != w.long || !slices.Equal(p.Bodies, w.bodies) ||
			!slices.Equal(p.Scalars, w.scalars) {
			t.Errorf("%s preview = %+v, want %+v", def.Name, p, w)
		}
	}
}
