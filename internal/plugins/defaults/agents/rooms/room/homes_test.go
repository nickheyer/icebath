package room

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
)

// Expected error messages from work table schema triggers.
const (
	testFull     = "The room work records are full."
	testEarlier  = "A room work record from an earlier host never changes."
	testOutcome  = "The delivery outcome for a room work record from an earlier host never changes."
	testEvidence = "Invalid room work evidence never changes."
)

// SQL statements used by trigger verification tests.
const (
	testWorkRow = `INSERT INTO work (room_id, authority, epoch, revision, digest, record, captured_at) VALUES (?, ?, ?, 1, 'd', ?, 0)`
	testSendRow = `INSERT INTO work_sends (room_id, authority, epoch, installation, route, revision, digest, record, status) VALUES ` +
		`(?, ?, ?, ?, 'route-1', 1, 'd', ?, ?)`
	testRewrite = `INSERT INTO work (room_id, authority, epoch, revision, digest, record, captured_at) VALUES (?, ?, ?, 1, 'd', ?, 0) ON ` +
		`CONFLICT (room_id, authority, epoch) DO UPDATE SET record = excluded.record`
)

// testList asserts slice equality (treating nil and empty as equal when converted or comparing slices.Equal).
func testList(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s: expected %q, got %q", what, want, got)
	}
}

// testHomes returns recorded homes for member in room.
func testHomes(t *testing.T, s *Store, room, member string) []string {
	t.Helper()
	homes, err := s.Homes(t.Context(), room, member)
	testOK(t, "reading homes for "+member+" in "+room, err)
	return homes
}

// testAttempt returns the recorded attempt home, or "" if none exists.
func testAttempt(t *testing.T, s *Store, room, member, task string, generation int64) string {
	t.Helper()
	home, ok, err := s.AttemptHome(t.Context(), room, member, task, generation)
	testOK(t, fmt.Sprintf("reading attempt home for %s generation %d", task, generation), err)
	if !ok && home != "" {
		t.Errorf("attempt home for %s generation %d: expected empty string when missing, got %q", task, generation, home)
	}
	return home
}

// testTry executes a single SQL write for trigger rejection testing.
func testTry(t *testing.T, s *Store, query string, args ...any) error {
	t.Helper()
	return s.write(t.Context(), func(x *tx) error {
		_, err := x.ExecContext(t.Context(), query, args...)
		return err
	})
}

// testRaised asserts that err contains schema trigger error message want.
func testRaised(t *testing.T, what string, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s: expected trigger error containing %q, got %v", what, want, err)
	}
}

// testGuarded creates an owned room with local members ann and bob plus remote member rex.
func testGuarded(t *testing.T, s *Store, id string) Room {
	t.Helper()
	members := []Member{{ID: "ann", Profile: "default", Handle: "ann"}, {ID: "bob", Profile: "work", Handle: "bob"},
		{ID: "rex", Handle: "rex", Peer: &Peer{Installation: "install:peer", Profile: "work", URL: "https://peer.example/p/work"}}}
	made, fresh, err := s.Create(t.Context(), Spec{ID: id, Name: "Room " + id, Members: members, Owner: &OwnerClaim{Epoch: 1,
		Actor: "alice"}})
	testOK(t, "creating guarded room "+id, err)
	testTrue(t, "guarded room "+id+" should be newly created", fresh)
	return made
}

