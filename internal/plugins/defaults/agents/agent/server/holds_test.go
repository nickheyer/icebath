package server

import (
	"sync"
	"testing"
)

// A lease given back late leaves the lease of the turn that took the session since alone, as both hold it under one name
func TestLeasesGivenBackLate(t *testing.T) {
	var h leases
	session, other := &run{}, &run{}
	released := map[string]int{}
	give := func(name string) func() { return func() { released[name]++ } }

	first := h.take(session)
	second := h.take(session)
	// The first turn gives its lease back only now, after the second took the session: nothing is given back
	h.yield(session, first, give("first"))
	if released["first"] != 0 {
		t.Fatal("a lease given back late took the lease of the turn that followed")
	}
	h.yield(session, second, give("second"))
	if released["second"] != 1 {
		t.Fatal("the lease of the last turn was not given back")
	}
	// What was given back is not given back again, and the turns of another session are their own
	h.yield(session, second, give("second"))
	apart := h.take(other)
	third := h.take(session)
	h.yield(other, apart, give("other"))
	h.yield(session, second, give("stale"))
	h.yield(session, third, give("third"))
	if released["second"] != 1 || released["other"] != 1 || released["stale"] != 0 || released["third"] != 1 || len(h.last) != 0 {
		t.Errorf("the leases were given back as %v, with %d turns still noted", released, len(h.last))
	}

	// Turns that take a session and give it back from many places at once leave no turn noted once all are over: the last of them to
	// take the session gives its lease back, whichever others did
	var busy sync.WaitGroup
	var mu sync.Mutex
	given := 0
	for range 64 {
		busy.Go(func() {
			turn := h.take(session)
			h.yield(session, turn, func() {
				mu.Lock()
				given++
				mu.Unlock()
			})
		})
	}
	busy.Wait()
	if given < 1 || given > 64 || len(h.last) != 0 {
		t.Errorf("%d leases were given back, with %d turns still noted", given, len(h.last))
	}
}
