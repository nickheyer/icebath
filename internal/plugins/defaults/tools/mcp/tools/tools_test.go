package tools

import "testing"

// TestManageResultsStayWholeInPreviews verifies that manage_connections sets Preview.Whole so a client showing the transcript gets every target's state.
func TestManageResultsStayWholeInPreviews(t *testing.T) {
	def := (&Servers{}).manageDef()
	if p := def.Preview; def.Name != Manage || !p.Whole || p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
		t.Errorf("%s Preview = %+v, want Whole=true", def.Name, p)
	}
}
