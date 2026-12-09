package room

import (
	"fmt"
	"testing"
	"time"
)

// The words that a roster edit refusal gives for each seat rule
const (
	testJoinPeer   = "A member from another icebath can only join when the room is created."
	testLeavePeer  = "A member from another icebath can't be removed from a room. Make a new room without that member instead."
	testKeptSeat   = "Existing member identities must be kept unchanged."
	testOldHandle  = "A former member's handle can't be reused for a different member."
	testOldMember  = "A former member's identity can't be reused for a different member."
	testLeadLeaves = "Change the room's lead before removing it."
)

// testNewcomer returns a local member with the id as its handle, answering from a profile that no test room seats
func testNewcomer(id string) Member {
	return Member{ID: id, Profile: "home", Handle: id}
}

// testRemote returns a member with the id as its handle, answering from another icebath
func testRemote(id string) Member {
	return Member{ID: id, Handle: id, Peer: &Peer{Installation: "install:peer", Profile: "work", URL: "https://peer.example/p/work"}}
}

// testPeerRoom makes a room that seats ann and the remote member rex
func testPeerRoom(t *testing.T, s *Store, id string) Room {
	t.Helper()
	made, fresh, err := s.Create(t.Context(), Spec{ID: id, Name: "Room " + id, Members: []Member{testMembers()[0], testRemote("rex")}})
	testOK(t, "making the room "+id+" with a remote member", err)
	testTrue(t, "the room "+id+" with a remote member is new", fresh)
	return made
}

// testEdit replaces the room roster with the room ready, at the revision and the log position that the room has now, and returns what
// ReplaceMembers returns
func testEdit(t *testing.T, s *Store, room, event string, members []Member) (Room, bool, error) {
	t.Helper()
	found, err := s.Room(t.Context(), room, false)
	testOK(t, "reading the room "+room, err)
	return s.ReplaceMembers(t.Context(), found.Binding(), event, members, found.Revision, found.Latest, true)
}

// testReplace replaces the room roster like testEdit, and stops the test when the edit fails
func testReplace(t *testing.T, s *Store, room, event string, members []Member) Room {
	t.Helper()
	edited, replayed, err := testEdit(t, s, room, event, members)
	testOK(t, "replacing the members under "+event, err)
	testTrue(t, "the roster edit "+event+" is new", !replayed)
	return edited
}

// testRefusedEdit notes a failure unless the roster edit is refused with the sentinel and the exact words, and the room stays unchanged
func testRefusedEdit(t *testing.T, s *Store, room, event string, members []Member, want error, words string) {
	t.Helper()
	before, err := s.Room(t.Context(), room, false)
	testOK(t, "reading the room "+room+" before the edit "+event, err)
	_, _, err = testEdit(t, s, room, event, members)
	testRefused(t, "the roster edit "+event, err, want)
	testWords(t, "the refusal for the roster edit "+event, err, words)
	after, err := s.Room(t.Context(), room, false)
	testOK(t, "reading the room "+room+" after the edit "+event, err)
	testDeep(t, "the room after the refused roster edit "+event, after, before)
}

