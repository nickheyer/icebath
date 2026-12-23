package server

import (
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
)

func TestClaimTakesAnUnreadResultOnceAndChargesItsCostOnce(t *testing.T) {
	rig := ledgered(t, false)
	g := rig.a.async
	c, _ := g.ledger()
	of := func(r *record) bool { return r.Session == rig.id }
	r := unitRow(t, rig, "deleg_claim", "", "a goal")
	if !g.update(r.ID, func(kept *record) { kept.Cost, kept.Settled = 2, true }) {
		t.Fatal("failed to update cost")
	}
	endUnit(rig, r, "the result", time.Now(), authority.DeliveryPending, finishedEntry(0, "completed"))
	got := g.claim(c, "default", of)
	if len(got) != 1 || got[0].id != r.ID || got[0].profile != "default" || got[0].message != "the result" || got[0].cost != 2 ||
		!got[0].announce || got[0].late || got[0].explain {
		t.Fatalf("claim returned %+v, want result, full cost, and announce", got)
	}
	read := unitOf(t, rig, r.ID)
	if read.claim != g.token(r.ID) || read.Claimer != g.a.processKey() || read.Attempts != 1 || read.Charged != 2 || !read.Announced ||
		!read.Delivered || read.Read || g.unread(read) {
		t.Fatalf("claimed row = %+v, claim %q", read, read.claim)
	}
	if key, ok := authority.HolderProcess(read.claim); !ok || key != g.a.processKey() {
		t.Fatalf("claim token %q has process %q (%t), want %q", read.claim, key, ok, g.a.processKey())
	}
	// Already-claimed results and charged costs are not returned again.
	if again := g.claim(c, "default", of); len(again) != 0 {
		t.Fatalf("second claim returned %+v, want empty", again)
	}
	// Released results are offered again with an incremented attempt count and announce=false.
	if !g.release(c, "default", r.ID, nil) {
		t.Fatal("release failed")
	}
	got = g.claim(c, "default", of)
	if len(got) != 1 || got[0].message != "the result" || got[0].announce || got[0].cost != 0 {
		t.Fatalf("claim after release returned %+v, want result without announce or cost", got)
	}
	if read = unitOf(t, rig, r.ID); read.Attempts != 2 {
		t.Fatalf("row attempts = %d, want 2", read.Attempts)
	}
	// Once delivered, the result is no longer pending or unread.
	g.told(r.ID)
	if read = unitOf(t, rig, r.ID); read != nil && (!read.Read || g.unread(read) || g.owes(read)) {
		t.Fatalf("row after told = %+v, want Read=true", read)
	}
	if again := g.claim(c, "default", of); len(again) != 0 {
		t.Fatalf("claim after told returned %+v, want empty", again)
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
		t.Fatalf("claim returned %+v", got)
	}
	// Failing delivery releases the claim and clears the announcement flag.
	g.settle(&run{}, got[0])
	read := unitOf(t, rig, r.ID)
	if read.claim != "" || read.Announced || !g.unread(read) {
		t.Fatalf("released row: claim=%q announced=%t unread=%t", read.claim, read.Announced, g.unread(read))
	}
	if got = g.claim(c, "default", of); len(got) != 1 || !got[0].announce {
		t.Fatalf("claim after failed delivery = %+v, want announce=true", got)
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
	// Expired pending deliveries are marked dropped by TakeReplayable but remain readable.
	if offered, err := c.TakeReplayable(t.Context(), "default"); err != nil || len(offered) != 0 {
		t.Fatalf("TakeReplayable returned %v, %v, want empty", offered, err)
	}
	read := unitOf(t, rig, r.ID)
	if read.delivery != authority.DeliveryDropped || !late(read) || !g.unread(read) || read.Message != "an old result" {
		t.Fatalf("dropped row: delivery=%q late=%t unread=%t message=%q", read.delivery, late(read), g.unread(read), read.Message)
	}
	got := g.claim(c, "default", of)
	if len(got) != 1 || !got[0].late || !got[0].explain || !got[0].announce || got[0].message != "an old result" {
		t.Fatalf("claim returned %+v, want late=true and explain=true", got)
	}
	if read = unitOf(t, rig, r.ID); read.Placed != g.a.processKey() || read.Claimer != g.a.processKey() || !read.Explained || g.unread(read) {
		t.Fatalf("placed row = %+v", read.facts)
	}
	if again := g.claim(c, "default", of); len(again) != 0 {
		t.Fatalf("second claim returned %+v, want empty", again)
	}
	// Returning a late result clears Placed so it can be claimed again without repeating notices.
	g.mu.Lock()
	g.returned = append(g.returned, r.ID)
	g.mu.Unlock()
	g.returning()
	if read = unitOf(t, rig, r.ID); read.Placed != "" || !g.unread(read) {
		t.Fatalf("returned row: placed=%q unread=%t", read.Placed, g.unread(read))
	}
	if got = g.claim(c, "default", of); len(got) != 1 || !got[0].late || got[0].explain || got[0].announce {
		t.Fatalf("claim after return = %+v, want late=true without explain or announce", got)
	}
	g.told(r.ID)
	if read = unitOf(t, rig, r.ID); read != nil && !read.Read {
		t.Fatalf("row after told = %+v, want Read=true", read)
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
	// A late result placed by a dead process becomes unread again.
	stopped, err := running.Join(rig.cfg.Dir(), running.Process{Purpose: running.AsEmbedded})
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
		t.Fatalf("orphaned row: claimer=%q unread=%t", read.Claimer, g.unread(read))
	}
	if got := g.claim(c, "default", func(r *record) bool { return r.Session == rig.id }); len(got) != 1 || got[0].message != "the result" ||
		!got[0].late {
		t.Fatalf("claim returned %+v, want orphaned late result", got)
	}
	if read = unitOf(t, rig, r.ID); read.Placed != g.a.processKey() {
		t.Fatalf("orphaned result placed by %q, want %q", read.Placed, g.a.processKey())
	}
}
