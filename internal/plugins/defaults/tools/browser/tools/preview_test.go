package tools

import "testing"

// A read of a transcript with previews cuts the results of a browser script as long text, and declares nothing for the other browser
// tools, whose results are cut as text unless a media reply of their turn follows (upstream GENERIC_LARGE_TEXT_TOOL_NAMES,
// persistence/conversation/messages.py)
func TestBrowserToolsDeclareTheirPreviews(t *testing.T) {
	found := false
	for _, def := range (&registrant{}).Tools() {
		p := def.Preview
		found = found || def.Name == Exec
		if def.Name == Exec && (p.Whole || !p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0) ||
			def.Name != Exec && (p.Whole || p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0) {
			t.Errorf("%s previews its results as %+v", def.Name, p)
		}
	}
	if !found {
		t.Errorf("the plugin declares no %s", Exec)
	}
}
