package sessions

import "testing"

// The words a probe and the latched state report reach clients, which compare them as strings: a probe is ok or degraded, the state
// is ok or corrupt, and a store with no file yet and a damaged store each give their own detail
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
			t.Errorf("a health word is %q, and clients compare it with %q", pair[0], pair[1])
		}
	}
}
