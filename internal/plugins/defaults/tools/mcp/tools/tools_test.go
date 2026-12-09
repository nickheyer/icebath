package tools

import "testing"

// A read of a transcript with previews keeps the results of the connections tool whole, since they draw the card of the servers and their
// state (upstream WHOLE_CARD_TOOL_NAMES, persistence/conversation/messages.py)
func TestManageResultsStayWholeInPreviews(t *testing.T) {
	def := (&Manager{}).manageDef()
	if p := def.Preview; def.Name != Manage || !p.Whole || p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
		t.Errorf("%s previews its results as %+v, want %s whole", def.Name, p, Manage)
	}
}
