package tools

import "testing"

// TestMediaResultsStayWholeInPreviews verifies that media generation tools mark their previews as whole.
func TestMediaResultsStayWholeInPreviews(t *testing.T) {
	defs := (&registrant{}).Tools()
	names := []string{Image, Upscale, Video}
	if len(defs) != len(names) {
		t.Fatalf("got %d tools, want %v", len(defs), names)
	}
	for i, def := range defs {
		if p := def.Preview; def.Name != names[i] || !p.Whole || p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
			t.Errorf("%s preview = %+v, want Whole=true for %s", def.Name, p, names[i])
		}
	}
}
