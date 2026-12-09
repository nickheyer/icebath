package room

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

// The words that the work table triggers raise
const (
	testFull     = "The room work records are full."
	testEarlier  = "A room work record from an earlier host never changes."
	testOutcome  = "The delivery outcome for a room work record from an earlier host never changes."
	testEvidence = "Invalid room work evidence never changes."
)

// The statements that the trigger tests write rows with: a work record, a work record sent to an installation, and a work record written
// again under its key
const (
	testWorkRow = `INSERT INTO work (room_id, authority, epoch, revision, digest, record, captured_at) VALUES (?, ?, ?, 1, 'd', ?, 0)`
	testSendRow = `INSERT INTO work_sends (room_id, authority, epoch, installation, route, revision, digest, record, status) VALUES ` +
		`(?, ?, ?, ?, 'route-1', 1, 'd', ?, ?)`
	testRewrite = `INSERT INTO work (room_id, authority, epoch, revision, digest, record, captured_at) VALUES (?, ?, ?, 1, 'd', ?, 0) ON ` +
		`CONFLICT (room_id, authority, epoch) DO UPDATE SET record = excluded.record`
)

// testList notes a failure when the texts differ from the texts expected, in order. A nil list and an empty list are the same
func testList(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s: expected %q, got %q", what, want, got)
	}
}

// testHomes reads the homes recorded for the member in the room
func testHomes(t *testing.T, s *Store, room, member string) []string {
	t.Helper()
	homes, err := s.Homes(t.Context(), room, member)
	testOK(t, "reading the homes for "+member+" in "+room, err)
	return homes
}

// testAttempt reads the home recorded for one try at a member task, or an empty home when no home was recorded
func testAttempt(t *testing.T, s *Store, room, member, task string, generation int64) string {
	t.Helper()
	home, ok, err := s.AttemptHome(t.Context(), room, member, task, generation)
	testOK(t, fmt.Sprintf("reading the attempt home for %s at try %d", task, generation), err)
	if !ok && home != "" {
		t.Errorf("the attempt home for %s at try %d: expected an empty home without a record, got %q", task, generation, home)
	}
	return home
}

// testTry runs one statement in its own write and returns the error from that statement. Tests use it for writes that a trigger may refuse
func testTry(t *testing.T, s *Store, query string, args ...any) error {
	t.Helper()
	return s.write(t.Context(), func(x *tx) error {
		_, err := x.ExecContext(t.Context(), query, args...)
		return err
	})
}

// testRaised notes a failure unless the write failed with the words that a schema trigger raises
func testRaised(t *testing.T, what string, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s: expected the trigger to raise %q, got %v", what, want, err)
	}
}

// testGuarded makes the room with the id room, owned by alice, that seats the local members ann and bob and the remote member rex
func testGuarded(t *testing.T, s *Store, id string) Room {
	t.Helper()
	members := []Member{{ID: "ann", Profile: "default", Handle: "ann"}, {ID: "bob", Profile: "work", Handle: "bob"},
		{ID: "rex", Handle: "rex", Peer: &Peer{Installation: "install:peer", Profile: "work", URL: "https://peer.example/p/work"}}}
	made, fresh, err := s.Create(t.Context(), Spec{ID: id, Name: "Room " + id, Members: members, Owner: &OwnerClaim{Epoch: 1,
		Actor: "alice"}})
	testOK(t, "making the guarded room "+id, err)
	testTrue(t, "the guarded room "+id+" is new", fresh)
	return made
}

