package sessions

import (
	"testing"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestForked verifies that only continuations stay in the parent compression lineage and parentless or nil sessions are not forked.
func TestForked(t *testing.T) {
	if Forked(&sessionsv1.Session{}) {
		t.Error("session without relation reported as forked")
	}
	if Forked(nil) {
		t.Error("nil session reported as forked")
	}
	for _, relation := range Relations {
		want := relation != RelationContinuation
		if got := Forked(&sessionsv1.Session{ParentId: "parent", Relation: relation}); got != want {
			t.Errorf("session with relation %s: Forked = %v, want %v", relation, got, want)
		}
	}
}

// TestCountersAreDistinct verifies that Counter constants are non-zero and distinct.
func TestCountersAreDistinct(t *testing.T) {
	seen := map[Counter]bool{}
	for _, counter := range []Counter{CounterFallback, CounterIneffective, CounterOverload} {
		if counter == 0 {
			t.Errorf("counter has zero value")
		}
		if seen[counter] {
			t.Errorf("duplicate counter value %d", counter)
		}
		seen[counter] = true
	}
}
