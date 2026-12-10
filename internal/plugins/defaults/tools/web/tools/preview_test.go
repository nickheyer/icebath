package tools

import "testing"

// Verify that web_search sets Preview.Whole and web_extract sets Preview.Long for transcript previews.
func TestWebToolsDeclareTheirPreviews(t *testing.T) {
	want := map[string][2]bool{Search: {true, false}, Extract: {false, true}}
	defs := (&registrant{}).Tools()
	if len(defs) != len(want) {
		t.Fatalf("Tools() returned %d tools, want %d", len(defs), len(want))
	}
	seen := map[string]bool{}
	for _, def := range defs {
		w, known := want[def.Name]
		if p := def.Preview; !known || seen[def.Name] || p.Whole != w[0] || p.Long != w[1] || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
			t.Errorf("%s Preview = %+v, want Whole=%v Long=%v", def.Name, p, w[0], w[1])
		}
		seen[def.Name] = true
	}
}
