package tools

import "testing"

// TestBrowserToolsDeclareTheirPreviews verifies that browser_exec uses long preview mode while other browser tools use default previews.
func TestBrowserToolsDeclareTheirPreviews(t *testing.T) {
	found := false
	for _, def := range (&registrant{}).Tools() {
		p := def.Preview
		found = found || def.Name == Exec
		if def.Name == Exec && (p.Whole || !p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0) ||
			def.Name != Exec && (p.Whole || p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0) {
			t.Errorf("%s Preview = %+v", def.Name, p)
		}
	}
	if !found {
		t.Errorf("plugin did not register %s", Exec)
	}
}
