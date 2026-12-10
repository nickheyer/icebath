package room

import (
	"fmt"
	"testing"
	"time"
)

// Sentinel refusal messages verified for member roster seat rules.
const (
	testJoinPeer   = "A remote member from another icebath instance can only be added when creating the room."
	testLeavePeer  = "Remote members cannot be removed from a room. Create a new room without that member instead."
	testKeptSeat   = "Existing member identities cannot be changed."
	testOldHandle  = "A former member's handle cannot be reused by a different member."
	testOldMember  = "A former member's identity cannot be reused by a different member."
	testLeadLeaves = "Change the room lead before removing that member."
)

// testNewcomer returns a local member with matching ID and handle, using a profile absent from default test rooms.
func testNewcomer(id string) Member {
	return Member{ID: id, Profile: "home", Handle: id}
}

// testRemote returns a remote member from another icebath instance.
func testRemote(id string) Member {
	return Member{ID: id, Handle: id, Peer: &Peer{Installation: "install:peer", Profile: "work", URL: "https://peer.example/p/work"}}
}

// testPeerRoom creates a room with local member ann and remote member rex.
func testPeerRoom(t *testing.T, s *Store, id string) Room {
	t.Helper()
	made, fresh, err := s.Create(t.Context(), Spec{ID: id, Name: "Room " + id, Members: []Member{testMembers()[0], testRemote("rex")}})
	testOK(t, "creating room "+id+" with a remote member", err)
	testTrue(t, "room "+id+" with a remote member should be newly created", fresh)
	return made
}

// testEdit replaces the room roster assuming the room is ready at its current revision and log position.
func testEdit(t *testing.T, s *Store, room, event string, members []Member) (Room, bool, error) {
	t.Helper()
	found, err := s.Room(t.Context(), room, false)
	testOK(t, "loading room "+room, err)
	return s.ReplaceMembers(t.Context(), found.Binding(), event, members, found.Revision, found.Latest, true)
}

// testReplace replaces the room roster and fails the test on error or replay.
func testReplace(t *testing.T, s *Store, room, event string, members []Member) Room {
	t.Helper()
	edited, replayed, err := testEdit(t, s, room, event, members)
	testOK(t, "replacing members under "+event, err)
	testTrue(t, "roster edit "+event+" should not be a replay", !replayed)
	return edited
}

// testRefusedEdit asserts that replacing the roster fails with sentinel want and exact message words, leaving the room unchanged.
func testRefusedEdit(t *testing.T, s *Store, room, event string, members []Member, want error, words string) {
	t.Helper()
	before, err := s.Room(t.Context(), room, false)
	testOK(t, "loading room "+room+" before edit "+event, err)
	_, _, err = testEdit(t, s, room, event, members)
	testRefused(t, "roster edit "+event, err, want)
	testWords(t, "refusal message for roster edit "+event, err, words)
	after, err := s.Room(t.Context(), room, false)
	testOK(t, "loading room "+room+" after edit "+event, err)
	testDeep(t, "room state after refused roster edit "+event, after, before)
}