// The member homes and the attempt homes for a room keep the order and the first home recorded, and Disband forgets them with the room.
// Each subtest that ports an upstream case carries the upstream test name from tests/contracts/gateway/test_hosted_rooms_contract.py
func TestMemberHomes(t *testing.T) {
	t.Run("test_member_homes_append_in_first_recorded_order_once_each", func(t *testing.T) {
		s, other := testStore(t), testStore(t)
		ctx := t.Context()
		testList(t, "the homes before any home was recorded", testHomes(t, s, "room", "ann"), nil)
		for _, home := range []string{"/homes/b", "/homes/a", "/homes/b"} {
			testOK(t, "recording the home "+home, s.RecordHome(ctx, "room", "ann", home))
		}
		testList(t, "the homes for ann, in the order they were first recorded", testHomes(t, s, "room", "ann"), []string{"/homes/b",
			"/homes/a"})
		testSame(t, "the place for the second home", testValue[int64](t, s, `SELECT ordinal FROM homes WHERE room_id = 'room' AND `+
			`member_id = 'ann' AND home = '/homes/a'`), 2)
		testList(t, "the homes for bob", testHomes(t, s, "room", "bob"), nil)
		testList(t, "the homes for ann in the rooms file in another folder", testHomes(t, other, "room", "ann"), nil)
		testOK(t, "recording a first home for bob", s.RecordHome(ctx, "room", "bob", "/homes/c"))
		testSame(t, "the place for the first home recorded for bob", testValue[int64](t, s, `SELECT ordinal FROM homes WHERE `+
			`room_id = 'room' AND member_id = 'bob'`), 1)
	})
	t.Run("a home needs a room id, a member id and text within the limit", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		for _, record := range []struct{ what, room, member, home string }{
			{"a room id with a space", "bad id", "ann", "/homes/a"},
			{"a member id with a space", "room", "bad id", "/homes/a"},
			{"an empty home", "room", "ann", ""},
			{"a home over the byte limit", "room", "ann", strings.Repeat("h", maxHome+1)},
			{"a home that is not text", "room", "ann", "/homes/\xff"},
		} {
			testRefused(t, "recording a member home with "+record.what, s.RecordHome(ctx, record.room, record.member, record.home),
				ErrInvalid)
			testRefused(t, "recording an attempt home with "+record.what, s.RecordAttemptHome(ctx, record.room, record.member, "task", 1,
				record.home), ErrInvalid)
		}
		testRefused(t, "recording an attempt home with a task id with a space", s.RecordAttemptHome(ctx, "room", "ann", "bad task", 1,
			"/homes/a"), ErrInvalid)
		testRefused(t, "recording an attempt home at try 0", s.RecordAttemptHome(ctx, "room", "ann", "task", 0, "/homes/a"), ErrInvalid)
		testOK(t, "recording a home at the byte limit", s.RecordHome(ctx, "room", "ann", strings.Repeat("h", maxHome)))
		testOK(t, "recording an attempt home at the byte limit", s.RecordAttemptHome(ctx, "room", "ann", "task", 1, strings.Repeat("h",
			maxHome)))
	})
	t.Run("test_disband_forgets_only_that_rooms_member_homes", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		pairs := [][2]string{{"room", "ann"}, {"room", "bob"}, {"room-2", "ann"}, {"roo", "ann"}}
		for _, pair := range pairs {
			home := "/homes/" + pair[0] + "/" + pair[1]
			testOK(t, "recording the home "+home, s.RecordHome(ctx, pair[0], pair[1], home))
			testOK(t, "recording the attempt home "+home+"/t", s.RecordAttemptHome(ctx, pair[0], pair[1], "t", 1, home+"/t"))
		}
		_, err := s.Disband(ctx, made.Binding())
		testOK(t, "disbanding the room", err)
		testList(t, "the homes for ann in the disbanded room", testHomes(t, s, "room", "ann"), nil)
		testList(t, "the homes for bob in the disbanded room", testHomes(t, s, "room", "bob"), nil)
		testList(t, "the homes for ann in room-2", testHomes(t, s, "room-2", "ann"), []string{"/homes/room-2/ann"})
		testList(t, "the homes for ann in roo", testHomes(t, s, "roo", "ann"), []string{"/homes/roo/ann"})
		// The room attempt homes go with the member homes, and other rooms keep theirs
		testSame(t, "the attempt home for ann in the disbanded room", testAttempt(t, s, "room", "ann", "t", 1), "")
		testSame(t, "the attempt home for ann in room-2", testAttempt(t, s, "room-2", "ann", "t", 1), "/homes/room-2/ann/t")
		testSame(t, "the attempt home for ann in roo", testAttempt(t, s, "roo", "ann", "t", 1), "/homes/roo/ann/t")
	})
	t.Run("test_attempt_homes_keep_the_first_home_and_name_the_stopping_attempts", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		lease, err := s.Acquire(ctx, made.Binding(), "proc", testHold)
		testOK(t, "taking the room lease", err)
		first := testAdmit(t, s, 1, "ann", said)
		attempt, err := s.Start(ctx, first.Identity, lease, 0)
		testOK(t, "starting the first task", err)
		testSame(t, "the first try at the first task", attempt.Generation, 1)
		testOK(t, "recording the first attempt home", s.RecordAttemptHome(ctx, "room", "ann", first.Task, 1, "/homes/old"))
		testOK(t, "recording another home for the same try", s.RecordAttemptHome(ctx, "room", "ann", first.Task, 1, "/homes/new"))
		testSame(t, "the attempt home for the first try", testAttempt(t, s, "room", "ann", first.Task, 1), "/homes/old")
		testSame(t, "the attempt home for a try never recorded", testAttempt(t, s, "room", "ann", first.Task, 2), "")
		stopping, err := s.StoppingHomes(ctx, "room", "ann")
		testOK(t, "reading the stopping homes while the try runs", err)
		testList(t, "the stopping homes while the try runs", stopping, nil)
		halted, err := s.BeginStop(ctx, first.Identity, "stop-1", 0)
		testOK(t, "asking the running try to stop", err)
		stopping, err = s.StoppingHomes(ctx, "room", "ann")
		testOK(t, "reading the stopping homes for ann", err)
		testList(t, "the stopping homes for ann while the try stops", stopping, []string{"/homes/old"})
		stopping, err = s.StoppingHomes(ctx, "room", "bob")
		testOK(t, "reading the stopping homes for bob", err)
		testList(t, "the stopping homes for bob", stopping, nil)
		_, err = s.CompleteStop(ctx, first.Identity, "stop-1", halted.Cancels)
		testOK(t, "confirming the stop", err)
		stopping, err = s.StoppingHomes(ctx, "room", "ann")
		testOK(t, "reading the stopping homes after the stop", err)
		testList(t, "the stopping homes once the try was cancelled", stopping, nil)
		testSame(t, "the attempt home once the try was cancelled", testAttempt(t, s, "room", "ann", first.Task, 1), "/homes/old")
		// A deferred try counts as stopping, and each home appears once across the tries that may still answer
		second := testAdmit(t, s, 2, "ann", said)
		deferred, err := s.Start(ctx, second.Identity, lease, 0)
		testOK(t, "starting the second task", err)
		testOK(t, "recording the second attempt home", s.RecordAttemptHome(ctx, "room", "ann", second.Task, 1, "/homes/two"))
		_, err = s.DeferRunning(ctx, deferred, "The member was not reached.")
		testOK(t, "deferring the second task", err)
		third := testAdmit(t, s, 3, "ann", said)
		_, err = s.Start(ctx, third.Identity, lease, 0)
		testOK(t, "starting the third task", err)
		testOK(t, "recording the third attempt home", s.RecordAttemptHome(ctx, "room", "ann", third.Task, 1, "/homes/two"))
		_, err = s.BeginStop(ctx, third.Identity, "stop-3", 0)
		testOK(t, "asking the third try to stop", err)
		stopping, err = s.StoppingHomes(ctx, "room", "ann")
		testOK(t, "reading the stopping homes with a deferred try and a stopping try", err)
		testList(t, "the stopping homes with a deferred try and a stopping try", stopping, []string{"/homes/two"})
		testSame(t, "the cancelled try home after later records", testAttempt(t, s, "room", "ann", first.Task, 1), "")
	})
	t.Run("test_recording_an_attempt_home_drops_the_members_attempts_that_are_over", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		lease, err := s.Acquire(ctx, made.Binding(), "proc", testHold)
		testOK(t, "taking the room lease", err)
		over := testAdmit(t, s, 1, "ann", said)
		attempt, err := s.Start(ctx, over.Identity, lease, 0)
		testOK(t, "starting the task that ends", err)
		_, err = s.Settle(ctx, attempt, "settle-1", Settled, Result{Text: "Done."})
		testOK(t, "settling the task that ends", err)
		live := testAdmit(t, s, 2, "ann", said)
		_, err = s.Start(ctx, live.Identity, lease, 0)
		testOK(t, "starting the live task", err)
		tries := []struct {
			task       string
			generation int64
			kept       bool
		}{{over.Task, 1, false}, {live.Task, 1, true}, {live.Task, 2, false}, {"gone", 1, false}}
		for _, try := range tries {
			home := fmt.Sprintf("/homes/%s/%d", try.task, try.generation)
			testOK(t, "recording the attempt home "+home, s.RecordAttemptHome(ctx, "room", "ann", try.task, try.generation, home))
		}
		testOK(t, "recording an attempt home for bob", s.RecordAttemptHome(ctx, "room", "bob", "gone", 1, "/homes/bob"))
		testOK(t, "recording the next attempt home for ann", s.RecordAttemptHome(ctx, "room", "ann", "task-3", 1, "/homes/next"))
		for _, try := range tries {
			want := ""
			if try.kept {
				want = fmt.Sprintf("/homes/%s/%d", try.task, try.generation)
			}
			testSame(t, fmt.Sprintf("the attempt home for %s at try %d", try.task, try.generation), testAttempt(t, s, "room", "ann",
				try.task, try.generation), want)
		}
		testSame(t, "the attempt home just recorded", testAttempt(t, s, "room", "ann", "task-3", 1), "/homes/next")
		testSame(t, "the attempt home for bob", testAttempt(t, s, "room", "bob", "gone", 1), "/homes/bob")
		testList(t, "the member homes for ann", testHomes(t, s, "room", "ann"), nil)
		// A try that the lease before left running turns indeterminate, and an indeterminate try is still live
		_, _, lost := testTakeOver(t, s, made, "proc-2")
		testDeep(t, "the tries lost with the lease before", lost, []Identity{live.Identity})
		testOK(t, "recording an attempt home after the takeover", s.RecordAttemptHome(ctx, "room", "ann", "task-4", 1, "/homes/four"))
		testSame(t, "the attempt home for the indeterminate try", testAttempt(t, s, "room", "ann", live.Task, 1),
			fmt.Sprintf("/homes/%s/1", live.Task))
		testSame(t, "the attempt home recorded before the takeover", testAttempt(t, s, "room", "ann", "task-3", 1), "")
	})
	t.Run("test_disband_waits_for_unexpired_held_grants_and_drops_expired_ones", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		owe := func(room, member, grant string, expires int64, held int) {
			testExec(t, s, `INSERT INTO owed (room_id, member_id, digest, url, grant_token, expires_at, next_at, created_at, held) VALUES `+
				`(?, ?, ?, 'u', ?, ?, ?, ?, ?)`, room, member, GrantDigest(grant), grant, expires, expires, testPast(), held)
		}
		later := time.Now().Add(time.Hour).UnixMilli()
		owe("room", "bob", "g-soon", testPast(), 1)
		owe("room", "bob", "g-late", later, 1)
		owe("room", "ann", "g-owed", later, 0)
		owe("room-2", "bob", "g-other", later, 1)
		testOK(t, "recording a member home", s.RecordHome(ctx, "room", "ann", "/homes/a"))
		_, err := s.Disband(ctx, made.Binding())
		testRefused(t, "disbanding while a held grant is live", err, ErrHeldGrants)
		testWords(t, "the held grants refusal", err, "This room still has member grants to revoke. Try Disband again in a moment.")
		found, err := s.Room(ctx, "room", false)
		testOK(t, "reading the room after the refused disband", err)
		testSame(t, "the newest log seq after the refused disband", found.Latest, 1)
		testList(t, "the homes after the refused disband", testHomes(t, s, "room", "ann"), []string{"/homes/a"})
		testSame(t, "the held grants after the refused disband", testValue[int](t, s, `SELECT COUNT(*) FROM owed WHERE room_id = 'room' `+
			`AND held = 1`), 2)
		testExec(t, s, `UPDATE owed SET expires_at = ? WHERE grant_token = 'g-late'`, testPast())
		left, err := s.Disband(ctx, made.Binding())
		testOK(t, "disbanding once every held grant expired", err)
		testTrue(t, "the disband is new", !left.Replayed)
		testTrue(t, "the disband wrote its event", left.Event != nil)
		testSame(t, "the held grants left for the disbanded room", testValue[int](t, s, `SELECT COUNT(*) FROM owed WHERE room_id = `+
			`'room' AND held = 1`), 0)
		testSame(t, "the grant revokes still owed for the disbanded room", testValue[int](t, s, `SELECT COUNT(*) FROM owed WHERE `+
			`room_id = 'room' AND held = 0`), 1)
		testSame(t, "the held grants for another room", testValue[int](t, s, `SELECT COUNT(*) FROM owed WHERE room_id = 'room-2'`), 1)
		testList(t, "the homes after the disband", testHomes(t, s, "room", "ann"), nil)
	})
}

