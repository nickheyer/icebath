package room

import (
	"encoding/json"
	"strings"
	"testing"
)

// testStaged stages work evidence for install:peer over route assuming replica acked sequence acked.
func testStaged(t *testing.T, s *Store, room, route string, acked int64) (Evidence, bool) {
	t.Helper()
	staged, ready, err := s.Stage(t.Context(), room, "install:peer", route, acked)
	testOK(t, "staging evidence for room "+room+" over "+route, err)
	return staged, ready
}

// testStatus records a delivery status for staged evidence sent to install:peer over route.
func testStatus(t *testing.T, s *Store, room, route string, record Evidence, status string) bool {
	t.Helper()
	changed, err := s.SendStatus(t.Context(), room, "install:peer", route, record, status)
	testOK(t, "updating send status for room "+room+" to "+status, err)
	return changed
}

// TestStageAndSendStatus verifies evidence staging, freezing across retries, route blocking on rejection, roster invalidation, corruption quarantine, and authority fencing.
func TestStageAndSendStatus(t *testing.T) {
	t.Run("test_pending_ack_survives_restart_and_fences_authority", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		testAdmit(t, s, 1, "bob", said)
		first := testRecord(t, s, "room")
		staged, ready := testStaged(t, s, "room", "copy-1", 100)
		testTrue(t, "staged evidence ready when acked covers anchor", ready)
		testSame(t, "staged digest", staged.Digest, first.Digest)
		testSame(t, "initial send status", testValue[string](t, s, `SELECT status FROM work_sends`), SendPending)
		_, ready = testStaged(t, s, "room", "copy-1", said.Seq-1)
		testTrue(t, "staged evidence held while replica is behind anchor", !ready)
		testSame(t, "single send row while waiting", testValue[int](t, s, `SELECT COUNT(*) FROM work_sends`), 1)
		testAdmit(t, s, 2, "ann", said)
		again, ready := testStaged(t, s, "room", "copy-1", 100)
		testTrue(t, "frozen evidence resent before ack", ready)
		testSame(t, "revision remains frozen", again.Revision, staged.Revision)
		for _, wrong := range []struct {
			what string
			edit func(*Evidence)
		}{
			{"wrong revision", func(e *Evidence) { e.Revision++ }},
			{"wrong digest", func(e *Evidence) { e.Digest = strings.Repeat("0", 64) }},
			{"wrong authority", func(e *Evidence) { e.Authority, e.Epoch = "install:other", 2 }},
		} {
			changed := staged
			wrong.edit(&changed)
			testTrue(t, "rejecting status update with "+wrong.what, !testStatus(t, s, "room", "copy-1", changed, SendAcked))
		}
		testTrue(t, "rejecting status update on wrong route", !testStatus(t, s, "room", "copy-2", staged, SendAcked))
		_, err := s.SendStatus(ctx, "room", "install:peer", "copy-1", staged, "lost")
		testRefused(t, "rejecting unknown send status", err, ErrInvalid)
		testTrue(t, "acknowledging staged evidence", testStatus(t, s, "room", "copy-1", staged, SendAcked))
		next, ready := testStaged(t, s, "room", "copy-1", 100)
		testTrue(t, "next evidence ready after ack", ready)
		testSame(t, "next staged revision", next.Revision, staged.Revision+1)
		testTrue(t, "marking next evidence invalid", testStatus(t, s, "room", "copy-1", next, SendInvalid))
		_, ready = testStaged(t, s, "room", "copy-1", 100)
		testTrue(t, "blocked evidence not resent on same route", !ready)
		resent, ready := testStaged(t, s, "room", "copy-2", 100)
		testTrue(t, "rejected evidence resent over new route", ready)
		testSame(t, "digest on new route", resent.Digest, next.Digest)
		testSame(t, "updated send route", testValue[string](t, s, `SELECT route FROM work_sends`), "copy-2")
		testTrue(t, "acknowledging evidence on new route", testStatus(t, s, "room", "copy-2", resent, SendAcked))
		_, ready = testStaged(t, s, "room", "copy-2", 100)
		testTrue(t, "acknowledged evidence not resent on same route", !ready)
		retaken, ready := testStaged(t, s, "room", "copy-3", 100)
		testTrue(t, "acknowledged evidence resent on fresh route", ready)
		testSame(t, "digest on fresh route", retaken.Digest, next.Digest)
		raw := testValue[string](t, s, `SELECT record FROM work_sends`)
		_, err = s.Demote(ctx, "room", "install:next", 2)
		testOK(t, "demoting room", err)
		testSame(t, "staged row marked superseded after demotion", testValue[string](t, s, `SELECT disposition || ' ' || status FROM work_sends`),
			"superseded pending")
		testSame(t, "staged record preserved after demotion", testValue[string](t, s, `SELECT record FROM work_sends`), raw)
		testTrue(t, "status update ignored for superseded row", !testStatus(t, s, "room", "copy-3", retaken, SendAcked))
		testRaised(t, "modifying superseded send row", testTry(t, s, `UPDATE work_sends SET room_id = 'other'`),
			testEarlier)
		_, _, err = s.Stage(ctx, "room", "install:peer", "copy-3", 100)
		testRefused(t, "staging evidence for non-hosted room", err, ErrAuthority)
	})
	t.Run("successor evidence includes prior-host disclosure", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testCopyAt(t, s, "copy", 1)
		_, err := s.Promote(ctx, "copy", "", "")
		testOK(t, "promoting replica", err)
		spans, err := s.History(ctx, "copy")
		testOK(t, "reading promoted room history", err)
		lineage, err := digestOf(spans)
		testOK(t, "computing lineage digest", err)
		staged, ready := testStaged(t, s, "copy", "copy-1", 100)
		testTrue(t, "promoted room evidence ready", ready)
		testDeep(t, "promoted room disclosures", staged.Limits, limitsOf(2))
		testSame(t, "promoted room lineage", staged.Lineage, lineage)
		wrong := staged
		wrong.Lineage = strings.Repeat("0", 64)
		testTrue(t, "rejecting status update with mismatched lineage", !testStatus(t, s, "copy", "copy-1", wrong, SendAcked))
		testTrue(t, "acknowledging promoted room evidence", testStatus(t, s, "copy", "copy-1", staged, SendAcked))
	})
	t.Run("roster change replaces frozen evidence", func(t *testing.T) {
		s := testStore(t)
		made := testRoom(t, s, "room")
		testAdmit(t, s, 1, "bob", testSay(t, s, made, "m1", "Hello."))
		staged, _ := testStaged(t, s, "room", "copy-1", 100)
		members := testMembers()
		members[0].Name = "Annie"
		encoded, err := json.Marshal(members)
		testOK(t, "marshaling updated roster", err)
		testExec(t, s, `UPDATE rooms SET members = ? WHERE id = 'room'`, string(encoded))
		renamed, ready := testStaged(t, s, "room", "copy-1", 100)
		testTrue(t, "new evidence staged after roster change", ready)
		testSame(t, "incremented revision after roster change", renamed.Revision, staged.Revision+1)
		testTrue(t, "updated roster digest in staged evidence", renamed.Roster != staged.Roster)
	})
	t.Run("corrupted staged record is quarantined", func(t *testing.T) {
		s := testStore(t)
		made := testRoom(t, s, "room")
		testAdmit(t, s, 1, "bob", testSay(t, s, made, "m1", "Hello."))
		staged, _ := testStaged(t, s, "room", "copy-1", 100)
		testExec(t, s, `UPDATE work_sends SET record = 'broken'`)
		_, ready := testStaged(t, s, "room", "copy-1", 100)
		testTrue(t, "corrupted staged evidence suppressed", !ready)
		testSame(t, "quarantined send row preserves bytes", testValue[string](t, s, `SELECT disposition || ' ' || record FROM work_sends`),
			"invalid broken")
		testTrue(t, "status update ignored for quarantined row", !testStatus(t, s, "room", "copy-1", staged, SendAcked))
		_, ready = testStaged(t, s, "room", "copy-2", 100)
		testTrue(t, "quarantined epoch suppresses new routes", !ready)
	})
	t.Run("full work quota refuses staging", func(t *testing.T) {
		s := testStore(t)
		made := testRoom(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		testAdmit(t, s, 1, "bob", said)
		testFill(t, s, 50)
		testAdmit(t, s, 2, "ann", said)
		_, _, err := s.Stage(t.Context(), "room", "install:peer", "copy-1", 100)
		testRefused(t, "staging rejected when work quota full", err, ErrFull)
	})
}