// TestMemberHomes verifies home registration ordering, attempt home cleanup, and disband grant checks.
// Subtests preserve upstream Python contract test names.
func TestMemberHomes(t *testing.T) {
	t.Run("test_member_homes_append_in_first_recorded_order_once_each", func(t *testing.T) {
		s, other := testStore(t), testStore(t)
		ctx := t.Context()
		testList(t, "initial homes before recording", testHomes(t, s, "room", "ann"), nil)
		for _, home := range []string{"/homes/b", "/homes/a", "/homes/b"} {
			testOK(t, "recording home "+home, s.RecordHome(ctx, "room", "ann", home))
		}
		testList(t, "homes for ann in first-seen order", testHomes(t, s, "room", "ann"), []string{"/homes/b",
			"/homes/a"})
		testSame(t, "ordinal for second home", testValue[int64](t, s, `SELECT ordinal FROM homes WHERE room_id = 'room' AND `+
			`member_id = 'ann' AND home = '/homes/a'`), 2)
		testList(t, "homes for bob", testHomes(t, s, "room", "bob"), nil)
		testList(t, "homes for ann in separate store", testHomes(t, other, "room", "ann"), nil)
		testOK(t, "recording first home for bob", s.RecordHome(ctx, "room", "bob", "/homes/c"))
		testSame(t, "ordinal for first home of bob", testValue[int64](t, s, `SELECT ordinal FROM homes WHERE `+
			`room_id = 'room' AND member_id = 'bob'`), 1)
	})
	t.Run("home validation requires valid room ID, member ID, and home payload", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		for _, record := range []struct{ what, room, member, home string }{
			{"room ID with space", "bad id", "ann", "/homes/a"},
			{"member ID with space", "room", "bad id", "/homes/a"},
			{"empty home", "room", "ann", ""},
			{"home exceeding byte limit", "room", "ann", strings.Repeat("h", maxHome+1)},
			{"non-UTF-8 home", "room", "ann", "/homes/\xff"},
		} {
			testRefused(t, "recording member home with "+record.what, s.RecordHome(ctx, record.room, record.member, record.home),
				ErrInvalid)
			testRefused(t, "recording attempt home with "+record.what, s.RecordAttemptHome(ctx, record.room, record.member, "task", 1,
				record.home), ErrInvalid)
		}
		testRefused(t, "recording attempt home with invalid task ID", s.RecordAttemptHome(ctx, "room", "ann", "bad task", 1,
			"/homes/a"), ErrInvalid)
		testRefused(t, "recording attempt home at generation 0", s.RecordAttemptHome(ctx, "room", "ann", "task", 0, "/homes/a"), ErrInvalid)
		testOK(t, "recording home at byte limit", s.RecordHome(ctx, "room", "ann", strings.Repeat("h", maxHome)))
		testOK(t, "recording attempt home at byte limit", s.RecordAttemptHome(ctx, "room", "ann", "task", 1, strings.Repeat("h",
			maxHome)))
	})
	t.Run("test_disband_forgets_only_that_rooms_member_homes", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		pairs := [][2]string{{"room", "ann"}, {"room", "bob"}, {"room-2", "ann"}, {"roo", "ann"}}
		for _, pair := range pairs {
			home := "/homes/" + pair[0] + "/" + pair[1]
			testOK(t, "recording home "+home, s.RecordHome(ctx, pair[0], pair[1], home))
			testOK(t, "recording attempt home "+home+"/t", s.RecordAttemptHome(ctx, pair[0], pair[1], "t", 1, home+"/t"))
		}
		_, err := s.Disband(ctx, made.Binding())
		testOK(t, "disbanding room", err)
		testList(t, "homes for ann in disbanded room", testHomes(t, s, "room", "ann"), nil)
		testList(t, "homes for bob in disbanded room", testHomes(t, s, "room", "bob"), nil)
		testList(t, "homes for ann in room-2", testHomes(t, s, "room-2", "ann"), []string{"/homes/room-2/ann"})
		testList(t, "homes for ann in roo", testHomes(t, s, "roo", "ann"), []string{"/homes/roo/ann"})
		// Attempt homes are deleted with member homes only for the disbanded room.
		testSame(t, "attempt home for ann in disbanded room", testAttempt(t, s, "room", "ann", "t", 1), "")
		testSame(t, "attempt home for ann in room-2", testAttempt(t, s, "room-2", "ann", "t", 1), "/homes/room-2/ann/t")
		testSame(t, "attempt home for ann in roo", testAttempt(t, s, "roo", "ann", "t", 1), "/homes/roo/ann/t")
	})
	t.Run("test_attempt_homes_keep_the_first_home_and_name_the_stopping_attempts", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		lease, err := s.Acquire(ctx, made.Binding(), "proc", testHold)
		testOK(t, "acquiring room lease", err)
		first := testAdmit(t, s, 1, "ann", said)
		attempt, err := s.Start(ctx, first.Identity, lease, 0)
		testOK(t, "starting first task", err)
		testSame(t, "first attempt generation", attempt.Generation, 1)
		testOK(t, "recording first attempt home", s.RecordAttemptHome(ctx, "room", "ann", first.Task, 1, "/homes/old"))
		testOK(t, "recording second home for same attempt", s.RecordAttemptHome(ctx, "room", "ann", first.Task, 1, "/homes/new"))
		testSame(t, "preserved attempt home", testAttempt(t, s, "room", "ann", first.Task, 1), "/homes/old")
		testSame(t, "unrecorded attempt generation", testAttempt(t, s, "room", "ann", first.Task, 2), "")
		stopping, err := s.StoppingHomes(ctx, "room", "ann")
		testOK(t, "listing stopping homes while running", err)
		testList(t, "stopping homes while running", stopping, nil)
		halted, err := s.BeginStop(ctx, first.Identity, "stop-1", 0)
		testOK(t, "beginning task stop", err)
		stopping, err = s.StoppingHomes(ctx, "room", "ann")
		testOK(t, "listing stopping homes for ann", err)
		testList(t, "stopping homes for ann while stopping", stopping, []string{"/homes/old"})
		stopping, err = s.StoppingHomes(ctx, "room", "bob")
		testOK(t, "listing stopping homes for bob", err)
		testList(t, "stopping homes for bob", stopping, nil)
		_, err = s.CompleteStop(ctx, first.Identity, "stop-1", halted.Cancels)
		testOK(t, "completing task stop", err)
		stopping, err = s.StoppingHomes(ctx, "room", "ann")
		testOK(t, "listing stopping homes after completion", err)
		testList(t, "stopping homes after cancellation", stopping, nil)
		testSame(t, "attempt home after cancellation", testAttempt(t, s, "room", "ann", first.Task, 1), "/homes/old")
		// Deferred attempts are included alongside stopping attempts, deduplicated.
		second := testAdmit(t, s, 2, "ann", said)
		deferred, err := s.Start(ctx, second.Identity, lease, 0)
		testOK(t, "starting second task", err)
		testOK(t, "recording second attempt home", s.RecordAttemptHome(ctx, "room", "ann", second.Task, 1, "/homes/two"))
		_, err = s.DeferRunning(ctx, deferred, "Member unavailable.")
		testOK(t, "deferring second task", err)
		third := testAdmit(t, s, 3, "ann", said)
		_, err = s.Start(ctx, third.Identity, lease, 0)
		testOK(t, "starting third task", err)
		testOK(t, "recording third attempt home", s.RecordAttemptHome(ctx, "room", "ann", third.Task, 1, "/homes/two"))
		_, err = s.BeginStop(ctx, third.Identity, "stop-3", 0)
		testOK(t, "beginning third task stop", err)
		stopping, err = s.StoppingHomes(ctx, "room", "ann")
		testOK(t, "listing stopping homes with deferred and stopping tasks", err)
		testList(t, "deduplicated stopping homes", stopping, []string{"/homes/two"})
		testSame(t, "cancelled attempt home pruned after subsequent write", testAttempt(t, s, "room", "ann", first.Task, 1), "")
	})
	t.Run("test_recording_an_attempt_home_drops_the_members_attempts_that_are_over", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		lease, err := s.Acquire(ctx, made.Binding(), "proc", testHold)
		testOK(t, "acquiring room lease", err)
		over := testAdmit(t, s, 1, "ann", said)
		attempt, err := s.Start(ctx, over.Identity, lease, 0)
		testOK(t, "starting completed task", err)
		_, err = s.Settle(ctx, attempt, "settle-1", Settled, Result{Text: "Done."})
		testOK(t, "settling completed task", err)
		live := testAdmit(t, s, 2, "ann", said)
		_, err = s.Start(ctx, live.Identity, lease, 0)
		testOK(t, "starting active task", err)
		tries := []struct {
			task       string
			generation int64
			kept       bool
		}{{over.Task, 1, false}, {live.Task, 1, true}, {live.Task, 2, false}, {"gone", 1, false}}
		for _, try := range tries {
			home := fmt.Sprintf("/homes/%s/%d", try.task, try.generation)
			testOK(t, "recording attempt home "+home, s.RecordAttemptHome(ctx, "room", "ann", try.task, try.generation, home))
		}
		testOK(t, "recording attempt home for bob", s.RecordAttemptHome(ctx, "room", "bob", "gone", 1, "/homes/bob"))
		testOK(t, "recording next attempt home for ann", s.RecordAttemptHome(ctx, "room", "ann", "task-3", 1, "/homes/next"))
		for _, try := range tries {
			want := ""
			if try.kept {
				want = fmt.Sprintf("/homes/%s/%d", try.task, try.generation)
			}
			testSame(t, fmt.Sprintf("attempt home for %s generation %d", try.task, try.generation), testAttempt(t, s, "room", "ann",
				try.task, try.generation), want)
		}
		testSame(t, "newly recorded attempt home", testAttempt(t, s, "room", "ann", "task-3", 1), "/homes/next")
		testSame(t, "bob attempt home preserved", testAttempt(t, s, "room", "bob", "gone", 1), "/homes/bob")
		testList(t, "member homes for ann", testHomes(t, s, "room", "ann"), nil)
		// Lease reclamation marks running attempts indeterminate; indeterminate attempts stay retained.
		_, _, lost := testTakeOver(t, s, made, "proc-2")
		testDeep(t, "tasks marked indeterminate by lease takeover", lost, []Identity{live.Identity})
		testOK(t, "recording attempt home after lease takeover", s.RecordAttemptHome(ctx, "room", "ann", "task-4", 1, "/homes/four"))
		testSame(t, "indeterminate attempt home preserved", testAttempt(t, s, "room", "ann", live.Task, 1),
			fmt.Sprintf("/homes/%s/1", live.Task))
		testSame(t, "orphaned attempt home dropped after takeover", testAttempt(t, s, "room", "ann", "task-3", 1), "")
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
		testOK(t, "recording member home", s.RecordHome(ctx, "room", "ann", "/homes/a"))
		_, err := s.Disband(ctx, made.Binding())
		testRefused(t, "disbanding with live held grant", err, ErrHeldGrants)
		testWords(t, "held grants refusal message", err, "This room still has member grants pending revocation. Try disbanding again shortly.")
		found, err := s.Room(ctx, "room", false)
		testOK(t, "loading room after refused disband", err)
		testSame(t, "latest sequence after refused disband", found.Latest, 1)
		testList(t, "homes preserved after refused disband", testHomes(t, s, "room", "ann"), []string{"/homes/a"})
		testSame(t, "held grants preserved after refused disband", testValue[int](t, s, `SELECT COUNT(*) FROM owed WHERE room_id = 'room' `+
			`AND held = 1`), 2)
		testExec(t, s, `UPDATE owed SET expires_at = ? WHERE grant_token = 'g-late'`, testPast())
		left, err := s.Disband(ctx, made.Binding())
		testOK(t, "disbanding after held grants expire", err)
		testTrue(t, "disband should not be a replay", !left.Replayed)
		testTrue(t, "disband recorded event", left.Event != nil)
		testSame(t, "held grants left for disbanded room", testValue[int](t, s, `SELECT COUNT(*) FROM owed WHERE room_id = `+
			`'room' AND held = 1`), 0)
		testSame(t, "unheld grant revokes kept for disbanded room", testValue[int](t, s, `SELECT COUNT(*) FROM owed WHERE `+
			`room_id = 'room' AND held = 0`), 1)
		testSame(t, "held grants untouched for other room", testValue[int](t, s, `SELECT COUNT(*) FROM owed WHERE room_id = 'room-2'`), 1)
		testList(t, "homes cleared after disband", testHomes(t, s, "room", "ann"), nil)
	})
}

