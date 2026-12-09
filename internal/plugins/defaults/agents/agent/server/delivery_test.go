package server

import (
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

func TestClaimTakesAnUnreadResultOnceAndChargesItsCostOnce(t *testing.T) {
	rig := ledgered(t, false)
	g := rig.a.async
	c, _ := g.ledger()
	of := func(r *record) bool { return r.Session == rig.id }
	r := unitRow(t, rig, "deleg_claim", "", "a goal")
	if !g.update(r.ID, func(kept *record) { kept.Cost, kept.Settled = 2, true }) {
		t.Fatal("the cost was not written")
	}
	endUnit(rig, r, "the result", time.Now(), authority.DeliveryPending, finishedEntry(0, "completed"))
	got := g.claim(c, "default", of)
	if len(got) != 1 || got[0].id != r.ID || got[0].profile != "default" || got[0].message != "the result" || got[0].cost != 2 ||
		!got[0].announce || got[0].late || got[0].explain {
		t.Fatalf("the claim took %+v, want the result, its whole cost and the announcement", got)
	}
	read := unitOf(t, rig, r.ID)
	if read.claim != g.token(r.ID) || read.Claimer != g.a.processKey() || read.Attempts != 1 || read.Charged != 2 || !read.Announced ||
		!read.Delivered || read.Read || g.unread(read) {
		t.Fatalf("the claimed row reads %+v, claim %q", read, read.claim)
	}
	if key, ok := authority.HolderProcess(read.claim); !ok || key != g.a.processKey() {
		t.Fatalf("the claim token %q names %q, %t, want this process", read.claim, key, ok)
	}
	// A result this process holds is not claimed again, and a charged cost is not charged twice
	if again := g.claim(c, "default", of); len(again) != 0 {
		t.Fatalf("a second claim took %+v, want nothing", again)
	}
	// A result given back is offered again with its attempt spent, and the user was shown its title already
	if !g.release(c, "default", r.ID, nil) {
		t.Fatal("the release was not taken")
	}
	got = g.claim(c, "default", of)
	if len(got) != 1 || got[0].message != "the result" || got[0].announce || got[0].cost != 0 {
		t.Fatalf("the claim after the release took %+v, want the result without a second announcement or charge", got)
	}
	if read = unitOf(t, rig, r.ID); read.Attempts != 2 {
		t.Fatalf("the row spent %d attempts, want 2", read.Attempts)
	}
	// Once the session has the result, it is delivered and owed no more
	g.told(r.ID)
	if read = unitOf(t, rig, r.ID); read != nil && (!read.Read || g.unread(read) || g.owes(read)) {
		t.Fatalf("the told row reads %+v, want it delivered", read)
	}
	if again := g.claim(c, "default", of); len(again) != 0 {
		t.Fatalf("a claim after the result was told took %+v", again)
	}
}

func TestFailedDeliveryUndoesTheClaimAndItsNotices(t *testing.T) {
	rig := ledgered(t, false)
	g := rig.a.async
	c, _ := g.ledger()
	of := func(r *record) bool { return r.Session == rig.id }
	r := unitRow(t, rig, "deleg_undo", "", "a goal")
	endUnit(rig, r, "the result", time.Now(), authority.DeliveryPending, finishedEntry(0, "completed"))
	got := g.claim(c, "default", of)
	if len(got) != 1 || !got[0].announce {
		t.Fatalf("the claim took %+v", got)
	}
	// This process does not run the session of a run it never took, so the delivery fails and the claim with its announcement goes back to
	// the ledger
	g.settle(&run{}, got[0])
	read := unitOf(t, rig, r.ID)
	if read.claim != "" || read.Announced || !g.unread(read) {
		t.Fatalf("the released row reads claim %q, announced %t, unread %t", read.claim, read.Announced, g.unread(read))
	}
	if got = g.claim(c, "default", of); len(got) != 1 || !got[0].announce {
		t.Fatalf("the claim after the undo took %+v, want the announcement given again", got)
	}
}

func TestLateResultWaitsInTheQueueAfterTheLedgerDroppedIt(t *testing.T) {
	rig := ledgered(t, false)
	g := rig.a.async
	c, _ := g.ledger()
	of := func(r *record) bool { return r.Session == rig.id }
	r := unitRow(t, rig, "deleg_late", "", "a goal")
	endUnit(rig, r, "an old result", time.Now().Add(-authority.DelegationReplayMaxAge-time.Hour), authority.DeliveryPending,
		finishedEntry(0, "completed"))
	// A start drops the delivery of a result past the replay age, and the result stays readable
	if offered, err := c.TakeReplayable(t.Context(), "default"); err != nil || len(offered) != 0 {
		t.Fatalf("the replay offered %v, %v, want the old result dropped", offered, err)
	}
	read := unitOf(t, rig, r.ID)
	if read.delivery != authority.DeliveryDropped || !late(read) || !g.unread(read) || read.Message != "an old result" {
		t.Fatalf("the dropped row reads delivery %q, late %t, unread %t, message %q", read.delivery, late(read), g.unread(read), read.Message)
	}
	got := g.claim(c, "default", of)
	if len(got) != 1 || !got[0].late || !got[0].explain || !got[0].announce || got[0].message != "an old result" {
		t.Fatalf("the claim took %+v, want the result as a late one with its notice", got)
	}
	if read = unitOf(t, rig, r.ID); read.Placed != g.a.processKey() || read.Claimer != g.a.processKey() || !read.Explained || g.unread(read) {
		t.Fatalf("the placed row reads %+v", read.facts)
	}
	if again := g.claim(c, "default", of); len(again) != 0 {
		t.Fatalf("a second claim took %+v, want nothing", again)
	}
	// A late result given back is placed again by the next claim, without the notices the user saw
	g.mu.Lock()
	g.returned = append(g.returned, r.ID)
	g.mu.Unlock()
	g.returning()
	if read = unitOf(t, rig, r.ID); read.Placed != "" || !g.unread(read) {
		t.Fatalf("the returned row reads placed %q, unread %t", read.Placed, g.unread(read))
	}
	if got = g.claim(c, "default", of); len(got) != 1 || !got[0].late || got[0].explain || got[0].announce {
		t.Fatalf("the claim after the return took %+v, want the late result without its notices", got)
	}
	g.told(r.ID)
	if read = unitOf(t, rig, r.ID); read != nil && !read.Read {
		t.Fatalf("the told late row reads %+v, want it delivered", read)
	}
}

func TestResultOfAProcessThatStoppedIsClaimedAgain(t *testing.T) {
	rig := ledgered(t, false)
	g := rig.a.async
	c, _ := g.ledger()
	r := unitRow(t, rig, "deleg_orphan", "", "a goal")
	endUnit(rig, r, "the result", time.Now().Add(-authority.DelegationReplayMaxAge-time.Hour), authority.DeliveryPending)
	if _, err := c.TakeReplayable(t.Context(), "default"); err != nil {
		t.Fatal(err)
	}
	// A process that is gone placed the late result in its queue, so the result is unread again
	stopped, err := running.Join(rig.cfg.Dir(), running.Process{Purpose: running.AsCommand})
	if err != nil {
		t.Fatal(err)
	}
	stopped.Close()
	if _, err := g.reviseIn(c, "default", r.ID, func(kept *record) bool {
		kept.Placed = stopped.Key()
		return true
	}); err != nil {
		t.Fatal(err)
	}
	read := unitOf(t, rig, r.ID)
	if read.Claimer == "" || !g.unread(read) {
		t.Fatalf("the result placed by a stopped process reads claimer %q, unread %t", read.Claimer, g.unread(read))
	}
	if got := g.claim(c, "default", func(r *record) bool { return r.Session == rig.id }); len(got) != 1 || got[0].message != "the result" ||
		!got[0].late {
		t.Fatalf("the claim took %+v, want the orphaned late result", got)
	}
	if read = unitOf(t, rig, r.ID); read.Placed != g.a.processKey() {
		t.Fatalf("the orphaned result is placed by %q, want this process", read.Placed)
	}
}
