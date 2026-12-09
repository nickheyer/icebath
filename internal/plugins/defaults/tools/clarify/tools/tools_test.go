package tools

import "testing"

// A read of a transcript with previews keeps the results whole, since they draw the card of the questions and the answers (upstream
// WHOLE_CARD_TOOL_NAMES, persistence/conversation/messages.py)
func TestClarifyResultsStayWholeInPreviews(t *testing.T) {
	defs := registrant{}.Tools()
	if len(defs) != 1 || defs[0].Name != Name {
		t.Fatalf("the plugin declares %d tools, want %s", len(defs), Name)
	}
	if p := defs[0].Preview; !p.Whole || p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
		t.Errorf("%s previews its results as %+v, want them whole", Name, p)
	}
}