// ReplaceMembers replaces the roster in one write fenced on the revision and the log position, replays a retry from its first event,
// writes nothing when the roster is unchanged, and refuses every broken seat rule. Each subtest that ports an upstream case carries the
// upstream test name from tests/contracts/gateway/test_hosted_room_log_contract.py or tests/tui_gateway/test_hosted_room_membership.py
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
		// A local seat already answers from its own profile, so naming that profile again keeps every seat and writes nothing
		kept, replayed, err := testEdit(t, s, "room", "adopt", testMembers())
		testOK(t, "keeping every seat with its own profile", err)
		testTrue(t, "keeping every seat is not a replay", !replayed)
		testDeep(t, "the room after keeping every seat", kept, made)
		_, ok, err := s.Event(ctx, "room", "adopt", false)
		testOK(t, "reading the event under the id for the kept seats", err)
		testTrue(t, "keeping every seat writes nothing", !ok)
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
		testOK(t, "reading the log before the roster edit", err)
		roster := []Member{testMembers()[0], testNewcomer("cat")}
		current, err := s.Room(ctx, "room", false)
		testOK(t, "reading the room before the roster edit", err)
		_, _, err = s.ReplaceMembers(ctx, current.Binding(), "roster", roster, current.Revision, current.Latest, false)
		testRefused(t, "editing the roster while the room has work in progress", err, ErrMembersBusy)
		testWords(t, "the refusal for a busy room", err, "Finish the current room work before editing members.")
		edited, replayed, err := s.ReplaceMembers(ctx, current.Binding(), "roster", roster, current.Revision, current.Latest, true)
		testOK(t, "editing the roster in a ready room", err)
		testTrue(t, "the first roster edit is new", !replayed)
		testDeep(t, "the roster after the edit", edited.Members, roster)
		testSame(t, "the revision after the edit", edited.Revision, current.Revision+1)
		testSame(t, "the log position after the edit", edited.Latest, current.Latest+1)
		after, err := s.Events(ctx, "room", 0, PageLimit, false)
		testOK(t, "reading the log after the roster edit", err)
		testSame(t, "the events after the roster edit", len(after.Events), len(before.Events)+1)
		testDeep(t, "the events before the roster edit, kept unchanged", after.Events[:len(before.Events)], before.Events)
		edit := after.Events[len(after.Events)-1]
		testSame(t, "the roster event id", edit.ID, "roster")
		testSame(t, "the roster event seq", edit.Seq, edited.Latest)
		testSame(t, "the roster event kind", edit.Kind(), KindMembers)
		testSame(t, "the roster event author", edit.Actor, system())
		testSame(t, "the roster event epoch", edit.Epoch, 1)
		testDeep(t, "the roster event payload", edit.Payload, Payload(Membership{Previous: testMembers(), Members: roster,
			Revision: current.Revision}))
		// A second store over the same file, like an icebath started again, reads the new roster, and the new member replies on the
		// same thread while a reply from the member that left is refused
		again := New(s.config, s.host)
		t.Cleanup(func() { again.Close() })
		reopened, err := again.Room(ctx, "room", false)
		testOK(t, "reading the room from a second store", err)
		testDeep(t, "the roster that a second store reads", reopened.Members, roster)
		followup, _, err := again.Append(ctx, Draft{Binding: reopened.Binding(), ID: "reply-2", Payload: Reply{
			Coordinates: coordinates("cat", "2"), Text: "Following up."}})
		testOK(t, "the new member replying on the same thread", err)
		_, _, err = again.Append(ctx, Draft{Binding: reopened.Binding(), ID: "reply-3", Payload: Reply{
			Coordinates: coordinates("bob", "3"), Text: "Again."}})
		testRefused(t, "a reply from the member that left", err, ErrInvalid)
		rosters, err := again.Rosters(ctx, "room", []Event{followup, said, edit, answered})
		testOK(t, "reading the roster for each event", err)
		testDeep(t, "the roster for each event", rosters, [][]Member{roster, testMembers(), roster, testMembers()})
	})
	t.Run("a roster edit made against another revision or log position is refused", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		roster := []Member{testMembers()[0], testNewcomer("cat")}
		testSay(t, s, made, "m1", "Hello.")
		_, _, err := s.ReplaceMembers(ctx, made.Binding(), "e1", roster, made.Revision, made.Latest, true)
		testRefused(t, "an edit after the log moved", err, ErrMembersChanged)
		testRefused(t, "an edit after the log moved, counted as a changed room", err, ErrChanged)
		testWords(t, "the refusal for an edit after the log moved", err, "This room changed. Open its members again and try again.")
		renamed, _, _, err := s.Rename(ctx, made.Binding(), "r1", "Renamed")
		testOK(t, "renaming the room", err)
		_, _, err = s.ReplaceMembers(ctx, made.Binding(), "e1", roster, made.Revision, renamed.Latest, true)
		testRefused(t, "an edit after the revision moved", err, ErrMembersChanged)
		// The fence comes before the unchanged roster check, so even the stored roster at a stale revision is refused
		_, _, err = s.ReplaceMembers(ctx, made.Binding(), "e1", testMembers(), made.Revision, renamed.Latest, false)
		testRefused(t, "an unchanged roster at a stale revision", err, ErrMembersChanged)
		_, ok, err := s.Event(ctx, "room", "e1", false)
		testOK(t, "reading the event under the refused edit id", err)
		testTrue(t, "the refused edits write nothing", !ok)
		edited, _, err := s.ReplaceMembers(ctx, made.Binding(), "e1", roster, renamed.Revision, renamed.Latest, true)
		testOK(t, "editing the roster at the current revision and log position", err)
		testSame(t, "the revision after the edit", edited.Revision, renamed.Revision+1)
		testDeep(t, "the roster after the edit", edited.Members, roster)
	})
	t.Run("an unchanged roster writes nothing even in a busy room", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		same, replayed, err := s.ReplaceMembers(ctx, made.Binding(), "e1", testMembers(), made.Revision, made.Latest, false)
		testOK(t, "an unchanged roster in a busy room", err)
		testTrue(t, "an unchanged roster is not a replay", !replayed)
		testDeep(t, "the room after an unchanged roster", same, made)
		// The members compare in their stored form, so spaces around ids, handles and names change nothing
		spaced := testMembers()
		spaced[0].ID, spaced[0].Handle, spaced[0].Name = " ann ", " ann", "Ann "
		same, _, err = s.ReplaceMembers(ctx, made.Binding(), "e1", spaced, made.Revision, made.Latest, false)
		testOK(t, "an unchanged roster with spaces around its fields", err)
		testDeep(t, "the room after an unchanged roster with spaces", same, made)
		_, ok, err := s.Event(ctx, "room", "e1", false)
		testOK(t, "reading the event under the id for the unchanged roster", err)
		testTrue(t, "an unchanged roster writes nothing", !ok)
		// The seat order counts, so the same seats in another order make a changed roster
		reordered := []Member{testMembers()[1], testMembers()[0]}
		_, _, err = s.ReplaceMembers(ctx, made.Binding(), "e1", reordered, made.Revision, made.Latest, false)
		testRefused(t, "a reordered roster in a busy room", err, ErrMembersBusy)
		edited, _, err := s.ReplaceMembers(ctx, made.Binding(), "e1", reordered, made.Revision, made.Latest, true)
		testOK(t, "a reordered roster in a ready room", err)
		testDeep(t, "the roster after the reorder", edited.Members, reordered)
		testSame(t, "the revision after the reorder", edited.Revision, made.Revision+1)
	})
	t.Run("a retried roster edit replays from its own first event", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		roster := []Member{testMembers()[0], testNewcomer("cat")}
		first, replayed, err := s.ReplaceMembers(ctx, made.Binding(), "e1", roster, made.Revision, made.Latest, true)
		testOK(t, "the first roster edit", err)
		testTrue(t, "the first roster edit is new", !replayed)
		testSay(t, s, first, "m1", "Hello.")
		current, err := s.Room(ctx, "room", false)
		testOK(t, "reading the room after the message", err)
		// The retry carries the revision and the log position from its first try, and returns the current room, also while not ready
		again, replayed, err := s.ReplaceMembers(ctx, made.Binding(), "e1", roster, made.Revision, made.Latest, false)
		testOK(t, "retrying the roster edit", err)
		testTrue(t, "the retry replays", replayed)
		testDeep(t, "the room the retry returns", again, current)
		_, replayed, err = s.ReplaceMembers(ctx, made.Binding(), "e1", roster, made.Revision, 0, false)
		testOK(t, "retrying the roster edit at another log position", err)
		testTrue(t, "a retry does not compare the log position", replayed)
		for _, retry := range []struct {
			what     string
			members  []Member
			revision int64
		}{{"other members", testMembers(), made.Revision}, {"another revision", roster, first.Revision}} {
			_, _, err = s.ReplaceMembers(ctx, made.Binding(), "e1", retry.members, retry.revision, made.Latest, true)
			testRefused(t, "retrying the roster edit with "+retry.what, err, ErrEventTaken)
		}
		said := testSay(t, s, current, "m2", "Again.")
		_, _, err = s.ReplaceMembers(ctx, current.Binding(), said.ID, roster, current.Revision, current.Latest, true)
		testRefused(t, "a roster edit under the id for a message", err, ErrEventTaken)
		// The room and its host are checked before the stored event
		moved := made.Binding()
		moved.Authority = "install:other"
		_, _, err = s.ReplaceMembers(ctx, moved, "e1", roster, made.Revision, made.Latest, true)
		testRefused(t, "retrying the roster edit for another host", err, ErrAuthority)
		_, err = s.Disband(ctx, made.Binding())
		testOK(t, "disbanding the room", err)
		_, _, err = s.ReplaceMembers(ctx, made.Binding(), "e1", roster, made.Revision, made.Latest, true)
		testRefused(t, "retrying the roster edit after the disband", err, ErrNoRoom)
	})
	t.Run("a roster edit needs a live room hosted at the binding and a well formed request", func(t *testing.T) {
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
		testRefused(t, "an edit at a stale epoch", edit(stale, "e1", roster, 1, 1), ErrAuthority)
		moved := made.Binding()
		moved.Authority = "install:other"
		testRefused(t, "an edit for another host", edit(moved, "e1", roster, 1, 1), ErrAuthority)
		missing := made.Binding()
		missing.Room = "missing"
		testRefused(t, "editing a missing room", edit(missing, "e1", roster, 1, 1), ErrNoRoom)
		unhosted := made.Binding()
		unhosted.Epoch = 0
		testWords(t, "an edit at epoch 0", edit(unhosted, "e1", roster, 1, 1), "A roster edit needs the room's host epoch, starting at 1.")
		nameless := made.Binding()
		nameless.Authority = ""
		testRefused(t, "an edit without a host", edit(nameless, "e1", roster, 1, 1), ErrInvalid)
		spaced := made.Binding()
		spaced.Room = "bad id"
		testRefused(t, "editing a room id with a space", edit(spaced, "e1", roster, 1, 1), ErrInvalid)
		testRefused(t, "an edit under an event id with a space", edit(made.Binding(), "bad id", roster, 1, 1), ErrInvalid)
		for _, bad := range []struct {
			what             string
			revision, latest int64
		}{{"revision 0", 0, 1}, {"a log position before the start", 1, -1}} {
			testWords(t, "an edit at "+bad.what, edit(made.Binding(), "e1", roster, bad.revision, bad.latest), "A roster edit needs the "+
				"room revision and log position that the editor read: a revision from 1 and a position from 0.")
		}
		twice := []Member{testMembers()[0], testMembers()[0]}
		testWords(t, "an edit that seats a member twice", edit(made.Binding(), "e1", twice, 1, 1), "The member ann is seated twice. "+
			"Member ids must be unique in a room.")
		crowd := make([]Member, MaxMembers+1)
		for i := range crowd {
			id := fmt.Sprintf("m%03d", i)
			crowd[i] = Member{ID: id, Profile: "default", Handle: id}
		}
		testWords(t, "an edit with more members than a room seats", edit(made.Binding(), "e1", crowd, 1, 1),
			"A room seats 128 members at most.")
		testSame(t, "the log position after the refused edits", testLatest(t, s, "room"), made.Latest)
		_, err := s.Disband(ctx, made.Binding())
		testOK(t, "disbanding the room", err)
		testRefused(t, "editing a disbanded room", edit(made.Binding(), "e1", roster, made.Revision+1, made.Latest+1), ErrNoRoom)
		testExec(t, s, `UPDATE rooms SET disbanded_at = ? WHERE id = 'room'`, time.Now().Add(-Retention-time.Hour).UnixMilli())
		_, err = s.Prune(ctx)
		testOK(t, "pruning the room disbanded long ago", err)
		testRefused(t, "editing a room with a removed log", edit(made.Binding(), "e1", roster, 1, 1), ErrExpired)
	})
	t.Run("a kept member from another icebath stays and keeps its seat unchanged", func(t *testing.T) {
		s := testStore(t)
		made := testPeerRoom(t, s, "room")
		ann := testMembers()[0]
		testRefusedEdit(t, s, "room", "drop", []Member{ann}, ErrMemberPeer, testLeavePeer)
		moved := testRemote("rex")
		moved.Peer.URL = "https://peer.example/p/other"
		testRefusedEdit(t, s, "room", "move", []Member{ann, moved}, ErrMemberIdentity, testKeptSeat)
		testRefusedEdit(t, s, "room", "join", []Member{ann, testRemote("rex"), testRemote("zed")}, ErrMemberPeer, testJoinPeer)
		edited := testReplace(t, s, "room", "add", []Member{ann, testRemote("rex"), testNewcomer("cat")})
		testDeep(t, "the roster with the remote member kept", edited.Members, []Member{ann, testRemote("rex"), testNewcomer("cat")})
		testSame(t, "the revision after the edit", edited.Revision, made.Revision+1)
		// Every broken seat rule counts as an invalid request
		_, _, err := testEdit(t, s, "room", "drop", []Member{ann})
		testRefused(t, "removing the remote member, counted as an invalid request", err, ErrInvalid)
	})
	t.Run("an added member never reuses a former member's handle or identity", func(t *testing.T) {
		s := testStore(t)
		testRoom(t, s, "room")
		ann, bob, cat := testMembers()[0], testMembers()[1], testNewcomer("cat")
		// The current roster counts, so a new member can't take the handle from a member that leaves in the same edit, in any case
		rob := testNewcomer("rob")
		rob.Handle = "BOB"
		testRefusedEdit(t, s, "room", "rob", []Member{ann, rob}, ErrMemberIdentity, testOldHandle)
		testReplace(t, s, "room", "e1", []Member{ann, cat})
		// The roster before the first edit counts after it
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
		// A former member comes back with its id, profile and handle, and its display name may change
		returning := bob
		returning.Name = "Bob"
		edited := testReplace(t, s, "room", "e2", []Member{ann, cat, returning})
		testDeep(t, "the roster with the returning member", edited.Members, []Member{ann, cat, returning})
		// The roster before every earlier edit counts, so cat's handle stays taken after cat leaves
		testReplace(t, s, "room", "e3", []Member{ann, returning})
		kit := testNewcomer("kit")
		kit.Handle = "cat"
		testRefusedEdit(t, s, "room", "kit", []Member{ann, returning, kit}, ErrMemberIdentity, testOldHandle)
	})
	t.Run("the lead stays on the roster under lead routing", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testRoom(t, s, "room")
		_, _, _, err := s.SaveSettings(ctx, made.Binding(), "c1", "Ship", "", testText(RoutingLead), testText("ann"),
			[]string{"ann", "bob"})
		testOK(t, "saving lead routing with ann as the lead", err)
		testRefusedEdit(t, s, "room", "drop-ann", []Member{testMembers()[1], testNewcomer("cat")}, ErrMemberLead, testLeadLeaves)
		testReplace(t, s, "room", "drop-bob", []Member{testMembers()[0], testNewcomer("cat")})
		// Under another routing mode the lead may leave
		_, _, _, err = s.SaveSettings(ctx, made.Binding(), "c2", "Ship", "", testText(RoutingAuto), nil, nil)
		testOK(t, "saving auto routing", err)
		edited := testReplace(t, s, "room", "drop-ann", []Member{testNewcomer("cat"), testNewcomer("dot")})
		testDeep(t, "the roster without the former lead", edited.Members, []Member{testNewcomer("cat"), testNewcomer("dot")})
	})
}