// TestReplaceMembers verifies fenced roster replacement, idempotent replays, no-op edits, and seat rules.
// Subtests preserve upstream Python contract test names.
func TestReplaceMembers(t *testing.T) {
	t.Run("test_a_kept_seat_without_a_target_may_only_gain_its_own_local_target", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		roster := testMembers()
		testRefusedEdit(t, s, "room", "to-peer", []Member{roster[0], testRemote("bob")}, ErrMemberPeer, testJoinPeer)
		other := roster[1]
		other.Profile = "p9"
		testRefusedEdit(t, s, "room", "other-local", []Member{roster[0], other}, ErrMemberIdentity, testKeptSeat)
		// Keeping the exact same local roster is a no-op and writes no event.
		kept, replayed, err := testEdit(t, s, "room", "adopt", testMembers())
		testOK(t, "keeping all seats with local profiles", err)
		testTrue(t, "keeping all seats should not be a replay", !replayed)
		testDeep(t, "room after keeping all seats", kept, made)
		_, ok, err := s.Event(ctx, "room", "adopt", false)
		testOK(t, "checking no-op event ID", err)
		testTrue(t, "keeping all seats writes no event", !ok)
	})
	t.Run("test_membership_edit_keeps_old_replies_and_allows_same_thread_after_restart", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		said := testSay(t, s, made, "m1", "@bob inspect the release")
		coordinates := func(member, n string) Coordinates {
			return Coordinates{Discussion: said.ID, Thread: "main", Member: member, Task: "task-" + n, Turn: "turn-" + n}
		}
		answered := testTell(t, s, made, "reply-1", Reply{Coordinates: coordinates("bob", "1"), Text: "Inspected."})
		before, err := s.Events(ctx, "room", 0, PageLimit, false)
		testOK(t, "reading log before roster edit", err)
		roster := []Member{testMembers()[0], testNewcomer("cat")}
		current, err := s.Room(ctx, "room", false)
		testOK(t, "loading room before roster edit", err)
		_, _, err = s.ReplaceMembers(ctx, current.Binding(), "roster", roster, current.Revision, current.Latest, false)
		testRefused(t, "editing roster while room is busy", err, ErrMembersBusy)
		testWords(t, "refusal message for busy room", err, "Finish the current room work before editing members.")
		edited, replayed, err := s.ReplaceMembers(ctx, current.Binding(), "roster", roster, current.Revision, current.Latest, true)
		testOK(t, "editing roster in idle room", err)
		testTrue(t, "first roster edit should not be a replay", !replayed)
		testDeep(t, "roster after edit", edited.Members, roster)
		testSame(t, "revision after edit", edited.Revision, current.Revision+1)
		testSame(t, "log position after edit", edited.Latest, current.Latest+1)
		after, err := s.Events(ctx, "room", 0, PageLimit, false)
		testOK(t, "reading log after roster edit", err)
		testSame(t, "event count after roster edit", len(after.Events), len(before.Events)+1)
		testDeep(t, "events prior to roster edit", after.Events[:len(before.Events)], before.Events)
		edit := after.Events[len(after.Events)-1]
		testSame(t, "roster event ID", edit.ID, "roster")
		testSame(t, "roster event sequence", edit.Seq, edited.Latest)
		testSame(t, "roster event kind", edit.Kind(), KindMembers)
		testSame(t, "roster event actor", edit.Actor, system())
		testSame(t, "roster event epoch", edit.Epoch, 1)
		testDeep(t, "roster event payload", edit.Payload, Payload(Membership{Previous: testMembers(), Members: roster,
			Revision: current.Revision}))
		// A reopened store sees the updated roster; the new member can reply while the removed member cannot.
		again := New(s.config, s.host)
		t.Cleanup(func() { again.Close() })
		reopened, err := again.Room(ctx, "room", false)
		testOK(t, "loading room from second store", err)
		testDeep(t, "roster in second store", reopened.Members, roster)
		followup, _, err := again.Append(ctx, Draft{Binding: reopened.Binding(), ID: "reply-2", Payload: Reply{
			Coordinates: coordinates("cat", "2"), Text: "Following up."}})
		testOK(t, "new member reply on same thread", err)
		_, _, err = again.Append(ctx, Draft{Binding: reopened.Binding(), ID: "reply-3", Payload: Reply{
			Coordinates: coordinates("bob", "3"), Text: "Again."}})
		testRefused(t, "reply from removed member", err, ErrInvalid)
		rosters, err := again.Rosters(ctx, "room", []Event{followup, said, edit, answered})
		testOK(t, "reading historical rosters for events", err)
		testDeep(t, "historical rosters per event", rosters, [][]Member{roster, testMembers(), roster, testMembers()})
	})
	t.Run("stale revision or log position rejects roster edit", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		roster := []Member{testMembers()[0], testNewcomer("cat")}
		testSay(t, s, made, "m1", "Hello.")
		_, _, err := s.ReplaceMembers(ctx, made.Binding(), "e1", roster, made.Revision, made.Latest, true)
		testRefused(t, "edit after log advance", err, ErrMembersChanged)
		testRefused(t, "edit after log advance as ErrChanged", err, ErrChanged)
		testWords(t, "refusal message for log advance", err, "This room changed. Reopen the member list and try again.")
		renamed, _, _, err := s.Rename(ctx, made.Binding(), "r1", "Renamed")
		testOK(t, "renaming room", err)
		_, _, err = s.ReplaceMembers(ctx, made.Binding(), "e1", roster, made.Revision, renamed.Latest, true)
		testRefused(t, "edit after revision advance", err, ErrMembersChanged)
		// Revision/log fence runs before the unchanged-roster short circuit.
		_, _, err = s.ReplaceMembers(ctx, made.Binding(), "e1", testMembers(), made.Revision, renamed.Latest, false)
		testRefused(t, "unchanged roster at stale revision", err, ErrMembersChanged)
		_, ok, err := s.Event(ctx, "room", "e1", false)
		testOK(t, "checking rejected edit ID", err)
		testTrue(t, "rejected edits write no event", !ok)
		edited, _, err := s.ReplaceMembers(ctx, made.Binding(), "e1", roster, renamed.Revision, renamed.Latest, true)
		testOK(t, "editing roster at current revision and log position", err)
		testSame(t, "revision after edit", edited.Revision, renamed.Revision+1)
		testDeep(t, "roster after edit", edited.Members, roster)
	})
	t.Run("unchanged roster writes nothing even in busy room", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		same, replayed, err := s.ReplaceMembers(ctx, made.Binding(), "e1", testMembers(), made.Revision, made.Latest, false)
		testOK(t, "unchanged roster in busy room", err)
		testTrue(t, "unchanged roster is not a replay", !replayed)
		testDeep(t, "room after unchanged roster", same, made)
		// Normalized fields are compared, so surrounding whitespace is ignored.
		spaced := testMembers()
		spaced[0].ID, spaced[0].Handle, spaced[0].Name = " ann ", " ann", "Ann "
		same, _, err = s.ReplaceMembers(ctx, made.Binding(), "e1", spaced, made.Revision, made.Latest, false)
		testOK(t, "unchanged roster with surrounding whitespace", err)
		testDeep(t, "room after whitespace-only difference", same, made)
		_, ok, err := s.Event(ctx, "room", "e1", false)
		testOK(t, "checking unchanged-roster event ID", err)
		testTrue(t, "unchanged roster writes no event", !ok)
		// Member ordering matters and triggers an edit.
		reordered := []Member{testMembers()[1], testMembers()[0]}
		_, _, err = s.ReplaceMembers(ctx, made.Binding(), "e1", reordered, made.Revision, made.Latest, false)
		testRefused(t, "reordered roster in busy room", err, ErrMembersBusy)
		edited, _, err := s.ReplaceMembers(ctx, made.Binding(), "e1", reordered, made.Revision, made.Latest, true)
		testOK(t, "reordered roster in idle room", err)
		testDeep(t, "roster after reorder", edited.Members, reordered)
		testSame(t, "revision after reorder", edited.Revision, made.Revision+1)
	})
	t.Run("retried roster edit replays original event", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		roster := []Member{testMembers()[0], testNewcomer("cat")}
		first, replayed, err := s.ReplaceMembers(ctx, made.Binding(), "e1", roster, made.Revision, made.Latest, true)
		testOK(t, "first roster edit", err)
		testTrue(t, "first roster edit should not be a replay", !replayed)
		testSay(t, s, first, "m1", "Hello.")
		current, err := s.Room(ctx, "room", false)
		testOK(t, "loading room after message", err)
		// Retries use original revision/log position and succeed even while busy.
		again, replayed, err := s.ReplaceMembers(ctx, made.Binding(), "e1", roster, made.Revision, made.Latest, false)
		testOK(t, "retrying roster edit", err)
		testTrue(t, "retry should replay", replayed)
		testDeep(t, "room returned by retry", again, current)
		_, replayed, err = s.ReplaceMembers(ctx, made.Binding(), "e1", roster, made.Revision, 0, false)
		testOK(t, "retrying roster edit with different log position", err)
		testTrue(t, "retry ignores log position mismatch", replayed)
		for _, retry := range []struct {
			what     string
			members  []Member
			revision int64
		}{{"other members", testMembers(), made.Revision}, {"another revision", roster, first.Revision}} {
			_, _, err = s.ReplaceMembers(ctx, made.Binding(), "e1", retry.members, retry.revision, made.Latest, true)
			testRefused(t, "retrying roster edit with "+retry.what, err, ErrEventTaken)
		}
		said := testSay(t, s, current, "m2", "Again.")
		_, _, err = s.ReplaceMembers(ctx, current.Binding(), said.ID, roster, current.Revision, current.Latest, true)
		testRefused(t, "roster edit reusing message event ID", err, ErrEventTaken)
		// Room existence and authority checks run before idempotency checks.
		moved := made.Binding()
		moved.Authority = "install:other"
		_, _, err = s.ReplaceMembers(ctx, moved, "e1", roster, made.Revision, made.Latest, true)
		testRefused(t, "retrying roster edit under wrong host", err, ErrAuthority)
		_, err = s.Disband(ctx, made.Binding())
		testOK(t, "disbanding room", err)
		_, _, err = s.ReplaceMembers(ctx, made.Binding(), "e1", roster, made.Revision, made.Latest, true)
		testRefused(t, "retrying roster edit after disband", err, ErrNoRoom)
	})
	t.Run("roster edit requires live hosted room and valid arguments", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		roster := []Member{testMembers()[0], testNewcomer("cat")}
		edit := func(binding Binding, event string, members []Member, revision, latest int64) error {
			_, _, err := s.ReplaceMembers(ctx, binding, event, members, revision, latest, true)
			return err
		}
		stale := made.Binding()
		stale.Epoch = 2
		testRefused(t, "edit at stale epoch", edit(stale, "e1", roster, 1, 1), ErrAuthority)
		moved := made.Binding()
		moved.Authority = "install:other"
		testRefused(t, "edit for another host", edit(moved, "e1", roster, 1, 1), ErrAuthority)
		missing := made.Binding()
		missing.Room = "missing"
		testRefused(t, "editing missing room", edit(missing, "e1", roster, 1, 1), ErrNoRoom)
		unhosted := made.Binding()
		unhosted.Epoch = 0
		testWords(t, "edit at epoch 0", edit(unhosted, "e1", roster, 1, 1), "Roster updates require a 1-based host epoch.")
		nameless := made.Binding()
		nameless.Authority = ""
		testRefused(t, "edit without host", edit(nameless, "e1", roster, 1, 1), ErrInvalid)
		spaced := made.Binding()
		spaced.Room = "bad id"
		testRefused(t, "editing room ID with space", edit(spaced, "e1", roster, 1, 1), ErrInvalid)
		testRefused(t, "edit with invalid event ID", edit(made.Binding(), "bad id", roster, 1, 1), ErrInvalid)
		for _, bad := range []struct {
			what             string
			revision, latest int64
		}{{"revision 0", 0, 1}, {"negative log position", 1, -1}} {
			testWords(t, "edit with "+bad.what, edit(made.Binding(), "e1", roster, bad.revision, bad.latest),
				"Roster updates require a 1-based room revision and a non-negative log position.")
		}
		twice := []Member{testMembers()[0], testMembers()[0]}
		testWords(t, "edit listing duplicate member", edit(made.Binding(), "e1", twice, 1, 1),
			"Member ann is listed twice. Member IDs must be unique within a room.")
		crowd := make([]Member, MaxMembers+1)
		for i := range crowd {
			id := fmt.Sprintf("m%03d", i)
			crowd[i] = Member{ID: id, Profile: "default", Handle: id}
		}
		testWords(t, "edit exceeding max members", edit(made.Binding(), "e1", crowd, 1, 1),
			"A room can have at most 128 members.")
		testSame(t, "log position after rejected edits", testLatest(t, s, "room"), made.Latest)
		_, err := s.Disband(ctx, made.Binding())
		testOK(t, "disbanding room", err)
		testRefused(t, "editing disbanded room", edit(made.Binding(), "e1", roster, made.Revision+1, made.Latest+1), ErrNoRoom)
		testExec(t, s, `UPDATE rooms SET disbanded_at = ? WHERE id = 'room'`, time.Now().Add(-Retention-time.Hour).UnixMilli())
		_, err = s.Prune(ctx)
		testOK(t, "pruning expired room", err)
		testRefused(t, "editing expired room", edit(made.Binding(), "e1", roster, 1, 1), ErrExpired)
	})
	t.Run("remote members cannot be removed or modified", func(t *testing.T) {
		s := testStore(t)
		made := testPeerRoom(t, s, "room")
		ann := testMembers()[0]
		testRefusedEdit(t, s, "room", "drop", []Member{ann}, ErrMemberPeer, testLeavePeer)
		moved := testRemote("rex")
		moved.Peer.URL = "https://peer.example/p/other"
		testRefusedEdit(t, s, "room", "move", []Member{ann, moved}, ErrMemberIdentity, testKeptSeat)
		testRefusedEdit(t, s, "room", "join", []Member{ann, testRemote("rex"), testRemote("zed")}, ErrMemberPeer, testJoinPeer)
		edited := testReplace(t, s, "room", "add", []Member{ann, testRemote("rex"), testNewcomer("cat")})
		testDeep(t, "roster with remote member preserved", edited.Members, []Member{ann, testRemote("rex"), testNewcomer("cat")})
		testSame(t, "revision after edit", edited.Revision, made.Revision+1)
		// Seat rule errors classify under ErrInvalid.
		_, _, err := testEdit(t, s, "room", "drop", []Member{ann})
		testRefused(t, "removing remote member classifies as ErrInvalid", err, ErrInvalid)
	})
	t.Run("added members cannot reuse a former member's handle or identity", func(t *testing.T) {
		s := testStore(t)
		testRoom(t, s, "room")
		ann, bob, cat := testMembers()[0], testMembers()[1], testNewcomer("cat")
		// Current roster counts, so an added member cannot claim a leaving member's handle (case-insensitive).
		rob := testNewcomer("rob")
		rob.Handle = "BOB"
		testRefusedEdit(t, s, "room", "rob", []Member{ann, rob}, ErrMemberIdentity, testOldHandle)
		testReplace(t, s, "room", "e1", []Member{ann, cat})
		// Former roster from prior edit also blocks handle or identity reuse.
		rob.Handle = "bob"
		testRefusedEdit(t, s, "room", "rob-2", []Member{ann, cat, rob}, ErrMemberIdentity, testOldHandle)
		home := bob
		home.Profile = "home"
		testRefusedEdit(t, s, "room", "bob-home", []Member{ann, cat, home}, ErrMemberIdentity, testOldMember)
		handled := bob
		handled.Handle = "bobby"
		testRefusedEdit(t, s, "room", "bob-handle", []Member{ann, cat, handled}, ErrMemberIdentity, testOldMember)
		upper := bob
		upper.ID = "BOB"
		testRefusedEdit(t, s, "room", "bob-upper", []Member{ann, cat, upper}, ErrMemberIdentity, testOldHandle)
		// A returning member may rejoin with identical ID, profile, and handle while updating Display Name.
		returning := bob
		returning.Name = "Bob"
		edited := testReplace(t, s, "room", "e2", []Member{ann, cat, returning})
		testDeep(t, "roster with returning member", edited.Members, []Member{ann, cat, returning})
		// All prior rosters remain checked across subsequent edits.
		testReplace(t, s, "room", "e3", []Member{ann, returning})
		kit := testNewcomer("kit")
		kit.Handle = "cat"
		testRefusedEdit(t, s, "room", "kit", []Member{ann, returning, kit}, ErrMemberIdentity, testOldHandle)
	})
	t.Run("lead must stay on roster under lead routing", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		_, _, _, err := s.SaveSettings(ctx, made.Binding(), "c1", "Ship", "", testText(RoutingLead), testText("ann"),
			[]string{"ann", "bob"})
		testOK(t, "saving lead routing with ann", err)
		testRefusedEdit(t, s, "room", "drop-ann", []Member{testMembers()[1], testNewcomer("cat")}, ErrMemberLead, testLeadLeaves)
		testReplace(t, s, "room", "drop-bob", []Member{testMembers()[0], testNewcomer("cat")})
		// Lead may leave after switching away from lead routing.
		_, _, _, err = s.SaveSettings(ctx, made.Binding(), "c2", "Ship", "", testText(RoutingAuto), nil, nil)
		testOK(t, "switching to auto routing", err)
		edited := testReplace(t, s, "room", "drop-ann", []Member{testNewcomer("cat"), testNewcomer("dot")})
		testDeep(t, "roster after former lead leaves", edited.Members, []Member{testNewcomer("cat"), testNewcomer("dot")})
	})
}