// TestMemberAuthorized verifies epoch-fenced authorization across owner, room state, seat, home, and task status.
// Subtests preserve upstream Python contract test names.
func TestMemberAuthorized(t *testing.T) {
	testSame(t, "submit guard operation", GuardSubmit, "submit")
	testSame(t, "execute guard operation", GuardExecute, "execute")
	t.Run("test_member_authorized_requires_owner_room_authority_seat_and_home", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testGuarded(t, s, "room")
		guard := Guard{Room: "room", Owner: "alice", Authority: made.Authority, Epoch: 1, Member: "ann", Profile: "default", Current: true}
		ok, err := s.Authorized(ctx, guard, 1, GuardSubmit)
		testOK(t, "authorizing seated member", err)
		testTrue(t, "seated member is authorized", ok)
		// Verify individual failure conditions: owner, room existence, authority, epoch, seat, profile, remote seat, and home.
		for _, change := range []struct {
			what string
			edit func(*Guard)
		}{
			{"different owner", func(g *Guard) { g.Owner = "bob" }},
			{"missing room", func(g *Guard) { g.Room = "missing" }},
			{"different host", func(g *Guard) { g.Authority = "install:other" }},
			{"different epoch", func(g *Guard) { g.Epoch = 2 }},
			{"non-member", func(g *Guard) { g.Member = "cat" }},
			{"different profile", func(g *Guard) { g.Profile = "work" }},
			{"remote member", func(g *Guard) { g.Member, g.Profile = "rex", "" }},
			{"stale member home", func(g *Guard) { g.Current = false }},
		} {
			changed := guard
			change.edit(&changed)
			ok, err := s.Authorized(ctx, changed, 1, GuardSubmit)
			testOK(t, "authorizing with "+change.what, err)
			testTrue(t, "guard fails with "+change.what, !ok)
		}
	})
	t.Run("test_member_authorized_fences_the_epoch_first", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testGuarded(t, s, "room")
		guard := Guard{Room: "room", Owner: "alice", Authority: made.Authority, Epoch: 1, Member: "ann", Profile: "default", Current: true}
		_, err := s.Authorized(ctx, guard, 2, GuardSubmit)
		testRefused(t, "authorizing at stale epoch", err, ErrAuthority)
		stranger := guard
		stranger.Owner = "bob"
		_, err = s.Authorized(ctx, stranger, 2, GuardSubmit)
		testRefused(t, "authorizing wrong owner at stale epoch", err, ErrAuthority)
		_, err = s.Authorized(ctx, guard, 0, GuardSubmit)
		testRefused(t, "authorizing at epoch 0", err, ErrInvalid)
		ok, err := s.Authorized(ctx, guard, 1, GuardSubmit)
		testOK(t, "authorizing at current epoch", err)
		testTrue(t, "member authorized at current epoch", ok)
		_, err = s.Demote(ctx, "room", "install:elsewhere", 2)
		testOK(t, "demoting room", err)
		_, err = s.Authorized(ctx, guard, 2, GuardSubmit)
		testRefused(t, "authorizing after demotion", err, ErrAuthority)
	})
	t.Run("test_member_authorized_needs_the_owner_key_and_a_live_room", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		plain := testRoom(t, s, "plain")
		for _, owner := range []string{"alice", ""} {
			guard := Guard{Room: "plain", Owner: owner, Authority: plain.Authority, Epoch: 1, Member: "ann", Profile: "default",
				Current: true}
			ok, err := s.Authorized(ctx, guard, 1, GuardSubmit)
			testOK(t, "authorizing unowned room", err)
			testTrue(t, "unowned room fails authorization with owner "+owner, !ok)
		}
		owned := testGuarded(t, s, "owned")
		_, err := s.Disband(ctx, owned.Binding())
		testOK(t, "disbanding owned room", err)
		guard := Guard{Room: "owned", Owner: "alice", Authority: owned.Authority, Epoch: 1, Member: "ann", Profile: "default", Current: true}
		ok, err := s.Authorized(ctx, guard, 1, GuardSubmit)
		testOK(t, "authorizing disbanded room", err)
		testTrue(t, "disbanded room fails authorization", !ok)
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
			testOK(t, "authorizing missing task for "+operation, err)
			testTrue(t, "missing task fails authorization for "+operation, !ok)
		}
	})
	t.Run("guarded task must match active attempt and member", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testGuarded(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		lease, err := s.Acquire(ctx, made.Binding(), "proc", testHold)
		testOK(t, "acquiring room lease", err)
		task := testAdmit(t, s, 1, "ann", said)
		attempt, err := s.Start(ctx, task.Identity, lease, 0)
		testOK(t, "starting task", err)
		guard := Guard{Room: "room", Owner: "alice", Authority: made.Authority, Epoch: 1, Member: "ann", Profile: "default", Current: true,
			Task: &task.Identity, Generation: attempt.Generation}
		check := func(what string, guard Guard, operation string, want bool) {
			t.Helper()
			ok, err := s.Authorized(ctx, guard, 1, operation)
			testOK(t, "checking "+what, err)
			testSame(t, what, ok, want)
		}
		for _, operation := range []string{GuardSubmit, GuardExecute, "control"} {
			check("running attempt for "+operation, guard, operation, true)
		}
		later := guard
		later.Generation = 2
		check("mismatched generation", later, GuardSubmit, false)
		turn := task.Identity
		turn.Turn = "turn-999"
		other := guard
		other.Task = &turn
		check("mismatched turn", other, GuardSubmit, false)
		bob := guard
		bob.Member, bob.Profile = "bob", "work"
		check("mismatched member", bob, GuardSubmit, false)
		halted, err := s.BeginStop(ctx, task.Identity, "stop-1", 0)
		testOK(t, "beginning task stop", err)
		check("stopping attempt for submit", guard, GuardSubmit, false)
		check("stopping attempt for execute", guard, GuardExecute, false)
		check("stopping attempt for control", guard, "control", true)
		_, err = s.CompleteStop(ctx, task.Identity, "stop-1", halted.Cancels)
		testOK(t, "completing task stop", err)
		check("cancelled attempt", guard, "control", false)
		second := testAdmit(t, s, 2, "ann", said)
		deferred, err := s.Start(ctx, second.Identity, lease, 0)
		testOK(t, "starting second task", err)
		_, err = s.DeferRunning(ctx, deferred, "Member unavailable.")
		testOK(t, "deferring second task", err)
		put := guard
		put.Task, put.Generation = &second.Identity, deferred.Generation
		check("deferred attempt", put, "control", false)
	})
	t.Run("test_member_authorized_reads_the_profile_placement_only", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		authority, err := s.Authority(ctx)
		testOK(t, "initializing store", err)
		testShared(t, s, "shared")
		// Remotely hosted replica has no owner here and does not authorize local members.
		testRefused(t, "claiming replica", s.ClaimOwner(ctx, 1, "shared", "alice", nil), ErrOwner)
		guard := Guard{Room: "shared", Owner: "alice", Authority: authority, Epoch: 1, Member: "ann", Profile: "default", Current: true}
		ok, err := s.Authorized(ctx, guard, 1, GuardSubmit)
		testOK(t, "authorizing member in replica", err)
		testTrue(t, "member in replica is not authorized", !ok)
	})
	t.Run("MemberGuard mirrors Authorized results across all checks", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testGuarded(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		lease, err := s.Acquire(ctx, made.Binding(), "proc", testHold)
		testOK(t, "acquiring room lease", err)
		task := testAdmit(t, s, 1, "ann", said)
		attempt, err := s.Start(ctx, task.Identity, lease, 0)
		testOK(t, "starting task", err)
		missing := testIdentity("room", 9)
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
				testOK(t, "authorizing "+what, checked)
				testTrue(t, what+" passes Authorized", ok)
				testOK(t, "holding guard for "+what, held)
				testTrue(t, "guard for "+what+" returns release", release != nil)
			case fails:
				testOK(t, "authorizing "+what, checked)
				testTrue(t, what+" fails Authorized", !ok)
				testRefused(t, "holding guard for "+what, held, authority.MemberRefused())
			case fenced:
				testRefused(t, "authorizing "+what, checked, ErrAuthority)
				testRefused(t, "holding guard for "+what, held, authority.MemberRefused())
			case invalid:
				testRefused(t, "authorizing "+what, checked, ErrInvalid)
				testRefused(t, "holding guard for "+what, held, ErrInvalid)
				testTrue(t, "guard for "+what+" returns error rather than MemberRefused", !errors.Is(held, authority.MemberRefused()))
			}
			if want != passes {
				testTrue(t, "guard for "+what+" returns nil release", release == nil)
			}
			testTrue(t, "guard for "+what+" leaves write lock free", testWriter(t, s))
		}
		running := func(g *Guard) { g.Task, g.Generation = &task.Identity, attempt.Generation }
		checks := []struct {
			what      string
			edit      func(*Guard)
			epoch     int64
			operation string
			want      string
		}{
			{"seated member", func(*Guard) {}, 1, GuardSubmit, passes},
			{"different owner", func(g *Guard) { g.Owner = "bob" }, 1, GuardSubmit, fails},
			{"missing room", func(g *Guard) { g.Room = "missing" }, 1, GuardSubmit, fails},
			{"different host", func(g *Guard) { g.Authority = "install:other" }, 1, GuardSubmit, fails},
			{"different room epoch", func(g *Guard) { g.Epoch = 2 }, 1, GuardSubmit, fails},
			{"non-member", func(g *Guard) { g.Member = "cat" }, 1, GuardSubmit, fails},
			{"different profile", func(g *Guard) { g.Profile = "work" }, 1, GuardSubmit, fails},
			{"remote member", func(g *Guard) { g.Member, g.Profile = "rex", "" }, 1, GuardSubmit, fails},
			{"stale member home", func(g *Guard) { g.Current = false }, 1, GuardSubmit, fails},
			{"stale epoch", func(*Guard) {}, 2, GuardSubmit, fenced},
			{"different owner at stale epoch", func(g *Guard) { g.Owner = "bob" }, 2, GuardSubmit, fenced},
			{"epoch 0", func(*Guard) {}, 0, GuardSubmit, invalid},
			{"running attempt for submit", running, 1, GuardSubmit, passes},
			{"running attempt for execute", running, 1, GuardExecute, passes},
			{"running attempt for control", running, 1, "control", passes},
			{"missing task", func(g *Guard) { g.Task, g.Generation = &missing, 1 }, 1, "control", fails},
			{"mismatched generation", func(g *Guard) {
				running(g)
				g.Generation++
			}, 1, GuardSubmit, fails},
			{"mismatched member", func(g *Guard) {
				running(g)
				g.Member, g.Profile = "bob", "work"
			}, 1, GuardSubmit, fails},
		}
		for _, check := range checks {
			same(check.what, check.edit, check.epoch, check.operation, check.want)
		}
		_, err = s.BeginStop(ctx, task.Identity, "stop-1", 0)
		testOK(t, "beginning task stop", err)
		same("stopping attempt for submit", running, 1, GuardSubmit, fails)
		same("stopping attempt for execute", running, 1, GuardExecute, fails)
		same("stopping attempt for control", running, 1, "control", passes)
		_, err = s.Demote(ctx, "room", "install:elsewhere", 2)
		testOK(t, "demoting room", err)
		same("member after room demotion", func(*Guard) {}, 2, GuardSubmit, fenced)
	})
}

