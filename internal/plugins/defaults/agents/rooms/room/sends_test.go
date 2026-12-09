package room

import (
	"encoding/json"
	"strings"
	"testing"
)

// testStaged stages the record of the room for install:peer over the route, the copy keeping the log through the seq given
func testStaged(t *testing.T, s *Store, room, route string, acked int64) (Evidence, bool) {
	t.Helper()
	staged, ready, err := s.Stage(t.Context(), room, "install:peer", route, acked)
	testOK(t, "staging the record of the room "+room+" over "+route, err)
	return staged, ready
}

// testStatus notes how the delivery of the record to install:peer over the route stands, and reports whether it did
func testStatus(t *testing.T, s *Store, room, route string, record Evidence, status string) bool {
	t.Helper()
	changed, err := s.SendStatus(t.Context(), room, "install:peer", route, record, status)
	testOK(t, "noting the delivery of the record of the room "+room+" as "+status, err)
	return changed
}

// The record of a room's work goes to a copy frozen as it was staged, once the copy keeps the log it follows, until the copy takes it, and
// a change of host fences what was staged under the host before. Each subtest that ports an upstream case carries the upstream test
// name from tests/gateway/test_room_work_evidence.py
func TestStageAndSendStatus(t *testing.T) {
	t.Run("test_pending_ack_survives_restart_and_fences_authority", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		testAdmit(t, s, 1, "bob", said)
		first := testRecord(t, s, "room")
		staged, ready := testStaged(t, s, "room", "copy-1", 100)
		testTrue(t, "the record goes once the copy keeps the log it follows", ready)
		testSame(t, "the staged record", staged.Digest, first.Digest)
		testSame(t, "the staged record's status", testValue[string](t, s, `SELECT status FROM work_sends`), SendPending)
		_, ready = testStaged(t, s, "room", "copy-1", said.Seq-1)
		testTrue(t, "the record waits while the copy does not keep the log it follows", !ready)
		testSame(t, "the records staged while the copy is behind", testValue[int](t, s, `SELECT COUNT(*) FROM work_sends`), 1)
		testAdmit(t, s, 2, "ann", said)
		again, ready := testStaged(t, s, "room", "copy-1", 100)
		testTrue(t, "the frozen record goes again", ready)
		testSame(t, "the record staged once the room's work changed", again.Revision, staged.Revision)
		for _, wrong := range []struct {
			what string
			edit func(*Evidence)
		}{
			{"another revision", func(e *Evidence) { e.Revision++ }},
			{"another digest", func(e *Evidence) { e.Digest = strings.Repeat("0", 64) }},
			{"another host", func(e *Evidence) { e.Authority, e.Epoch = "install:other", 2 }},
		} {
			changed := staged
			wrong.edit(&changed)
			testTrue(t, "taking the record with "+wrong.what, !testStatus(t, s, "room", "copy-1", changed, SendAcked))
		}
		testTrue(t, "taking the record over another route", !testStatus(t, s, "room", "copy-2", staged, SendAcked))
		_, err := s.SendStatus(ctx, "room", "install:peer", "copy-1", staged, "lost")
		testRefused(t, "noting a status a delivery never takes", err, ErrInvalid)
		testTrue(t, "taking the staged record", testStatus(t, s, "room", "copy-1", staged, SendAcked))
		next, ready := testStaged(t, s, "room", "copy-1", 100)
		testTrue(t, "the room's record now goes once the copy took the one before", ready)
		testSame(t, "the record staged once the copy took the one before", next.Revision, staged.Revision+1)
		testTrue(t, "refusing the record", testStatus(t, s, "room", "copy-1", next, SendInvalid))
		_, ready = testStaged(t, s, "room", "copy-1", 100)
		testTrue(t, "a record refused over its route does not go over it again", !ready)
		resent, ready := testStaged(t, s, "room", "copy-2", 100)
		testTrue(t, "a record refused over one route goes over another", ready)
		testSame(t, "the record sent over another route", resent.Digest, next.Digest)
		testSame(t, "the route of the record sent again", testValue[string](t, s, `SELECT route FROM work_sends`), "copy-2")
		testTrue(t, "taking the record over the other route", testStatus(t, s, "room", "copy-2", resent, SendAcked))
		_, ready = testStaged(t, s, "room", "copy-2", 100)
		testTrue(t, "a record the copy took does not go again over its route", !ready)
		retaken, ready := testStaged(t, s, "room", "copy-3", 100)
		testTrue(t, "a record the copy took goes again to a copy made again", ready)
		testSame(t, "the record sent to a copy made again", retaken.Digest, next.Digest)
		raw := testValue[string](t, s, `SELECT record FROM work_sends`)
		_, err = s.Demote(ctx, "room", "install:next", 2)
		testOK(t, "giving the room up to the next host", err)
		testSame(t, "the staged record once the room moved", testValue[string](t, s, `SELECT disposition || ' ' || status FROM work_sends`),
			"superseded pending")
		testSame(t, "the bytes of the staged record once the room moved", testValue[string](t, s, `SELECT record FROM work_sends`), raw)
		testTrue(t, "taking the record staged under the host before", !testStatus(t, s, "room", "copy-3", retaken, SendAcked))
		testRaised(t, "moving the record staged under the host before", testTry(t, s, `UPDATE work_sends SET room_id = 'other'`),
			testEarlier)
		_, _, err = s.Stage(ctx, "room", "install:peer", "copy-3", 100)
		testRefused(t, "staging the record of a room another icebath hosts", err, ErrAuthority)
	})
	t.Run("a successor's record states that the work of the hosts before is not in it", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testCopyAt(t, s, "copy", 1)
		_, err := s.Promote(ctx, "copy", "", "")
		testOK(t, "promoting the copy", err)
		spans, err := s.History(ctx, "copy")
		testOK(t, "reading the hosts of the promoted room", err)
		lineage, err := digestOf(spans)
		testOK(t, "making the digest of the hosts", err)
		staged, ready := testStaged(t, s, "copy", "copy-1", 100)
		testTrue(t, "the record of the promoted room goes", ready)
		testDeep(t, "the gaps the record of the promoted room states", staged.Limits, limitsOf(2))
		testSame(t, "the hosts the record of the promoted room follows", staged.Lineage, lineage)
		wrong := staged
		wrong.Lineage = strings.Repeat("0", 64)
		testTrue(t, "taking the record with other hosts", !testStatus(t, s, "copy", "copy-1", wrong, SendAcked))
		testTrue(t, "taking the record", testStatus(t, s, "copy", "copy-1", staged, SendAcked))
	})
	t.Run("a frozen record whose roster the room no longer has gives way", func(t *testing.T) {
		s := testStore(t)
		made := testRoom(t, s, "room")
		testAdmit(t, s, 1, "bob", testSay(t, s, made, "m1", "Hello."))
		staged, _ := testStaged(t, s, "room", "copy-1", 100)
		members := testMembers()
		members[0].Name = "Annie"
		encoded, err := json.Marshal(members)
		testOK(t, "encoding the roster", err)
		testExec(t, s, `UPDATE rooms SET members = ? WHERE id = 'room'`, string(encoded))
		renamed, ready := testStaged(t, s, "room", "copy-1", 100)
		testTrue(t, "the room's record now goes in place of the frozen one", ready)
		testSame(t, "the revision staged once the roster changed", renamed.Revision, staged.Revision+1)
		testTrue(t, "the roster of the record staged once the roster changed", renamed.Roster != staged.Roster)
	})
	t.Run("a staged record that does not read back is set aside", func(t *testing.T) {
		s := testStore(t)
		made := testRoom(t, s, "room")
		testAdmit(t, s, 1, "bob", testSay(t, s, made, "m1", "Hello."))
		staged, _ := testStaged(t, s, "room", "copy-1", 100)
		testExec(t, s, `UPDATE work_sends SET record = 'broken'`)
		_, ready := testStaged(t, s, "room", "copy-1", 100)
		testTrue(t, "a damaged staged record does not go", !ready)
		testSame(t, "the damaged staged record", testValue[string](t, s, `SELECT disposition || ' ' || record FROM work_sends`),
			"invalid broken")
		testTrue(t, "taking the damaged staged record", !testStatus(t, s, "room", "copy-1", staged, SendAcked))
		_, ready = testStaged(t, s, "room", "copy-2", 100)
		testTrue(t, "nothing goes to the installation once its staged record was set aside", !ready)
	})
	t.Run("full work tables refuse a record staged", func(t *testing.T) {
		s := testStore(t)
		made := testRoom(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		testAdmit(t, s, 1, "bob", said)
		testFill(t, s, 50)
		testAdmit(t, s, 2, "ann", said)
		_, _, err := s.Stage(t.Context(), "room", "install:peer", "copy-1", 100)
		testRefused(t, "staging a record with the work tables full", err, ErrFull)
	})
}