// TestCheckMembers verifies seat validation ordering, case-insensitive comparison, and former roster checks.
func TestCheckMembers(t *testing.T) {
	ann, bob, rex := testMembers()[0], testMembers()[1], testRemote("rex")
	upper := ann
	upper.ID = "ANN"
	renamed := ann
	renamed.Name = "Annie"
	turned := bob
	turned.Profile, turned.Peer = "", rex.Peer
	moved := rex
	moved.Peer = &Peer{Installation: "install:peer", Profile: "home", URL: "https://peer.example/p/home"}
	local := Member{ID: "rex", Profile: "work", Handle: "rex"}
	bare := Member{ID: "rex", Handle: "rex"}
	kit := testNewcomer("kit")
	kit.Handle = "bob"
	lead := Settings{Routing: RoutingLead, Lead: "ann"}
	everyone := Settings{Routing: RoutingEveryone}
	for _, check := range []struct {
		what              string
		members, previous []Member
		former            [][]Member
		settings          Settings
		words             string
	}{
		{"unchanged roster", []Member{ann, bob}, []Member{ann, bob}, nil, lead, ""},
		{"kept ID with different case", []Member{upper, bob}, []Member{ann, bob}, nil, everyone, testKeptSeat},
		{"kept member with new display name", []Member{renamed, bob}, []Member{ann, bob}, nil, everyone, testKeptSeat},
		{"duplicate folded ID where later entry wins", []Member{ann, upper}, []Member{ann}, nil, everyone, testKeptSeat},
		{"seat change before new remote member", []Member{renamed, rex}, []Member{ann}, nil, everyone, testKeptSeat},
		{"new remote member before seat change", []Member{rex, renamed}, []Member{ann}, nil, everyone, testJoinPeer},
		{"local member converted to remote", []Member{ann, turned}, []Member{ann, bob}, nil, everyone, testJoinPeer},
		{"remote member peer address changed", []Member{ann, moved}, []Member{ann, rex}, nil, everyone, testKeptSeat},
		{"seat change before remote member removed", []Member{renamed}, []Member{ann, rex}, nil, everyone, testKeptSeat},
		{"remote member removed", []Member{ann}, []Member{ann, rex}, nil, everyone, testLeavePeer},
		{"handle reused from current roster", []Member{ann, kit}, []Member{ann, bob}, nil, everyone, testOldHandle},
		{"handle reused from older roster", []Member{ann, kit}, []Member{ann}, [][]Member{{ann}, {ann, bob}}, everyone, testOldHandle},
		{"former member rejoining with matching identity", []Member{ann, bob}, []Member{ann}, [][]Member{{ann, bob}}, everyone, ""},
		{"former remote member returning as local", []Member{ann, local}, []Member{ann}, [][]Member{{ann, rex}}, everyone,
			testOldMember},
		{"former remote member returning without peer", []Member{ann, bare}, []Member{ann}, [][]Member{{ann, rex}}, everyone,
			testOldMember},
		{"lead removed under lead routing", []Member{bob}, []Member{ann, bob}, nil, lead, testLeadLeaves},
		{"lead matched case-insensitively on removal", []Member{upper}, []Member{upper}, nil, lead, testLeadLeaves},
		{"lead removed under auto routing", []Member{bob}, []Member{ann, bob}, nil, Settings{Routing: RoutingAuto, Lead: "ann"}, ""},
	} {
		err := checkMembers(check.members, check.previous, check.former, check.settings)
		if check.words == "" {
			testOK(t, "checking "+check.what, err)
			continue
		}
		testWords(t, "checking "+check.what, err, check.words)
	}
}