// Authorized runs the member check behind the epoch fence. Each subtest that ports an upstream case carries the upstream test name from
// tests/contracts/gateway/test_hosted_rooms_contract.py
func TestMemberAuthorized(t *testing.T) {
	testSame(t, "the submit operation", GuardSubmit, "submit")
	testSame(t, "the execute operation", GuardExecute, "execute")
	t.Run("test_member_authorized_requires_owner_room_authority_seat_and_home", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testGuarded(t, s, "room")
		guard := Guard{Room: "room", Owner: "alice", Authority: made.Authority, Epoch: 1, Member: "ann", Profile: "default", Current: true}
		ok, err := s.Authorized(ctx, guard, 1, GuardSubmit)
		testOK(t, "checking the seated member", err)
		testTrue(t, "the seated member passes the check", ok)
		// Each check fails on its own, in this order: the owner, the live room, the host, a seated local member and the home
		for _, change := range []struct {
			what string
			edit func(*Guard)
		}{
			{"another owner", func(g *Guard) { g.Owner = "bob" }},
			{"a missing room", func(g *Guard) { g.Room = "missing" }},
			{"another host", func(g *Guard) { g.Authority = "install:other" }},
			{"another epoch", func(g *Guard) { g.Epoch = 2 }},
			{"a member without a seat", func(g *Guard) { g.Member = "cat" }},
			{"another profile for the member", func(g *Guard) { g.Profile = "work" }},
			{"a remote member", func(g *Guard) { g.Member, g.Profile = "rex", "" }},
			{"a stale member home", func(g *Guard) { g.Current = false }},
		} {
			changed := guard
			change.edit(&changed)
			ok, err := s.Authorized(ctx, changed, 1, GuardSubmit)
			testOK(t, "checking a guard with "+change.what, err)
			testTrue(t, "a guard with "+change.what+" fails the check", !ok)
		}
	})
	t.Run("test_member_authorized_fences_the_epoch_first", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testGuarded(t, s, "room")
		guard := Guard{Room: "room", Owner: "alice", Authority: made.Authority, Epoch: 1, Member: "ann", Profile: "default", Current: true}
		_, err := s.Authorized(ctx, guard, 2, GuardSubmit)
		testRefused(t, "checking at a stale epoch", err, ErrAuthority)
		stranger := guard
		stranger.Owner = "bob"
		_, err = s.Authorized(ctx, stranger, 2, GuardSubmit)
		testRefused(t, "checking another owner at a stale epoch", err, ErrAuthority)
		_, err = s.Authorized(ctx, guard, 0, GuardSubmit)
		testRefused(t, "checking at epoch 0", err, ErrInvalid)
		ok, err := s.Authorized(ctx, guard, 1, GuardSubmit)
		testOK(t, "checking at the current epoch", err)
		testTrue(t, "the member passes the check at the current epoch", ok)
		_, err = s.Demote(ctx, "room", "install:elsewhere", 2)
		testOK(t, "giving the room up to another icebath", err)
		_, err = s.Authorized(ctx, guard, 2, GuardSubmit)
		testRefused(t, "checking after another icebath took the room", err, ErrAuthority)
	})
	t.Run("test_member_authorized_needs_the_owner_key_and_a_live_room", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		plain := testRoom(t, s, "plain")
		for _, owner := range []string{"alice", ""} {
			guard := Guard{Room: "plain", Owner: owner, Authority: plain.Authority, Epoch: 1, Member: "ann", Profile: "default",
				Current: true}
			ok, err := s.Authorized(ctx, guard, 1, GuardSubmit)
			testOK(t, "checking a member in a room nobody owns", err)
			testTrue(t, "a member in a room nobody owns fails the check with the owner "+owner, !ok)
		}
		owned := testGuarded(t, s, "owned")
		_, err := s.Disband(ctx, owned.Binding())
		testOK(t, "disbanding the owned room", err)
		guard := Guard{Room: "owned", Owner: "alice", Authority: owned.Authority, Epoch: 1, Member: "ann", Profile: "default", Current: true}
		ok, err := s.Authorized(ctx, guard, 1, GuardSubmit)
		testOK(t, "checking a member in a disbanded room", err)
		testTrue(t, "a member in a disbanded room fails the check", !ok)
	})
	t.Run("test_member_authorized_with_a_task_needs_its_task_row", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testGuarded(t, s, "room")
		missing := testIdentity("room", 9)
		guard := Guard{Room: "room", Owner: "alice", Authority: made.Authority, Epoch: 1, Member: "ann", Profile: "default", Current: true,
			Task: &missing, Generation: 1}
		for _, operation := range []string{GuardSubmit, GuardExecute, "control"} {
			ok, err := s.Authorized(ctx, guard, 1, operation)
			testOK(t, "checking a task the room does not have for "+operation, err)
			testTrue(t, "a task without its row fails the check for "+operation, !ok)
		}
	})
	t.Run("a guarded task must be the running try for the member", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testGuarded(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		lease, err := s.Acquire(ctx, made.Binding(), "proc", testHold)
		testOK(t, "taking the room lease", err)
		task := testAdmit(t, s, 1, "ann", said)
		attempt, err := s.Start(ctx, task.Identity, lease, 0)
		testOK(t, "starting the task", err)
		guard := Guard{Room: "room", Owner: "alice", Authority: made.Authority, Epoch: 1, Member: "ann", Profile: "default", Current: true,
			Task: &task.Identity, Generation: attempt.Generation}
		check := func(what string, guard Guard, operation string, want bool) {
			t.Helper()
			ok, err := s.Authorized(ctx, guard, 1, operation)
			testOK(t, "checking "+what, err)
			testSame(t, what, ok, want)
		}
		for _, operation := range []string{GuardSubmit, GuardExecute, "control"} {
			check("the running try for "+operation, guard, operation, true)
		}
		later := guard
		later.Generation = 2
		check("another try at the task", later, GuardSubmit, false)
		turn := task.Identity
		turn.Turn = "turn-999"
		other := guard
		other.Task = &turn
		check("the task under another turn", other, GuardSubmit, false)
		bob := guard
		bob.Member, bob.Profile = "bob", "work"
		check("a member that does not answer the task", bob, GuardSubmit, false)
		halted, err := s.BeginStop(ctx, task.Identity, "stop-1", 0)
		testOK(t, "asking the try to stop", err)
		check("the stopping try for submit", guard, GuardSubmit, false)
		check("the stopping try for execute", guard, GuardExecute, false)
		check("the stopping try for any other operation", guard, "control", true)
		_, err = s.CompleteStop(ctx, task.Identity, "stop-1", halted.Cancels)
		testOK(t, "confirming the stop", err)
		check("the cancelled try", guard, "control", false)
		second := testAdmit(t, s, 2, "ann", said)
		deferred, err := s.Start(ctx, second.Identity, lease, 0)
		testOK(t, "starting the second task", err)
		_, err = s.DeferRunning(ctx, deferred, "The member was not reached.")
		testOK(t, "deferring the second task", err)
		put := guard
		put.Task, put.Generation = &second.Identity, deferred.Generation
		check("the deferred try", put, "control", false)
	})
	t.Run("test_member_authorized_reads_the_profile_placement_only", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		authority, err := s.Authority(ctx)
		testOK(t, "opening the store", err)
		testShared(t, s, "shared")
		// Another icebath hosts this room, so the room has no owner here and this icebath authorizes nobody in it
		testRefused(t, "claiming the shared room", s.ClaimOwner(ctx, 1, "shared", "alice", nil), ErrOwner)
		guard := Guard{Room: "shared", Owner: "alice", Authority: authority, Epoch: 1, Member: "ann", Profile: "default", Current: true}
		ok, err := s.Authorized(ctx, guard, 1, GuardSubmit)
		testOK(t, "checking a member in the shared room", err)
		testTrue(t, "a member in the shared room fails the check", !ok)
	})
	t.Run("the member guard gives the answer of Authorized for every check", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testGuarded(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		lease, err := s.Acquire(ctx, made.Binding(), "proc", testHold)
		testOK(t, "taking the room lease", err)
		task := testAdmit(t, s, 1, "ann", said)
		attempt, err := s.Start(ctx, task.Identity, lease, 0)
		testOK(t, "starting the task", err)
		missing := testIdentity("room", 9)
		// What Authorized answers for a guard: it passes, it fails, the fence refuses it, or the guard is not well formed. The guard
		// answers the first with its release, the next two with the member refusal, and the last with the same failure
		const (
			passes  = "passes"
			fails   = "fails"
			fenced  = "fenced"
			invalid = "invalid"
		)
		same := func(what string, edit func(*Guard), epoch int64, operation, want string) {
			t.Helper()
			guard := Guard{Room: "room", Owner: "alice", Authority: made.Authority, Epoch: 1, Member: "ann", Profile: "default",
				Current: true}
			edit(&guard)
			ok, checked := s.Authorized(ctx, guard, epoch, operation)
			release, held := s.Guarded(guard, epoch).Hold(ctx, operation)
			if release != nil {
				release()
			}
			switch want {
			case passes:
				testOK(t, "checking "+what, checked)
				testTrue(t, what+" passes the check", ok)
				testOK(t, "holding the guard of "+what, held)
				testTrue(t, "the guard of "+what+" gives its release", release != nil)
			case fails:
				testOK(t, "checking "+what, checked)
				testTrue(t, what+" fails the check", !ok)
				testRefused(t, "holding the guard of "+what, held, authority.MemberRefused())
			case fenced:
				testRefused(t, "checking "+what, checked, ErrAuthority)
				testRefused(t, "holding the guard of "+what, held, authority.MemberRefused())
			case invalid:
				testRefused(t, "checking "+what, checked, ErrInvalid)
				testRefused(t, "holding the guard of "+what, held, ErrInvalid)
				testTrue(t, "the guard of "+what+" is a failure, never a member refusal", !errors.Is(held, authority.MemberRefused()))
			}
			if want != passes {
				testTrue(t, "the guard of "+what+" gives no release", release == nil)
			}
			testTrue(t, "the guard of "+what+" leaves the rooms writer free", testWriter(t, s))
		}
		running := func(g *Guard) { g.Task, g.Generation = &task.Identity, attempt.Generation }
		checks := []struct {
			what      string
			edit      func(*Guard)
			epoch     int64
			operation string
			want      string
		}{
			{"the seated member", func(*Guard) {}, 1, GuardSubmit, passes},
			{"another owner", func(g *Guard) { g.Owner = "bob" }, 1, GuardSubmit, fails},
			{"a missing room", func(g *Guard) { g.Room = "missing" }, 1, GuardSubmit, fails},
			{"another host", func(g *Guard) { g.Authority = "install:other" }, 1, GuardSubmit, fails},
			{"another epoch of the room", func(g *Guard) { g.Epoch = 2 }, 1, GuardSubmit, fails},
			{"a member without a seat", func(g *Guard) { g.Member = "cat" }, 1, GuardSubmit, fails},
			{"another profile for the member", func(g *Guard) { g.Profile = "work" }, 1, GuardSubmit, fails},
			{"a remote member", func(g *Guard) { g.Member, g.Profile = "rex", "" }, 1, GuardSubmit, fails},
			{"a stale member home", func(g *Guard) { g.Current = false }, 1, GuardSubmit, fails},
			{"a stale epoch", func(*Guard) {}, 2, GuardSubmit, fenced},
			{"another owner at a stale epoch", func(g *Guard) { g.Owner = "bob" }, 2, GuardSubmit, fenced},
			{"epoch 0", func(*Guard) {}, 0, GuardSubmit, invalid},
			{"the running try for submit", running, 1, GuardSubmit, passes},
			{"the running try for execute", running, 1, GuardExecute, passes},
			{"the running try for another operation", running, 1, "control", passes},
			{"a task without its row", func(g *Guard) { g.Task, g.Generation = &missing, 1 }, 1, "control", fails},
			{"another try at the task", func(g *Guard) {
				running(g)
				g.Generation++
			}, 1, GuardSubmit, fails},
			{"a member that does not answer the task", func(g *Guard) {
				running(g)
				g.Member, g.Profile = "bob", "work"
			}, 1, GuardSubmit, fails},
		}
		for _, check := range checks {
			same(check.what, check.edit, check.epoch, check.operation, check.want)
		}
		_, err = s.BeginStop(ctx, task.Identity, "stop-1", 0)
		testOK(t, "asking the try to stop", err)
		same("the stopping try for submit", running, 1, GuardSubmit, fails)
		same("the stopping try for execute", running, 1, GuardExecute, fails)
		same("the stopping try for another operation", running, 1, "control", passes)
		_, err = s.Demote(ctx, "room", "install:elsewhere", 2)
		testOK(t, "giving the room up to another icebath", err)
		same("the member once another icebath hosts the room", func(*Guard) {}, 2, GuardSubmit, fenced)
	})
}

