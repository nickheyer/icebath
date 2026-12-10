package tools

import "testing"

// Verify that both vision tools set Preview.Whole so transcript previews retain full card results.
func TestVisionResultsStayWholeInPreviews(t *testing.T) {
	defs := (&registrant{}).Tools()
	names := []string{Image, Video}
	if len(defs) != len(names) {
		t.Fatalf("Tools() returned %d tools, want %v", len(defs), names)
	}
	for i, def := range defs {
		if p := def.Preview; def.Name != names[i] || !p.Whole || p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
			t.Errorf("%s Preview = %+v, want Whole=true", def.Name, p)
		}
	}
}
