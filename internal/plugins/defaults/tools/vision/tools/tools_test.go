package tools

import "testing"

// A read of a transcript with previews keeps the results of both tools whole, since each draws the card of what the model was shown
// (upstream WHOLE_CARD_TOOL_NAMES, persistence/conversation/messages.py)
func TestVisionResultsStayWholeInPreviews(t *testing.T) {
	defs := (&registrant{}).Tools()
	names := []string{Image, Video}
	if len(defs) != len(names) {
		t.Fatalf("the plugin declares %d tools, want %v", len(defs), names)
	}
	for i, def := range defs {
		if p := def.Preview; def.Name != names[i] || !p.Whole || p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
			t.Errorf("%s previews its results as %+v, want %s whole", def.Name, p, names[i])
		}
	}
}