// checkMembers runs the seat rules in their order, compares ids and handles without regard to case, and reads every roster it is given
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
		{"an unchanged roster", []Member{ann, bob}, []Member{ann, bob}, nil, lead, ""},
		{"a kept id in another case", []Member{upper, bob}, []Member{ann, bob}, nil, everyone, testKeptSeat},
		{"a kept seat with a new name", []Member{renamed, bob}, []Member{ann, bob}, nil, everyone, testKeptSeat},
		{"two seats with one folded id, where the later seat counts", []Member{ann, upper}, []Member{ann}, nil, everyone, testKeptSeat},
		{"a seat change before a new remote member", []Member{renamed, rex}, []Member{ann}, nil, everyone, testKeptSeat},
		{"a new remote member before a seat change", []Member{rex, renamed}, []Member{ann}, nil, everyone, testJoinPeer},
		{"a local seat turned remote", []Member{ann, turned}, []Member{ann, bob}, nil, everyone, testJoinPeer},
		{"a remote seat at another address", []Member{ann, moved}, []Member{ann, rex}, nil, everyone, testKeptSeat},
		{"a seat change before a remote member leaves", []Member{renamed}, []Member{ann, rex}, nil, everyone, testKeptSeat},
		{"a remote member that leaves", []Member{ann}, []Member{ann, rex}, nil, everyone, testLeavePeer},
		{"a handle from the current roster", []Member{ann, kit}, []Member{ann, bob}, nil, everyone, testOldHandle},
		{"a handle from an older former roster", []Member{ann, kit}, []Member{ann}, [][]Member{{ann}, {ann, bob}}, everyone, testOldHandle},
		{"a former member back with its own handle", []Member{ann, bob}, []Member{ann}, [][]Member{{ann, bob}}, everyone, ""},
		{"a former remote member back as a local member", []Member{ann, local}, []Member{ann}, [][]Member{{ann, rex}}, everyone,
			testOldMember},
		{"a former remote member back without its address", []Member{ann, bare}, []Member{ann}, [][]Member{{ann, rex}}, everyone,
			testOldMember},
		{"a lead that leaves", []Member{bob}, []Member{ann, bob}, nil, lead, testLeadLeaves},
		{"a lead seated under another case", []Member{upper}, []Member{upper}, nil, lead, testLeadLeaves},
		{"a lead that leaves under auto routing", []Member{bob}, []Member{ann, bob}, nil, Settings{Routing: RoutingAuto, Lead: "ann"}, ""},
	} {
		err := checkMembers(check.members, check.previous, check.former, check.settings)
		if check.words == "" {
			testOK(t, "checking "+check.what, err)
			continue
		}
		testWords(t, "checking "+check.what, err, check.words)
	}
}

