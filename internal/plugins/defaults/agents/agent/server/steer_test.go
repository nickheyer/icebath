package server

import "testing"

// kick and Idle read the session's turn by the rule work starts one by: the turn cut short going on, otherwise a message that can start.
// A turn cut short that holds the queue keeps every admitted message back, so a queue of only such messages starts no work that would end
// at once, while a message without an admission, and the turn going on, still run
func TestReadyFollowsTheRuleWorkStartsBy(t *testing.T) {
	admitted := queued{text: "Hello.", admission: "admission-1"}
	for _, c := range []struct {
		what string
		r    *run
		want bool
	}{
		{"an empty queue", &run{}, false},
		{"an admitted message", &run{queue: []queued{admitted}}, true},
		{"an admitted message while a turn cut short holds the queue", &run{queue: []queued{admitted}, awaiting: true}, false},
		{"a notice without an admission while a turn cut short holds the queue",
			&run{queue: []queued{admitted, {text: "A result.", notice: true}}, awaiting: true}, true},
		{"the turn cut short going on while the queue is held", &run{queue: []queued{admitted}, awaiting: true, again: true}, true},
		{"a late background result", &run{queue: []queued{{text: "A result.", notice: true, late: true}}}, false},
	} {
		if got, rule := c.r.ready(), c.r.runnable(); got != c.want || got != rule {
			t.Errorf("%s: ready is %t and runnable %t, want %t", c.what, got, rule, c.want)
		}
	}
}
