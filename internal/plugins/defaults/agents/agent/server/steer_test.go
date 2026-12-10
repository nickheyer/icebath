package server

import "testing"

// Verify ready matches runnable across queued, held-awaiting, continuing, and late-result states.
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
		{"an interrupted turn resuming while the queue is paused", &run{queue: []queued{admitted}, awaiting: true, again: true}, true},
		{"a late background result", &run{queue: []queued{{text: "A result.", notice: true, late: true}}}, false},
	} {
		if got, rule := c.r.ready(), c.r.runnable(); got != c.want || got != rule {
			t.Errorf("%s: ready is %t and runnable %t, want %t", c.what, got, rule, c.want)
		}
	}
}
