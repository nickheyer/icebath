package tools

import "testing"

// A read of a transcript with previews keeps a search whole, since it draws the card of its results, and cuts a page read as long text
// (upstream WHOLE_CARD_TOOL_NAMES and GENERIC_LARGE_TEXT_TOOL_NAMES, persistence/conversation/messages.py)
func TestWebToolsDeclareTheirPreviews(t *testing.T) {
	want := map[string][2]bool{Search: {true, false}, Extract: {false, true}}
	defs := (&registrant{}).Tools()
	if len(defs) != len(want) {
		t.Fatalf("the plugin declares %d tools, want %d", len(defs), len(want))
	}
	seen := map[string]bool{}
	for _, def := range defs {
		w, known := want[def.Name]
		if p := def.Preview; !known || seen[def.Name] || p.Whole != w[0] || p.Long != w[1] || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
			t.Errorf("%s previews its results as %+v", def.Name, p)
		}
		seen[def.Name] = true
	}
}