// A copy keeps the record of work its home sends once the copy keeps the log the record follows, and never an older one
func TestTakeWork(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	testShared(t, s, "copy")
	sent := *testPushed(t, "copy").Work
	resealed := func(edit func(*Evidence)) Evidence {
		changed := sent
		edit(&changed)
		digest, err := changed.digest()
		testOK(t, "making the digest of the changed record", err)
		changed.Digest = digest
		return changed
	}
	newer := resealed(func(e *Evidence) { e.Revision = 2 })
	testOK(t, "keeping a newer record", s.TakeWork(ctx, "copy", "install:home", newer))
	copied, err := s.Replica(ctx, "copy", false)
	testOK(t, "reading the copy", err)
	testSame(t, "the revision of the record the copy keeps", copied.Work.Revision, 2)
	testRefused(t, "keeping an older record", s.TakeWork(ctx, "copy", "install:home", sent), ErrChanged)
	testRefused(t, "keeping a record of another epoch", s.TakeWork(ctx, "copy", "install:home", resealed(func(e *Evidence) {
		e.Epoch, e.Limits, e.Revision = 2, limitsOf(2), 3
	})), ErrAuthority)
	testRefused(t, "keeping a record past the log the copy keeps", s.TakeWork(ctx, "copy", "install:home", resealed(func(e *Evidence) {
		e.Through, e.Revision = 5, 3
	})), ErrChanged)
	broken := newer
	broken.Through = 0
	testRefused(t, "keeping a record that does not match its digest", s.TakeWork(ctx, "copy", "install:home", broken), ErrInvalid)
	testRefused(t, "keeping a record from another home", s.TakeWork(ctx, "copy", "install:other", newer), ErrNoRoom)
	testRefused(t, "keeping a record for a room with no copy", s.TakeWork(ctx, "missing", "install:home", resealed(func(e *Evidence) {
		e.Room = "missing"
	})), ErrNoRoom)
	copied, err = s.Replica(ctx, "copy", false)
	testOK(t, "reading the copy again", err)
	testSame(t, "the revision the copy keeps after the refused records", copied.Work.Revision, 2)
}