// TestRosters verifies historical roster lookup per event in arbitrary input order.
func TestRosters(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	made := testRoom(t, s, "room")
	ann, cat, dot := testMembers()[0], testNewcomer("cat"), testNewcomer("dot")
	m1 := testSay(t, s, made, "m1", "One.")
	testReplace(t, s, "room", "e1", []Member{ann, cat})
	m2 := testSay(t, s, made, "m2", "Two.")
	testReplace(t, s, "room", "e2", []Member{ann, cat, dot})
	m3 := testSay(t, s, made, "m3", "Three.")
	e1, _, err := s.Event(ctx, "room", "e1", false)
	testOK(t, "reading first roster edit", err)
	e2, _, err := s.Event(ctx, "room", "e2", false)
	testOK(t, "reading second roster edit", err)
	rosters, err := s.Rosters(ctx, "room", []Event{m3, m1, e1, m2, e2})
	testOK(t, "reading historical rosters", err)
	testDeep(t, "historical rosters", rosters, [][]Member{{ann, cat, dot}, testMembers(), {ann, cat}, {ann, cat}, {ann, cat, dot}})
	rosters, err = s.Rosters(ctx, "room", []Event{m3})
	testOK(t, "reading roster for latest event", err)
	testDeep(t, "roster for latest event", rosters, [][]Member{{ann, cat, dot}})
	rosters, err = s.Rosters(ctx, "room", nil)
	testOK(t, "reading rosters for empty input", err)
	testSame(t, "roster count for empty input", len(rosters), 0)
	plain := testRoom(t, s, "plain")
	hello := testSay(t, s, plain, "m1", "Hello.")
	rosters, err = s.Rosters(ctx, "plain", []Event{hello})
	testOK(t, "reading roster in room without edits", err)
	testDeep(t, "roster in room without edits", rosters, [][]Member{testMembers()})
	current, err := s.Room(ctx, "room", false)
	testOK(t, "loading room before disband", err)
	_, err = s.Disband(ctx, current.Binding())
	testOK(t, "disbanding room", err)
	rosters, err = s.Rosters(ctx, "room", []Event{m1, m3})
	testOK(t, "reading historical rosters in disbanded room with retained log", err)
	testDeep(t, "historical rosters in disbanded room", rosters, [][]Member{testMembers(), {ann, cat, dot}})
	testExec(t, s, `UPDATE rooms SET disbanded_at = ? WHERE id = 'room'`, time.Now().Add(-Retention-time.Hour).UnixMilli())
	_, err = s.Prune(ctx)
	testOK(t, "pruning expired room", err)
	_, err = s.Rosters(ctx, "room", []Event{m1})
	testRefused(t, "reading rosters in expired room", err, ErrExpired)
	_, err = s.Rosters(ctx, "missing", []Event{m1})
	testRefused(t, "reading rosters in missing room", err, ErrNoRoom)
	_, err = s.Rosters(ctx, "bad id", nil)
	testRefused(t, "reading rosters with invalid room ID", err, ErrInvalid)
}
