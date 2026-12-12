package bridge

import "testing"

// A declined standing grant is remembered until a call brings a grant or the device is declared again.
func TestADeclinedStandingGrantIsNotAskedForAgain(t *testing.T) {
	var g grants
	if g.declined() {
		t.Fatal("a route nobody asked reports a declined grant")
	}
	g.refuse()
	if !g.declined() || g.standing() != "" {
		t.Fatalf("after a refusal: declined=%v standing=%q", g.declined(), g.standing())
	}
	// A grant a call left for its background command clears the refusal and stands for the polls.
	g.keepForBackground("once-1")
	if g.declined() || g.standing() != "once-1" {
		t.Fatalf("after a kept grant: declined=%v standing=%q", g.declined(), g.standing())
	}
	// The client forgot that grant and the person declined a new one.
	g.drop("once-1")
	g.refuse()
	if !g.declined() || g.standing() != "" {
		t.Fatalf("after the grant was dropped and refused: declined=%v standing=%q", g.declined(), g.standing())
	}
	// A session grant clears the refusal as well.
	g.keepSession("session-1", 60)
	if g.declined() || g.standing() != "session-1" {
		t.Fatalf("after a session grant: declined=%v standing=%q", g.declined(), g.standing())
	}
	// A device declared again starts with no grant and no refusal.
	g.refuse()
	g.drop("")
	if g.declined() || g.standing() != "" {
		t.Fatalf("after the device was declared again: declined=%v standing=%q", g.declined(), g.standing())
	}
}