// Rosters gives each logged event the roster that the room seated when the event was written, in any event order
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
	testOK(t, "reading the first roster edit", err)
	e2, _, err := s.Event(ctx, "room", "e2", false)
	testOK(t, "reading the second roster edit", err)
	rosters, err := s.Rosters(ctx, "room", []Event{m3, m1, e1, m2, e2})
	testOK(t, "reading the roster for each event", err)
	testDeep(t, "the roster for each event", rosters, [][]Member{{ann, cat, dot}, testMembers(), {ann, cat}, {ann, cat}, {ann, cat, dot}})
	rosters, err = s.Rosters(ctx, "room", []Event{m3})
	testOK(t, "reading the roster for the newest event", err)
	testDeep(t, "the roster for the newest event", rosters, [][]Member{{ann, cat, dot}})
	rosters, err = s.Rosters(ctx, "room", nil)
	testOK(t, "reading the roster for no event", err)
	testSame(t, "the rosters for no event", len(rosters), 0)
	plain := testRoom(t, s, "plain")
	hello := testSay(t, s, plain, "m1", "Hello.")
	rosters, err = s.Rosters(ctx, "plain", []Event{hello})
	testOK(t, "reading the roster in a room without roster edits", err)
	testDeep(t, "the roster in a room without roster edits", rosters, [][]Member{testMembers()})
	current, err := s.Room(ctx, "room", false)
	testOK(t, "reading the room before the disband", err)
	_, err = s.Disband(ctx, current.Binding())
	testOK(t, "disbanding the room", err)
	rosters, err = s.Rosters(ctx, "room", []Event{m1, m3})
	testOK(t, "reading the roster in a disbanded room with a kept log", err)
	testDeep(t, "the roster in a disbanded room", rosters, [][]Member{testMembers(), {ann, cat, dot}})
	testExec(t, s, `UPDATE rooms SET disbanded_at = ? WHERE id = 'room'`, time.Now().Add(-Retention-time.Hour).UnixMilli())
	_, err = s.Prune(ctx)
	testOK(t, "pruning the room disbanded long ago", err)
	_, err = s.Rosters(ctx, "room", []Event{m1})
	testRefused(t, "reading the roster in a room with a removed log", err, ErrExpired)
	_, err = s.Rosters(ctx, "missing", []Event{m1})
	testRefused(t, "reading the roster in a missing room", err, ErrNoRoom)
	_, err = s.Rosters(ctx, "bad id", nil)
	testRefused(t, "reading the roster in a room id with a space", err, ErrInvalid)
}
