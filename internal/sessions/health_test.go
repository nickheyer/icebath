package sessions

import "testing"

// TestHealthWords verifies the wire string constants for health states, probe statuses, and details.
func TestHealthWords(t *testing.T) {
	for _, pair := range [][2]string{
		{string(StateOK), "ok"},
		{string(StateCorrupt), "corrupt"},
		{string(ProbeOK), "ok"},
		{string(ProbeDegraded), "degraded"},
		{DetailUninitialized, "not initialized"},
		{DetailCorrupt, "corrupt"},
	} {
		if pair[0] != pair[1] {
			t.Errorf("health constant = %q, want %q", pair[0], pair[1])
		}
	}
}