// TestTakeWork verifies acceptance and monotonicity rules when storing evidence received from a replica's home host.
func TestTakeWork(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	testShared(t, s, "copy")
	sent := *testPushed(t, "copy").Work
	resealed := func(edit func(*Evidence)) Evidence {
		changed := sent
		edit(&changed)
		digest, err := changed.digest()
		testOK(t, "computing updated evidence digest", err)
		changed.Digest = digest
		return changed
	}
	newer := resealed(func(e *Evidence) { e.Revision = 2 })
	testOK(t, "accepting newer evidence", s.TakeWork(ctx, "copy", "install:home", newer))
	copied, err := s.Replica(ctx, "copy", false)
	testOK(t, "reading replica", err)
	testSame(t, "stored evidence revision", copied.Work.Revision, 2)
	testRefused(t, "rejecting older revision", s.TakeWork(ctx, "copy", "install:home", sent), ErrChanged)
	testRefused(t, "rejecting mismatched epoch", s.TakeWork(ctx, "copy", "install:home", resealed(func(e *Evidence) {
		e.Epoch, e.Limits, e.Revision = 2, limitsOf(2), 3
	})), ErrAuthority)
	testRefused(t, "rejecting evidence ahead of replica log", s.TakeWork(ctx, "copy", "install:home", resealed(func(e *Evidence) {
		e.Through, e.Revision = 5, 3
	})), ErrChanged)
	broken := newer
	broken.Through = 0
	testRefused(t, "rejecting evidence with invalid digest", s.TakeWork(ctx, "copy", "install:home", broken), ErrInvalid)
	testRefused(t, "rejecting evidence from wrong home", s.TakeWork(ctx, "copy", "install:other", newer), ErrNoRoom)
	testRefused(t, "rejecting evidence for missing replica", s.TakeWork(ctx, "missing", "install:home", resealed(func(e *Evidence) {
		e.Room = "missing"
	})), ErrNoRoom)
	copied, err = s.Replica(ctx, "copy", false)
	testOK(t, "re-reading replica", err)
	testSame(t, "stored evidence revision unchanged after rejections", copied.Work.Revision, 2)
}
