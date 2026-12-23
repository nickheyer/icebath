package gateway

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/pkg/memlock"
)

// A reply's code card goes to the sender of the message the reply answers, not to whoever wrote last, and nothing of that turn is left
// to the next one: once the session went idle the route names neither the answered message nor its sender, and a turn nobody's message
// started has no author either.
func TestACodeCardsAuthorIsTheSenderOfTheAnsweredMessageOnly(t *testing.T) {
	r := &route{mu: memlock.New("route"), Session: "s1"}
	r.mu.Lock()
	r.User = Person{ID: "ann"}
	r.ruled("m1", false, false, true)
	r.busy = true
	r.User = Person{ID: "bob"}
	r.ruled("m2", false, false, true)
	r.mu.Unlock()
	starter := func() (Person, string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.starter, r.Asked
	}

	r.ruleTurn("m1", false)
	if who, asked := starter(); who.ID != "ann" || asked != "m1" {
		t.Fatalf("after the turn for m1: starter %q asked %q, want ann and m1", who.ID, asked)
	}
	r.ruleRest(false)
	if who, asked := starter(); who.ID != "" || asked == "m1" {
		t.Fatalf("after the session went idle: starter %q asked %q, want no starter and not m1", who.ID, asked)
	}
	r.ruleTurn("", true)
	if who, asked := starter(); who.ID != "" || asked != "" {
		t.Fatalf("after a turn nobody's message started: starter %q asked %q, want neither", who.ID, asked)
	}
}
