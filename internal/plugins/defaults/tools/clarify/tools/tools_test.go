package tools

import "testing"

// TestClarifyResultsStayWholeInPreviews verifies that clarify sets Preview.Whole to preserve question/answer cards.
func TestClarifyResultsStayWholeInPreviews(t *testing.T) {
	defs := registrant{}.Tools()
	if len(defs) != 1 || defs[0].Name != Name {
		t.Fatalf("got %d tools, want 1 (%s)", len(defs), Name)
	}
	if p := defs[0].Preview; !p.Whole || p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
		t.Errorf("%s Preview = %+v, want Whole=true", Name, p)
	}
}
