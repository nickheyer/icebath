package sessions

import (
	"testing"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Only a continuation stays in its parent's compression lineage: every other relation starts a lineage of its own, the way upstream's
// fork rule treats a branch and a delegate, and a session without a parent is not forked
func TestForked(t *testing.T) {
	if Forked(&sessionsv1.Session{}) {
		t.Error("a session without a relation reads as forked")
	}
	if Forked(nil) {
		t.Error("a missing record reads as forked")
	}
	for _, relation := range Relations {
		want := relation != RelationContinuation
		if got := Forked(&sessionsv1.Session{ParentId: "parent", Relation: relation}); got != want {
			t.Errorf("a %s session reads forked %v, and it is %v", relation, got, want)
		}
	}
}

// The zero Counter names no counter, so SetCounter refuses a counter its caller never chose, and the three counters are distinct
func TestCountersAreDistinct(t *testing.T) {
	seen := map[Counter]bool{}
	for _, counter := range []Counter{CounterFallback, CounterIneffective, CounterOverload} {
		if counter == 0 {
			t.Errorf("a counter has the zero value")
		}
		if seen[counter] {
			t.Errorf("the counter %d is named twice", counter)
		}
		seen[counter] = true
	}
}