// TestWorkTableTriggers verifies work and work_sends SQLite trigger budgets, immutability, and archival rules.
func TestWorkTableTriggers(t *testing.T) {
	// Fixed row overhead is ~36 bytes beyond the payload size under these test inputs.
	big := strings.Repeat("x", 4<<20-1000)
	t.Run("work_budget_insert and work_budget_update enforce byte cap", func(t *testing.T) {
		s := testStore(t)
		testRoom(t, s, "room")
		testOK(t, "inserting record within byte cap", testTry(t, s, testWorkRow, "room", "install:a", 1, big))
		testRaised(t, "inserting second record exceeding byte cap", testTry(t, s, testWorkRow, "room", "install:b", 1, strings.Repeat("y",
			2000)), testFull)
		testOK(t, "inserting second record within remaining budget", testTry(t, s, testWorkRow, "room", "install:b", 1, strings.Repeat("y", 100)))
		testRaised(t, "updating record beyond byte cap", testTry(t, s, `UPDATE work SET record = ? WHERE authority = 'install:b'`,
			strings.Repeat("y", 1000)), testFull)
		testOK(t, "updating record within byte cap", testTry(t, s, `UPDATE work SET record = ? WHERE authority = 'install:b'`,
			strings.Repeat("y", 900)))
		testOK(t, "replacing record at equal length", testTry(t, s, testRewrite, "room",
			"install:a", 1, strings.Repeat("z", len(big))))
		testOK(t, "shrinking record under budget", testTry(t, s, `UPDATE work SET record = 'r' WHERE authority = 'install:a'`))
	})
	t.Run("work_sends_budget_insert and work_sends_budget_update enforce byte cap", func(t *testing.T) {
		s := testStore(t)
		testRoom(t, s, "room")
		testOK(t, "inserting work record", testTry(t, s, testWorkRow, "room", "install:a", 1, big))
		testRaised(t, "inserting sent record exceeding byte cap", testTry(t, s, testSendRow, "room", "install:a", 1, "peer", strings.Repeat("y",
			2000), "pending"), testFull)
		testOK(t, "inserting sent record within byte cap", testTry(t, s, testSendRow, "room", "install:a", 1, "peer", strings.Repeat("y",
			100), "pending"))
		testRaised(t, "updating sent record beyond byte cap", testTry(t, s, `UPDATE work_sends SET record = ? WHERE installation = `+
			`'peer'`, strings.Repeat("y", 1000)), testFull)
		testOK(t, "updating sent record within byte cap", testTry(t, s, `UPDATE work_sends SET record = ? WHERE installation = `+
			`'peer'`, strings.Repeat("y", 900)))
	})
	t.Run("row budget counts work and work_sends together", func(t *testing.T) {
		s := testStore(t)
		testRoom(t, s, "room")
		testOK(t, "filling work table near row cap", testTry(t, s, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL `+
			`SELECT i + 1 FROM n WHERE i < 511) INSERT INTO work (room_id, authority, epoch, revision, digest, record, captured_at) SELECT `+
			`'room', 'install:' || i, 1, 1, 'd', 'r', 0 FROM n`))
		testOK(t, "inserting final row in work_sends", testTry(t, s, testSendRow, "room", "install:1", 1, "peer", "r", "pending"))
		testRaised(t, "inserting work row past row cap", testTry(t, s, testWorkRow, "room", "install:x", 1, "r"), testFull)
		testRaised(t, "inserting work_sends row past row cap", testTry(t, s, testSendRow, "room", "install:1", 1, "other", "r", "pending"),
			testFull)
		testOK(t, "upserting existing work row at row cap", testTry(t, s, testRewrite, "room", "install:1", 1, "s"))
		testSame(t, "total rows across work and work_sends", testValue[int](t, s, `SELECT (SELECT COUNT(*) FROM work) + (SELECT COUNT(*) FROM `+
			`work_sends)`), 512)
	})
	t.Run("work_immutable preserves row identity and historical records", func(t *testing.T) {
		s := testStore(t)
		testRoom(t, s, "room")
		testOK(t, "inserting current work record", testTry(t, s, testWorkRow, "room", "install:a", 1, "r"))
		testOK(t, "updating current work record", testTry(t, s, `UPDATE work SET record = 's', revision = 2, digest = 'e' WHERE authority = `+
			`'install:a'`))
		for _, change := range []struct{ what, set string }{
			{"epoch", "epoch = 2"}, {"authority", "authority = 'install:b'"}, {"room_id", "room_id = 'other'"},
		} {
			testRaised(t, "mutating work "+change.what, testTry(t, s, `UPDATE work SET `+change.set+` WHERE authority = `+
				`'install:a'`), testEarlier)
		}
		testOK(t, "marking work record historical", testTry(t, s, `UPDATE work SET disposition = 'historical' WHERE authority = `+
			`'install:a'`))
		for _, change := range []struct{ what, set string }{
			{"record", "record = 't'"}, {"revision", "revision = 3"}, {"digest", "digest = 'f'"},
			{"disposition", "disposition = 'current'"},
		} {
			testRaised(t, "mutating historical work "+change.what, testTry(t, s, `UPDATE work SET `+change.set+` WHERE authority = `+
				`'install:a'`), testEarlier)
		}
		testOK(t, "updating captured_at on historical work record", testTry(t, s, `UPDATE work SET captured_at = 5 WHERE `+
			`authority = 'install:a'`))
	})
	t.Run("work_delete and work_replace preserve historical records until disband", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		for _, authority := range []string{"install:a", "install:b", "install:c"} {
			testOK(t, "inserting work record for "+authority, testTry(t, s, testWorkRow, "room", authority, 1, "r"))
		}
		testOK(t, "marking install:b record historical", testTry(t, s, `UPDATE work SET disposition = 'historical' WHERE authority = 'install:b'`))
		testRaised(t, "deleting historical record in live room", testTry(t, s, `DELETE FROM work WHERE authority = 'install:b'`),
			testEarlier)
		testRaised(t, "overwriting historical record key", testTry(t, s, testWorkRow, "room", "install:b", 1, "n"),
			testEarlier)
		testRaised(t, "replacing historical record", testTry(t, s, `INSERT OR REPLACE INTO work (room_id, authority, epoch, revision, `+
			`digest, record, captured_at) VALUES ('room', 'install:b', 1, 1, 'd', 'n', 0)`), testEarlier)
		testOK(t, "updating current record via upsert", testTry(t, s, testRewrite, "room", "install:c", 1, "n"))
		testOK(t, "deleting current record in live room", testTry(t, s, `DELETE FROM work WHERE authority = 'install:a'`))
		_, err := s.Disband(ctx, made.Binding())
		testOK(t, "disbanding room", err)
		testOK(t, "deleting historical record after disband", testTry(t, s, `DELETE FROM work WHERE authority = `+
			`'install:b'`))
	})
	t.Run("work_sends triggers protect superseded records and delivery outcomes", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		for _, installation := range []string{"peer-a", "peer-b", "peer-c"} {
			testOK(t, "inserting work_sends record for "+installation, testTry(t, s, testSendRow, "room", "install:a", 1, installation, "r",
				"pending"))
		}
		testOK(t, "updating current sent record", testTry(t, s, `UPDATE work_sends SET record = 's', revision = 2, digest = 'e', `+
			`status = 'acked', route = 'route-2' WHERE installation = 'peer-a'`))
		for _, change := range []struct{ what, set string }{
			{"epoch", "epoch = 2"}, {"authority", "authority = 'install:b'"}, {"room_id", "room_id = 'other'"},
		} {
			testRaised(t, "mutating sent "+change.what, testTry(t, s, `UPDATE work_sends SET `+change.set+` WHERE `+
				`installation = 'peer-a'`), testEarlier)
		}
		testOK(t, "marking sent record superseded", testTry(t, s, `UPDATE work_sends SET disposition = 'superseded' WHERE `+
			`installation = 'peer-b'`))
		for _, change := range []struct{ what, set string }{
			{"record", "record = 't'"}, {"revision", "revision = 3"}, {"digest", "digest = 'f'"},
			{"disposition", "disposition = 'current'"},
		} {
			testRaised(t, "mutating superseded sent "+change.what, testTry(t, s, `UPDATE work_sends SET `+change.set+
				` WHERE installation = 'peer-b'`), testEarlier)
		}
		for _, change := range []struct{ what, set string }{
			{"status", "status = 'acked'"}, {"route", "route = 'route-2'"}, {"installation", "installation = 'peer-z'"},
		} {
			testRaised(t, "mutating superseded outcome "+change.what, testTry(t, s, `UPDATE work_sends SET `+change.set+
				` WHERE installation = 'peer-b'`), testOutcome)
		}
		testRaised(t, "deleting superseded sent record in live room", testTry(t, s, `DELETE FROM work_sends WHERE installation = `+
			`'peer-b'`), testEarlier)
		testRaised(t, "overwriting superseded sent record", testTry(t, s, testSendRow, "room", "install:a", 1,
			"peer-b", "n", "pending"), testEarlier)
		testOK(t, "deleting current sent record in live room", testTry(t, s, `DELETE FROM work_sends WHERE installation = 'peer-c'`))
		_, err := s.Disband(ctx, made.Binding())
		testOK(t, "disbanding room", err)
		testOK(t, "deleting superseded sent record after disband", testTry(t, s, `DELETE FROM work_sends WHERE `+
			`installation = 'peer-b'`))
	})
	t.Run("work_authority archives prior authority work and work_sends rows on demotion", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		testOK(t, "inserting current work record", testTry(t, s, testWorkRow, "room", made.Authority, 1, "r"))
		testOK(t, "inserting next-epoch work record", testTry(t, s, testWorkRow, "room", "install:next", 2, "r"))
		testOK(t, "inserting acked sent record", testTry(t, s, testSendRow, "room", made.Authority, 1, "peer-a", "r", "acked"))
		testOK(t, "inserting pending sent record", testTry(t, s, testSendRow, "room", made.Authority, 1, "peer-p", "r", "pending"))
		_, err := s.Demote(ctx, "room", "install:next", 2)
		testOK(t, "demoting room", err)
		disposition := func(query string, args ...any) string {
			return testValue[string](t, s, query, args...)
		}
		testSame(t, "prior authority work disposition", disposition(`SELECT disposition FROM work WHERE authority = ?`, made.Authority),
			"historical")
		testSame(t, "next authority work disposition", disposition(`SELECT disposition FROM work WHERE authority = 'install:next'`),
			"current")
		testSame(t, "acked sent record disposition", disposition(`SELECT disposition FROM work_sends WHERE installation = 'peer-a'`),
			"historical")
		testSame(t, "pending sent record disposition", disposition(`SELECT disposition FROM work_sends WHERE installation = 'peer-p'`),
			"superseded")
	})
	t.Run("work_invalid triggers reject updates, deletes, and non-empty inserts", func(t *testing.T) {
		s := testStore(t)
		insert := `INSERT INTO work_invalid (source, room_id, revision, digest, record) VALUES ('work', 'room', 1, 'd', 'r')`
		testRaised(t, "inserting invalid evidence", testTry(t, s, insert), testEvidence)
		// Seed a row bypassing the insert trigger to verify update and delete triggers against schema DDL.
		start := strings.Index(schema, "CREATE TRIGGER IF NOT EXISTS work_invalid_insert")
		if start < 0 {
			t.Fatal("schema missing work_invalid_insert trigger")
		}
		trigger := schema[start:]
		trigger = trigger[:strings.Index(trigger, "END;")+len("END;")]
		testExec(t, s, `DROP TRIGGER work_invalid_insert;
`+insert+`;
`+trigger)
		testRaised(t, "updating invalid evidence", testTry(t, s, `UPDATE work_invalid SET record = 's'`), testEvidence)
		testRaised(t, "deleting invalid evidence", testTry(t, s, `DELETE FROM work_invalid`), testEvidence)
		testRaised(t, "re-inserting invalid evidence", testTry(t, s, insert), testEvidence)
		testOK(t, "no-op update on invalid evidence", testTry(t, s, `UPDATE work_invalid SET record = 's' WHERE id = -1`))
		testOK(t, "no-op delete on invalid evidence", testTry(t, s, `DELETE FROM work_invalid WHERE id = -1`))
		testSame(t, "invalid evidence preserved", testValue[string](t, s, `SELECT record FROM work_invalid`), "r")
	})
}
