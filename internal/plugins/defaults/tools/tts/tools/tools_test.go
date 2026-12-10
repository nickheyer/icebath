package tools

import "testing"

// TestSpeechResultsStayWholeInPreviews verifies that text_to_speech results use whole-card previews.
func TestSpeechResultsStayWholeInPreviews(t *testing.T) {
	defs := (&registrant{}).Tools()
	if len(defs) != 1 || defs[0].Name != Name {
		t.Fatalf("got %d tools, want %s", len(defs), Name)
	}
	if p := defs[0].Preview; !p.Whole || p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
		t.Errorf("%s preview = %+v, want Preview{Whole: true}", Name, p)
	}
}
