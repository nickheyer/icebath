package app

import (
	"testing"

	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
)

// TestModelTimeoutFormTakesWhatTheServerKeeps verifies that the model timeout form takes the values the server keeps, a fraction of a
// second included, refuses the ones under a second it would refuse, and shows a very long timeout as written rather than wrapped.
func TestModelTimeoutFormTakesWhatTheServerKeeps(t *testing.T) {
	fields := limitFields("Acme", &providerv1.ModelTimeout{TimeoutSeconds: 1e20, StaleTimeoutSeconds: 2.5})
	if got := fields[0].Value; got != "100000000000000000000" {
		t.Errorf("a 1e20 second timeout shows as %q", got)
	}
	if got := fields[1].Value; got != "2.5" {
		t.Errorf("a 2.5 second timeout shows as %q", got)
	}
	for text, refused := range map[string]bool{"": false, "0": false, "1": false, "2.5": false, "1e20": false, "0.5": true, "-1": true,
		"NaN": true, "soon": true} {
		if got := fields[0].Check(text) != ""; got != refused {
			t.Errorf("Check(%q) refused = %v, want %v", text, got, refused)
		}
	}
	for value, want := range map[float64]string{0: "", 1: "1 second", 90: "90 seconds", 2.5: "2.5 seconds", 1e20: "100000000000000000000 seconds"} {
		if got := seconds(value); got != want {
			t.Errorf("seconds(%g) = %q, want %q", value, got, want)
		}
	}
}