// The schema triggers bound the work tables together and keep the records from an earlier host unchanged. Each subtest pins the
// refusing case and the allowed case for its triggers, with the words that each trigger raises
func TestWorkTableTriggers(t *testing.T) {
	// A work row takes 20 bytes, then the bytes for room, revision, digest, record, host and epoch: 36 bytes past the record here
	big := strings.Repeat("x", 4<<20-1000)
	t.Run("work_budget_insert and work_budget_update bound the bytes", func(t *testing.T) {
		s := testStore(t)
		testRoom(t, s, "room")
		testOK(t, "a record that leaves 964 bytes free", testTry(t, s, testWorkRow, "room", "install:a", 1, big))
		testRaised(t, "a second record past the byte budget", testTry(t, s, testWorkRow, "room", "install:b", 1, strings.Repeat("y",
			2000)), testFull)
		testOK(t, "a second record within the byte budget", testTry(t, s, testWorkRow, "room", "install:b", 1, strings.Repeat("y", 100)))
		testRaised(t, "growing a record past the byte budget", testTry(t, s, `UPDATE work SET record = ? WHERE authority = 'install:b'`,
			strings.Repeat("y", 1000)), testFull)
		testOK(t, "growing a record within the byte budget", testTry(t, s, `UPDATE work SET record = ? WHERE authority = 'install:b'`,
			strings.Repeat("y", 900)))
		testOK(t, "writing the first record again at the same size with the budget spent", testTry(t, s, testRewrite, "room",
			"install:a", 1, strings.Repeat("z", len(big))))
		testOK(t, "shrinking a record with the budget spent", testTry(t, s, `UPDATE work SET record = 'r' WHERE authority = 'install:a'`))
	})
	t.Run("work_sends_budget_insert and work_sends_budget_update bound the bytes", func(t *testing.T) {
		s := testStore(t)
		testRoom(t, s, "room")
		testOK(t, "a record that leaves 964 bytes free", testTry(t, s, testWorkRow, "room", "install:a", 1, big))
		testRaised(t, "a sent record past the byte budget", testTry(t, s, testSendRow, "room", "install:a", 1, "peer", strings.Repeat("y",
			2000), "pending"), testFull)
		testOK(t, "a sent record within the byte budget", testTry(t, s, testSendRow, "room", "install:a", 1, "peer", strings.Repeat("y",
			100), "pending"))
		testRaised(t, "growing a sent record past the byte budget", testTry(t, s, `UPDATE work_sends SET record = ? WHERE installation = `+
			`'peer'`, strings.Repeat("y", 1000)), testFull)
		testOK(t, "growing a sent record within the byte budget", testTry(t, s, `UPDATE work_sends SET record = ? WHERE installation = `+
			`'peer'`, strings.Repeat("y", 900)))
	})
	t.Run("the row budget counts every work table together", func(t *testing.T) {
		s := testStore(t)
		testRoom(t, s, "room")
		testOK(t, "filling the work table to one row under the row budget", testTry(t, s, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL `+
			`SELECT i + 1 FROM n WHERE i < 511) INSERT INTO work (room_id, authority, epoch, revision, digest, record, captured_at) SELECT `+
			`'room', 'install:' || i, 1, 1, 'd', 'r', 0 FROM n`))
		testOK(t, "the last row within the row budget", testTry(t, s, testSendRow, "room", "install:1", 1, "peer", "r", "pending"))
		testRaised(t, "a work row past the row budget", testTry(t, s, testWorkRow, "room", "install:x", 1, "r"), testFull)
		testRaised(t, "a sent row past the row budget", testTry(t, s, testSendRow, "room", "install:1", 1, "other", "r", "pending"),
			testFull)
		testOK(t, "writing a record again under its key at the row budget", testTry(t, s, testRewrite, "room", "install:1", 1, "s"))
		testSame(t, "the rows in the work tables", testValue[int](t, s, `SELECT (SELECT COUNT(*) FROM work) + (SELECT COUNT(*) FROM `+
			`work_sends)`), 512)
	})
	t.Run("work_immutable keeps the row identity and the records from an earlier host", func(t *testing.T) {
		s := testStore(t)
		testRoom(t, s, "room")
		testOK(t, "keeping a current record", testTry(t, s, testWorkRow, "room", "install:a", 1, "r"))
		testOK(t, "changing a current record", testTry(t, s, `UPDATE work SET record = 's', revision = 2, digest = 'e' WHERE authority = `+
			`'install:a'`))
		for _, change := range []struct{ what, set string }{
			{"another epoch", "epoch = 2"}, {"another host", "authority = 'install:b'"}, {"another room", "room_id = 'other'"},
		} {
			testRaised(t, "moving a current record to "+change.what, testTry(t, s, `UPDATE work SET `+change.set+` WHERE authority = `+
				`'install:a'`), testEarlier)
		}
		testOK(t, "marking a current record historical", testTry(t, s, `UPDATE work SET disposition = 'historical' WHERE authority = `+
			`'install:a'`))
		for _, change := range []struct{ what, set string }{
			{"the record", "record = 't'"}, {"the revision", "revision = 3"}, {"the digest", "digest = 'f'"},
			{"the disposition", "disposition = 'current'"},
		} {
			testRaised(t, "changing "+change.what+" in a historical record", testTry(t, s, `UPDATE work SET `+change.set+` WHERE authority = `+
				`'install:a'`), testEarlier)
		}
		testOK(t, "stamping a historical record with another capture time", testTry(t, s, `UPDATE work SET captured_at = 5 WHERE `+
			`authority = 'install:a'`))
	})
	t.Run("work_delete and work_replace keep the records from an earlier host while the room lives", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		for _, authority := range []string{"install:a", "install:b", "install:c"} {
			testOK(t, "keeping the record from "+authority, testTry(t, s, testWorkRow, "room", authority, 1, "r"))
		}
		testOK(t, "marking a record historical", testTry(t, s, `UPDATE work SET disposition = 'historical' WHERE authority = 'install:b'`))
		testRaised(t, "deleting a historical record in a live room", testTry(t, s, `DELETE FROM work WHERE authority = 'install:b'`),
			testEarlier)
		testRaised(t, "inserting over the key for a historical record", testTry(t, s, testWorkRow, "room", "install:b", 1, "n"),
			testEarlier)
		testRaised(t, "replacing a historical record", testTry(t, s, `INSERT OR REPLACE INTO work (room_id, authority, epoch, revision, `+
			`digest, record, captured_at) VALUES ('room', 'install:b', 1, 1, 'd', 'n', 0)`), testEarlier)
		testOK(t, "writing a current record again under its key", testTry(t, s, testRewrite, "room", "install:c", 1, "n"))
		testOK(t, "deleting a current record in a live room", testTry(t, s, `DELETE FROM work WHERE authority = 'install:a'`))
		_, err := s.Disband(ctx, made.Binding())
		testOK(t, "disbanding the room", err)
		testOK(t, "deleting a historical record once the room is disbanded", testTry(t, s, `DELETE FROM work WHERE authority = `+
			`'install:b'`))
	})
	t.Run("the work_sends triggers keep the sent records and their outcome from an earlier host", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		for _, installation := range []string{"peer-a", "peer-b", "peer-c"} {
			testOK(t, "keeping the record sent to "+installation, testTry(t, s, testSendRow, "room", "install:a", 1, installation, "r",
				"pending"))
		}
		testOK(t, "changing a current sent record", testTry(t, s, `UPDATE work_sends SET record = 's', revision = 2, digest = 'e', `+
			`status = 'acked', route = 'route-2' WHERE installation = 'peer-a'`))
		for _, change := range []struct{ what, set string }{
			{"another epoch", "epoch = 2"}, {"another host", "authority = 'install:b'"}, {"another room", "room_id = 'other'"},
		} {
			testRaised(t, "moving a current sent record to "+change.what, testTry(t, s, `UPDATE work_sends SET `+change.set+` WHERE `+
				`installation = 'peer-a'`), testEarlier)
		}
		testOK(t, "marking a sent record superseded", testTry(t, s, `UPDATE work_sends SET disposition = 'superseded' WHERE `+
			`installation = 'peer-b'`))
		for _, change := range []struct{ what, set string }{
			{"the record", "record = 't'"}, {"the revision", "revision = 3"}, {"the digest", "digest = 'f'"},
			{"the disposition", "disposition = 'current'"},
		} {
			testRaised(t, "changing "+change.what+" in a superseded sent record", testTry(t, s, `UPDATE work_sends SET `+change.set+
				` WHERE installation = 'peer-b'`), testEarlier)
		}
		for _, change := range []struct{ what, set string }{
			{"the status", "status = 'acked'"}, {"the route", "route = 'route-2'"}, {"the installation", "installation = 'peer-z'"},
		} {
			testRaised(t, "changing "+change.what+" in a superseded sent record", testTry(t, s, `UPDATE work_sends SET `+change.set+
				` WHERE installation = 'peer-b'`), testOutcome)
		}
		testRaised(t, "deleting a superseded sent record in a live room", testTry(t, s, `DELETE FROM work_sends WHERE installation = `+
			`'peer-b'`), testEarlier)
		testRaised(t, "inserting over the key for a superseded sent record", testTry(t, s, testSendRow, "room", "install:a", 1,
			"peer-b", "n", "pending"), testEarlier)
		testOK(t, "deleting a current sent record in a live room", testTry(t, s, `DELETE FROM work_sends WHERE installation = 'peer-c'`))
		_, err := s.Disband(ctx, made.Binding())
		testOK(t, "disbanding the room", err)
		testOK(t, "deleting a superseded sent record once the room is disbanded", testTry(t, s, `DELETE FROM work_sends WHERE `+
			`installation = 'peer-b'`))
	})
	t.Run("work_authority marks the records from the host before once the room moves", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		testOK(t, "keeping the record for this host", testTry(t, s, testWorkRow, "room", made.Authority, 1, "r"))
		testOK(t, "keeping the record for the next host", testTry(t, s, testWorkRow, "room", "install:next", 2, "r"))
		testOK(t, "keeping an acked sent record", testTry(t, s, testSendRow, "room", made.Authority, 1, "peer-a", "r", "acked"))
		testOK(t, "keeping a pending sent record", testTry(t, s, testSendRow, "room", made.Authority, 1, "peer-p", "r", "pending"))
		_, err := s.Demote(ctx, "room", "install:next", 2)
		testOK(t, "giving the room up to the next host", err)
		disposition := func(query string, args ...any) string {
			return testValue[string](t, s, query, args...)
		}
		testSame(t, "the record for the host before", disposition(`SELECT disposition FROM work WHERE authority = ?`, made.Authority),
			"historical")
		testSame(t, "the record for the next host", disposition(`SELECT disposition FROM work WHERE authority = 'install:next'`),
			"current")
		testSame(t, "the acked sent record", disposition(`SELECT disposition FROM work_sends WHERE installation = 'peer-a'`),
			"historical")
		testSame(t, "the pending sent record", disposition(`SELECT disposition FROM work_sends WHERE installation = 'peer-p'`),
			"superseded")
	})
	t.Run("work_invalid_insert, work_invalid_update and work_invalid_delete refuse every write", func(t *testing.T) {
		s := testStore(t)
		insert := `INSERT INTO work_invalid (source, room_id, revision, digest, record) VALUES ('work', 'room', 1, 'd', 'r')`
		testRaised(t, "writing invalid evidence", testTry(t, s, insert), testEvidence)
		// Upstream fills this table only from an older layout before the triggers exist. The test writes one row with the insert
		// trigger dropped and made again from the schema text, all in one write
		start := strings.Index(schema, "CREATE TRIGGER IF NOT EXISTS work_invalid_insert")
		if start < 0 {
			t.Fatal("the schema does not declare the insert trigger for invalid evidence")
		}
		trigger := schema[start:]
		trigger = trigger[:strings.Index(trigger, "END;")+len("END;")]
		testExec(t, s, `DROP TRIGGER work_invalid_insert;
`+insert+`;
`+trigger)
		testRaised(t, "changing invalid evidence", testTry(t, s, `UPDATE work_invalid SET record = 's'`), testEvidence)
		testRaised(t, "deleting invalid evidence", testTry(t, s, `DELETE FROM work_invalid`), testEvidence)
		testRaised(t, "writing invalid evidence again", testTry(t, s, insert), testEvidence)
		testOK(t, "an update on invalid evidence that changes nothing", testTry(t, s, `UPDATE work_invalid SET record = 's' WHERE id = -1`))
		testOK(t, "a delete on invalid evidence that removes nothing", testTry(t, s, `DELETE FROM work_invalid WHERE id = -1`))
		testSame(t, "the invalid evidence kept", testValue[string](t, s, `SELECT record FROM work_invalid`), "r")
	})
}
