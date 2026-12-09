package room

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"
)

// testOwner returns the stored room owner, or an empty owner and false when the room has no owner
func testOwner(t *testing.T, s *Store, room string) (string, bool) {
	t.Helper()
	owner, ok, err := s.Owner(t.Context(), room)
	testOK(t, "reading the owner for the room "+room, err)
	return owner, ok
}

// testClaimed makes the room with the test members and an owner claim by the actor at epoch 1, and gives back the Create result
func testClaimed(t *testing.T, s *Store, id, actor string, rule OwnerRule) (Room, bool, error) {
	return s.Create(t.Context(), Spec{ID: id, Name: "Room " + id, Members: testMembers(), Owner: &OwnerClaim{Epoch: 1, Actor: actor,
		Rule: rule}})
}

// testWords notes a failure unless the error is a store refusal with exactly the words given
func testWords(t *testing.T, what string, err error, want string) {
	t.Helper()
	var refusal *Refusal
	if !errors.As(err, &refusal) || refusal.Message != want {
		t.Errorf("%s: expected the refusal %q, got %v", what, want, err)
	}
}

// testPushed builds one sync from the icebath install:home for a room it shares here: the creation event and the home work record for
// epoch 1, with the digests of the roster, of the creation event and of the one span of install:home
func testPushed(t *testing.T, id string) Pushed {
	t.Helper()
	_, roster, err := seated(testMembers())
	testOK(t, "making the roster for the home work record", err)
	anchor, err := digestOf([]any{1, "system:room-created"})
	testOK(t, "making the anchor for the home work record", err)
	lineage, err := digestOf([]Span{{Authority: "install:home", Epoch: 1}})
	testOK(t, "making the lineage for the home work record", err)
	work := Evidence{Room: id, Authority: "install:home", Epoch: 1, Roster: hexSum(roster), Through: 1, Anchor: anchor, Lineage: lineage,
		Tasks: []EvidenceTask{}, Runs: []EvidenceRun{}, Limits: evidenceLimits, Revision: 1, Captured: time.UnixMilli(1000)}
	digest, err := work.digest()
	testOK(t, "making the digest for the home work record", err)
	work.Digest = digest
	return Pushed{Room: id, Name: "Shared " + id, Members: testMembers(), Authority: "install:home", Epoch: 1, Latest: 1,
		Events: []Event{{Room: id, Seq: 1, ID: "system:room-created", Actor: system(), Epoch: 1,
			Payload: Creation{Name: "Shared " + id, Members: []string{"ann", "bob"}}, At: time.UnixMilli(1000)}},
		Home: "install:home", Label: "Home", URL: "https://home.example", Profile: "default", Work: &work}
}

// testShared keeps a copy for the room that install:home shares here
func testShared(t *testing.T, s *Store, id string) {
	t.Helper()
	stored, err := s.Ingest(t.Context(), testPushed(t, id))
	testOK(t, "keeping a copy for the shared room "+id, err)
	testSame(t, "the events kept for the shared room "+id, stored, 1)
}

// An owner claim makes the claiming actor the owner for a room id with no history, and every later claim reads the stored owner through
// the owner rule behind the epoch fence. Each subtest that ports an upstream case carries the upstream test name from
// tests/contracts/gateway/test_hosted_rooms_contract.py
func TestRoomOwnerClaims(t *testing.T) {
	t.Run("test_create_room_with_an_owner_claims_it_and_claim_owner_authorizes_only_that_owner", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made, fresh, err := testClaimed(t, s, "room", "alice", nil)
		testOK(t, "making a room with an owner claim", err)
		testTrue(t, "a room made with an owner claim is new", fresh)
		testSame(t, "the epoch for a room made with an owner claim", made.Epoch, 1)
		testDeep(t, "the members in a room made with an owner claim", made.Members, testMembers())
		owner, ok := testOwner(t, s, "room")
		testTrue(t, "a room made with an owner claim has an owner", ok)
		testSame(t, "the stored owner", owner, "alice")
		owned, err := s.Owned(ctx)
		testOK(t, "listing the owned rooms", err)
		testDeep(t, "the owned rooms", owned, []string{"room"})
		testOK(t, "the owner claiming the room again", s.ClaimOwner(ctx, 1, "room", "alice", nil))
		testRefused(t, "another actor claiming the room", s.ClaimOwner(ctx, 1, "room", "bob", nil), ErrOwner)
		testRefused(t, "a claim without create on a room nobody owns", s.ClaimOwner(ctx, 1, "elsewhere", "alice", nil), ErrOwner)
		_, ok = testOwner(t, s, "elsewhere")
		testTrue(t, "a refused claim leaves the room without an owner", !ok)
		owner, _ = testOwner(t, s, "room")
		testSame(t, "the stored owner after a refused claim", owner, "alice")
	})
	t.Run("test_claims_read_the_stored_owner_through_the_owner_rule", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		var asked []string
		rule := OwnerRule(func(stored, subject string) bool {
			asked = append(asked, stored+" > "+subject)
			return stored == "basic:admin" && subject == "uid:501"
		})
		_, fresh, err := testClaimed(t, s, "room", "basic:admin", rule)
		testOK(t, "making a room owned by a sign-in stamp", err)
		testTrue(t, "the room owned by a sign-in stamp is new", fresh)
		testDeep(t, "the rule calls for an owner equal to the claiming actor", asked, []string(nil))
		testOK(t, "the host owner claiming a room that a sign-in stamp owns", s.ClaimOwner(ctx, 1, "room", "uid:501", rule))
		testDeep(t, "the rule call for the host owner, with the stored stamp first", asked, []string{"basic:admin > uid:501"})
		_, fresh, err = testClaimed(t, s, "room", "uid:501", rule)
		testOK(t, "the host owner making the same room again", err)
		testTrue(t, "the host owner gets the existing room back", !fresh)
		owner, _ := testOwner(t, s, "room")
		testSame(t, "the stored stamp after the host owner claimed the room", owner, "basic:admin")
		for _, claim := range []struct {
			actor string
			rule  OwnerRule
		}{{"uid:999999", rule}, {"uid:501", nil}} {
			testRefused(t, "the claim by "+claim.actor+" with the rule given or left out", s.ClaimOwner(ctx, 1, "room", claim.actor,
				claim.rule), ErrOwner)
			_, _, err := testClaimed(t, s, "room", claim.actor, claim.rule)
			testRefused(t, "the room made again by "+claim.actor+" with the rule given or left out", err, ErrOwner)
		}
		owner, _ = testOwner(t, s, "room")
		testSame(t, "the stored stamp after the refused claims", owner, "basic:admin")
	})
	t.Run("test_the_owner_replays_an_identical_create_and_anyone_else_is_refused", func(t *testing.T) {
		s := testStore(t)
		made, _, err := testClaimed(t, s, "room", "alice", nil)
		testOK(t, "making a room with an owner claim", err)
		again, fresh, err := testClaimed(t, s, "room", "alice", nil)
		testOK(t, "the owner making the same room again", err)
		testTrue(t, "the owner gets the existing room back", !fresh)
		testSame(t, "the newest log seq in the room made again", again.Latest, 1)
		testTrue(t, "the room made again keeps its update time", again.Updated.Equal(made.Updated))
		_, _, err = testClaimed(t, s, "room", "bob", nil)
		testRefused(t, "another actor making the same room", err, ErrOwner)
		owner, _ := testOwner(t, s, "room")
		testSame(t, "the stored owner after another actor tried to make the room", owner, "alice")
	})
	t.Run("test_an_owner_claim_never_adopts_a_room_id_with_history", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testRoom(t, s, "unowned")
		gone := testRoom(t, s, "gone")
		_, err := s.Disband(ctx, gone.Binding())
		testOK(t, "disbanding a room", err)
		aged := testRoom(t, s, "aged")
		_, err = s.Disband(ctx, aged.Binding())
		testOK(t, "disbanding a room that ages out", err)
		testExec(t, s, `UPDATE rooms SET disbanded_at = ? WHERE id = 'aged'`, time.Now().Add(-Retention-time.Hour).UnixMilli())
		removed, err := s.Prune(ctx)
		testOK(t, "removing the log for a room disbanded past the retention", err)
		testSame(t, "the rooms removed past the retention", removed, 1)
		// The claim runs first in the Create write, so a live, disbanded or retired room id refuses the owner before the room checks run
		for _, id := range []string{"unowned", "gone", "aged"} {
			_, _, err := testClaimed(t, s, id, "alice", nil)
			testRefused(t, "an owner claim on the room id "+id, err, ErrOwner)
		}
		owned, err := s.Owned(ctx)
		testOK(t, "listing the owned rooms", err)
		testSame(t, "the owned rooms after the refused claims", len(owned), 0)
	})
	t.Run("test_the_owner_claim_and_the_room_commit_or_roll_back_together", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		authority, err := s.Authority(ctx)
		testOK(t, "opening the store", err)
		testOK(t, "filling the store with live rooms", s.write(ctx, func(x *tx) error {
			for i := 0; i < maxLive; i++ {
				if _, err := x.ExecContext(ctx, `INSERT INTO rooms (id, name, members, authority, created_at, updated_at) VALUES (?, 'Filler', `+
					`'[]', ?, ?, ?)`, fmt.Sprintf("filler-%03d", i), authority, x.stamp(), x.stamp()); err != nil {
					return err
				}
			}
			return nil
		}))
		// The live room cap refuses after the claim passed, and the claim rolls back with the room
		_, _, err = testClaimed(t, s, "one-more", "alice", nil)
		testRefused(t, "an owned room past the live room cap", err, ErrFull)
		_, ok := testOwner(t, s, "one-more")
		testTrue(t, "the refused room has no owner", !ok)
		_, err = s.Room(ctx, "one-more", true)
		testRefused(t, "reading the refused room", err, ErrNoRoom)
		// The fence refuses a claim at an epoch below 1 before anything is written
		_, _, err = s.Create(ctx, Spec{ID: "fenced", Name: "Fenced", Members: testMembers(), Owner: &OwnerClaim{Epoch: 0, Actor: "alice"}})
		testRefused(t, "an owner claim at epoch 0", err, ErrInvalid)
		_, ok = testOwner(t, s, "fenced")
		testTrue(t, "the fenced room has no owner", !ok)
		_, err = s.Room(ctx, "fenced", true)
		testRefused(t, "reading the fenced room", err, ErrNoRoom)
		// A claim on a room this icebath hosts at another epoch is stale, so the fence refuses it before the owner is written
		_, _, err = s.Create(ctx, Spec{ID: "filler-000", Name: "Filler", Members: []Member{}, Owner: &OwnerClaim{Epoch: 2, Actor: "alice"}})
		testRefused(t, "an owner claim at a stale epoch", err, ErrAuthority)
		_, ok = testOwner(t, s, "filler-000")
		testTrue(t, "the room with a stale claim has no owner", !ok)
		hosted, err := s.Hosted(ctx)
		testOK(t, "listing the hosted rooms", err)
		testSame(t, "the hosted rooms after the refused claims", len(hosted), maxLive)
	})
	t.Run("a room is not made under the id of a copy another icebath shares here", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testShared(t, s, "shared")
		// The owner claim passes for an id the store never hosted, and rolls back with the refusal of the room
		_, _, err := s.Create(ctx, Spec{ID: "shared", Name: "Shared", Members: testMembers(), Owner: &OwnerClaim{Epoch: 1, Actor: "alice"}})
		testRefused(t, "making an owned room under the id of the copy", err, ErrRoomTaken)
		_, ok := testOwner(t, s, "shared")
		testTrue(t, "the id of the copy has no owner after the refused room", !ok)
		_, _, err = s.Create(ctx, Spec{ID: "shared", Name: "Shared", Members: testMembers()})
		testRefused(t, "making a room without an owner claim under the id of the copy", err, ErrRoomTaken)
		_, err = s.Room(ctx, "shared", true)
		testRefused(t, "reading the refused room", err, ErrNoRoom)
		_, err = s.Replica(ctx, "shared", false)
		testOK(t, "reading the copy after the refused rooms", err)
		// The copy is not hidden, so it is still continued here
		_, err = s.Promote(ctx, "shared", "", "carol")
		testOK(t, "promoting the copy after the refused rooms", err)
		owner, _ := testOwner(t, s, "shared")
		testSame(t, "the owner of the promoted copy", owner, "carol")
	})
	t.Run("test_owner_claims_stay_in_their_profile", func(t *testing.T) {
		s, other := testStore(t), testStore(t)
		ctx := t.Context()
		_, _, err := testClaimed(t, s, "room", "alice", nil)
		testOK(t, "making an owned room in one rooms file", err)
		_, ok := testOwner(t, other, "room")
		testTrue(t, "a rooms file in another folder has no owner for the room", !ok)
		owned, err := other.Owned(ctx)
		testOK(t, "listing the owned rooms in another folder", err)
		testSame(t, "the owned rooms in another folder", len(owned), 0)
		testRefused(t, "claiming the room through the rooms file in another folder", other.ClaimOwner(ctx, 1, "room", "alice", nil), ErrOwner)
	})
	t.Run("test_claim_owner_checks_the_epoch_before_the_owner", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		_, _, err := testClaimed(t, s, "room", "alice", nil)
		testOK(t, "making an owned room", err)
		testRefused(t, "the owner claiming at a stale epoch", s.ClaimOwner(ctx, 2, "room", "alice", nil), ErrAuthority)
		testRefused(t, "another actor claiming at a stale epoch", s.ClaimOwner(ctx, 2, "room", "bob", nil), ErrAuthority)
		testRefused(t, "the owner claiming at epoch 0", s.ClaimOwner(ctx, 0, "room", "alice", nil), ErrInvalid)
		_, err = s.Demote(ctx, "room", "install:elsewhere", 2)
		testOK(t, "giving the room up to another icebath", err)
		for _, epoch := range []int64{1, 2} {
			testRefused(t, fmt.Sprintf("the owner claiming at epoch %d after another icebath took the room", epoch),
				s.ClaimOwner(ctx, epoch, "room", "alice", nil), ErrAuthority)
		}
	})
	t.Run("a claim needs a well formed room id and actor", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		_, _, err := testClaimed(t, s, "room", "alice", nil)
		testOK(t, "making an owned room", err)
		for _, claim := range []struct{ what, room, actor string }{
			{"a room id with a space", "bad id", "alice"},
			{"an empty actor", "room", ""},
			{"an actor over the byte limit", "room", strings.Repeat("a", maxOwner+1)},
			{"an actor that is not text", "room", "alice\xff"},
		} {
			testRefused(t, "a claim with "+claim.what, s.ClaimOwner(ctx, 1, claim.room, claim.actor, nil), ErrInvalid)
		}
		testOK(t, "a claim on a room id with spaces around it", s.ClaimOwner(ctx, 1, " room ", "alice", nil))
		_, _, err = testClaimed(t, s, "fresh", strings.Repeat("a", maxOwner+1), nil)
		testRefused(t, "making a room with an actor over the byte limit", err, ErrInvalid)
		_, err = s.Room(ctx, "fresh", false)
		testRefused(t, "reading the room refused for its actor", err, ErrNoRoom)
		_, _, err = testClaimed(t, s, "long", strings.Repeat("a", maxOwner), nil)
		testOK(t, "making a room with an actor at the byte limit", err)
	})
}

// A transport binding is written once for its session behind the epoch fence, and a different binding is refused byte for byte
func TestTransportBindings(t *testing.T) {
	first := `{"owner": "alice", "selector": {"room_id": "room"}}`
	t.Run("test_bind_transport_is_insert_if_absent_and_refuses_a_different_binding", func(t *testing.T) {
		s, other := testStore(t), testStore(t)
		ctx := t.Context()
		testRoom(t, s, "room")
		testOK(t, "binding a session", s.BindTransport(ctx, 1, "room", "room_session", first))
		testOK(t, "binding the session again with the same binding", s.BindTransport(ctx, 1, "room", "room_session", first))
		for _, binding := range []string{`{"owner": "bob", "selector": {"room_id": "room"}}`, strings.ReplaceAll(first, " ", "")} {
			testRefused(t, "binding the session to "+binding, s.BindTransport(ctx, 1, "room", "room_session", binding), ErrOwner)
		}
		bound, ok, err := s.Transport(ctx, "room_session")
		testOK(t, "reading the session binding", err)
		testTrue(t, "the session has a binding", ok)
		testSame(t, "the session binding", bound, first)
		_, ok, err = s.Transport(ctx, "other")
		testOK(t, "reading a session without a binding", err)
		testTrue(t, "a session without a binding reads false", !ok)
		_, ok, err = other.Transport(ctx, "room_session")
		testOK(t, "reading the session through the rooms file in another folder", err)
		testTrue(t, "the rooms file in another folder has no binding for the session", !ok)
		testOK(t, "binding a session for a room missing from the store", s.BindTransport(ctx, 1, "missing", "s-missing", "{}"))
	})
	t.Run("test_bind_transport_under_a_stale_epoch_writes_nothing", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testRoom(t, s, "room")
		testRefused(t, "binding under a stale epoch", s.BindTransport(ctx, 2, "room", "s-1", "{}"), ErrAuthority)
		testRefused(t, "binding under epoch 0", s.BindTransport(ctx, 0, "room", "s-1", "{}"), ErrInvalid)
		_, err := s.Demote(ctx, "room", "install:elsewhere", 2)
		testOK(t, "giving the room up to another icebath", err)
		testRefused(t, "binding after another icebath took the room", s.BindTransport(ctx, 2, "room", "s-1", "{}"), ErrAuthority)
		_, ok, err := s.Transport(ctx, "s-1")
		testOK(t, "reading the session binding", err)
		testTrue(t, "the refused bindings wrote nothing", !ok)
	})
	t.Run("test_a_binding_that_dies_at_publication_leaves_nothing", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testRoom(t, s, "room")
		dead, cancel := context.WithCancel(ctx)
		cancel()
		err := s.BindTransport(dead, 1, "room", "s", "{}")
		testTrue(t, "a binding written on a cancelled context fails with the cancellation", errors.Is(err, context.Canceled))
		_, ok, err := s.Transport(ctx, "s")
		testOK(t, "reading the session binding after the failed write", err)
		testTrue(t, "the failed write left the session without a binding", !ok)
		testOK(t, "binding the session after the failed write", s.BindTransport(ctx, 1, "room", "s", "{}"))
		bound, _, err := s.Transport(ctx, "s")
		testOK(t, "reading the session binding", err)
		testSame(t, "the session binding after the failed write", bound, "{}")
	})
	t.Run("a binding needs a room id, a session and text within the limit", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testRoom(t, s, "room")
		for _, bind := range []struct{ what, room, session, binding string }{
			{"a room id with a space", "bad id", "s", "{}"},
			{"an empty session", "room", "", "{}"},
			{"a session over the byte limit", "room", strings.Repeat("s", maxOwner+1), "{}"},
			{"a binding over the byte limit", "room", "s", strings.Repeat("b", maxBinding+1)},
			{"a binding that is not text", "room", "s", "{\xff}"},
		} {
			testRefused(t, "binding with "+bind.what, s.BindTransport(ctx, 1, bind.room, bind.session, bind.binding), ErrInvalid)
		}
		testOK(t, "binding text at the byte limit", s.BindTransport(ctx, 1, "room", "s", strings.Repeat("b", maxBinding)))
	})
	t.Run("pruning a disbanded room forgets the bindings of the sessions it noted", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		gone := testRoom(t, s, "room")
		testRoom(t, s, "kept")
		for _, seat := range [][3]string{{"room", "ann", "s-1"}, {"room", "bob", "s-2"}, {"kept", "ann", "s-3"}} {
			testOK(t, "binding the session "+seat[2], s.BindTransport(ctx, 1, seat[0], seat[2], `{"room":"`+seat[0]+`"}`))
			testOK(t, "noting the session "+seat[2], s.Seat(ctx, seat[0], seat[1], seat[2]))
		}
		_, err := s.Disband(ctx, gone.Binding())
		testOK(t, "disbanding the room", err)
		testSame(t, "the bindings kept while the disbanded room is kept", testValue[int](t, s, `SELECT COUNT(*) FROM transports`), 3)
		testExec(t, s, `UPDATE rooms SET disbanded_at = 1 WHERE id = 'room'`)
		_, err = s.Prune(ctx)
		testOK(t, "removing the room past its time", err)
		testSame(t, "the bindings that outlive the removed room", testValue[string](t, s,
			`SELECT group_concat(session) FROM (SELECT session FROM transports ORDER BY session)`), "s-3")
	})
	t.Run("shedding a room given up to another icebath forgets the bindings of the sessions it noted", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testRoom(t, s, "room")
		testRoom(t, s, "kept")
		for _, seat := range [][3]string{{"room", "ann", "s-1"}, {"room", "bob", "s-2"}, {"kept", "ann", "s-3"}} {
			testOK(t, "binding the session "+seat[2], s.BindTransport(ctx, 1, seat[0], seat[2], `{"room":"`+seat[0]+`"}`))
			testOK(t, "noting the session "+seat[2], s.Seat(ctx, seat[0], seat[1], seat[2]))
		}
		_, err := s.Demote(ctx, "room", "install:elsewhere", 2)
		testOK(t, "giving the room up to another icebath", err)
		testSame(t, "the bindings kept while the given up room is kept", testValue[int](t, s, `SELECT COUNT(*) FROM transports`), 3)
		testOK(t, "shedding the room", s.Shed(ctx, "room"))
		testSame(t, "the bindings that outlive the shed room", testValue[string](t, s,
			`SELECT group_concat(session) FROM (SELECT session FROM transports ORDER BY session)`), "s-3")
		testSame(t, "the sessions the shed room noted", testValue[int](t, s, `SELECT COUNT(*) FROM sessions WHERE room_id = 'room'`), 0)
	})
}

// A probe answers from the rooms file without making it, reshaping it or waiting on a writer
func TestOwnerProbes(t *testing.T) {
	t.Run("test_probe_room_owner_answers_from_the_bound_profile_without_creating_its_store", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		found, err := s.ProbeOwner(ctx, "room")
		testOK(t, "probing a rooms file that was never made", err)
		testTrue(t, "a rooms file that was never made has no owner", !found)
		_, err = os.Stat(s.path())
		testTrue(t, "the probe leaves the missing rooms file missing", errors.Is(err, fs.ErrNotExist))
		_, _, err = testClaimed(t, s, "room", "alice", nil)
		testOK(t, "making an owned room", err)
		testRoom(t, s, "plain")
		for _, probe := range []struct {
			room  string
			owned bool
		}{{"room", true}, {"other", false}, {"plain", false}} {
			found, err := s.ProbeOwner(ctx, probe.room)
			testOK(t, "probing the owner for the room "+probe.room, err)
			testSame(t, "the probe answer for the room "+probe.room, found, probe.owned)
		}
	})
	t.Run("test_probe_hosted_room_sees_live_rooms_of_its_file_only", func(t *testing.T) {
		s, other := testStore(t), testStore(t)
		ctx := t.Context()
		found, err := s.ProbeRoom(ctx, "room")
		testOK(t, "probing a rooms file that was never made", err)
		testTrue(t, "a rooms file that was never made has no room", !found)
		_, err = os.Stat(s.path())
		testTrue(t, "the room probe leaves the missing rooms file missing", errors.Is(err, fs.ErrNotExist))
		made := testRoom(t, s, "room")
		testRoom(t, other, "elsewhere")
		for _, probe := range []struct {
			room string
			live bool
		}{{"room", true}, {"elsewhere", false}, {"other", false}} {
			found, err := s.ProbeRoom(ctx, probe.room)
			testOK(t, "probing the room "+probe.room, err)
			testSame(t, "the probe answer for the room "+probe.room, found, probe.live)
		}
		_, err = s.Disband(ctx, made.Binding())
		testOK(t, "disbanding the room", err)
		found, err = s.ProbeRoom(ctx, "room")
		testOK(t, "probing a disbanded room", err)
		testTrue(t, "a disbanded room is not live for the probe", !found)
	})
	t.Run("a rooms file that a writer locks answers the probe with ErrProbe", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		testOK(t, "making the rooms folder", os.MkdirAll(s.Folder(), 0o700))
		holder, err := sql.Open("sqlite", s.path())
		testOK(t, "opening the rooms file from another connection", err)
		t.Cleanup(func() { holder.Close() })
		_, err = holder.ExecContext(ctx, `CREATE TABLE unrelated (id INTEGER PRIMARY KEY)`)
		testOK(t, "making a rooms file without the owners and rooms tables", err)
		found, err := s.ProbeOwner(ctx, "room")
		testOK(t, "probing a file without the owners table", err)
		testTrue(t, "a file without the owners table has no owner", !found)
		found, err = s.ProbeRoom(ctx, "room")
		testOK(t, "probing a file without the rooms table", err)
		testTrue(t, "a file without the rooms table has no room", !found)
		_, err = holder.ExecContext(ctx, `CREATE TABLE owners (room_id TEXT PRIMARY KEY, owner TEXT NOT NULL);
CREATE TABLE rooms (id TEXT PRIMARY KEY, disbanded_at INTEGER);
INSERT INTO owners (room_id, owner) VALUES ('room', 'alice');
INSERT INTO rooms (id, disbanded_at) VALUES ('room', NULL);`)
		testOK(t, "adding the owners and rooms tables", err)
		conn, err := holder.Conn(ctx)
		testOK(t, "pinning a connection for the lock", err)
		t.Cleanup(func() { conn.Close() })
		// The file keeps a delete journal, so an exclusive write lock keeps every reader out until it is released
		_, err = conn.ExecContext(ctx, `BEGIN EXCLUSIVE`)
		testOK(t, "taking the exclusive write lock", err)
		_, err = s.ProbeOwner(ctx, "room")
		testRefused(t, "probing the owner while a writer locks the file", err, ErrProbe)
		testWords(t, "the owner probe refusal", err, "Room owners can't be checked right now. Try again in a moment.")
		_, err = s.ProbeRoom(ctx, "room")
		testRefused(t, "probing the room while a writer locks the file", err, ErrProbe)
		testWords(t, "the room probe refusal", err, "Rooms can't be checked right now. Try again in a moment.")
		_, err = conn.ExecContext(ctx, `ROLLBACK`)
		testOK(t, "releasing the write lock", err)
		found, err = s.ProbeOwner(ctx, "room")
		testOK(t, "probing the owner after the lock was released", err)
		testTrue(t, "the owner probe answers once the lock is released", found)
		found, err = s.ProbeRoom(ctx, "room")
		testOK(t, "probing the room after the lock was released", err)
		testTrue(t, "the room probe answers once the lock is released", found)
	})
	t.Run("a rooms file in a folder whose name holds ?, # and an escape answers the probe from that file", func(t *testing.T) {
		s, _ := testOddStore(t)
		ctx := t.Context()
		_, _, err := testClaimed(t, s, "room", "alice", nil)
		testOK(t, "making an owned room", err)
		found, err := s.ProbeOwner(ctx, "room")
		testOK(t, "probing the owner for the room", err)
		testTrue(t, "the probe finds the owner the file holds", found)
		found, err = s.ProbeRoom(ctx, "room")
		testOK(t, "probing the room", err)
		testTrue(t, "the probe finds the live room the file holds", found)
	})
}

// Promote continues a shared room copy as a room this icebath hosts at the next epoch. It writes the owner only when none is stored,
// drops the router call claims, keeps the home work record as a past host record and refuses a room id the store knows
func TestPromoteClaimsTheCopy(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	self, err := s.Authority(ctx)
	testOK(t, "opening the store", err)
	t.Run("the promoted room gets the owner, a fresh router claim key and a past host record", func(t *testing.T) {
		testShared(t, s, "copy")
		held, err := s.ClaimRouter(ctx, "copy", "user:one", "router-a", time.Now().Add(time.Hour))
		testOK(t, "claiming the router call for the copy", err)
		testTrue(t, "the router call claim for the copy", held)
		promoted, err := s.Promote(ctx, "copy", "The home went away.", "carol")
		testOK(t, "promoting the copy", err)
		testSame(t, "the host for the promoted room", promoted.Authority, self)
		testSame(t, "the epoch for the promoted room", promoted.Epoch, 2)
		testSame(t, "the newest log seq in the promoted room", promoted.Latest, 2)
		owner, ok := testOwner(t, s, "copy")
		testTrue(t, "the promoted room has an owner", ok)
		testSame(t, "the promoted room owner", owner, "carol")
		testSame(t, "the router call claims left for the promoted room",
			testValue[int](t, s, `SELECT COUNT(*) FROM router_claims WHERE room_id = 'copy'`), 0)
		held, err = s.ClaimRouter(ctx, "copy", "user:one", "router-b", time.Now().Add(time.Hour))
		testOK(t, "claiming the router call after the promotion", err)
		testTrue(t, "another owner takes the router call after the promotion", held)
		testSame(t, "the home work record after the promotion", testValue[string](t, s, `SELECT disposition FROM work WHERE room_id = `+
			`'copy' AND authority = 'install:home' AND epoch = 1`), "historical")
		testSame(t, "the work record for the new epoch", testValue[string](t, s, `SELECT disposition FROM work WHERE room_id = 'copy' `+
			`AND authority = ? AND epoch = 2`, self), "current")
		_, err = s.Replica(ctx, "copy", true)
		testRefused(t, "reading the copy after the promotion", err, ErrNoRoom)
	})
	t.Run("a stored owner stays and an empty owner leaves the room unowned", func(t *testing.T) {
		testShared(t, s, "kept")
		testExec(t, s, `INSERT INTO owners (room_id, owner) VALUES ('kept', 'dave')`)
		_, err := s.Promote(ctx, "kept", "", "carol")
		testOK(t, "promoting a copy with a stored owner", err)
		owner, _ := testOwner(t, s, "kept")
		testSame(t, "the owner after promoting a copy with a stored owner", owner, "dave")
		testShared(t, s, "plain")
		_, err = s.Promote(ctx, "plain", "", "")
		testOK(t, "promoting a copy without an owner", err)
		_, ok := testOwner(t, s, "plain")
		testTrue(t, "a promotion without an owner leaves the room unowned", !ok)
	})
	t.Run("an owner over the byte limit is refused before the copy changes", func(t *testing.T) {
		testShared(t, s, "long")
		_, err := s.Promote(ctx, "long", "", strings.Repeat("o", maxOwner+1))
		testRefused(t, "promoting with an owner over the byte limit", err, ErrInvalid)
		_, err = s.Replica(ctx, "long", false)
		testOK(t, "reading the copy after the refused promotion", err)
	})
	t.Run("a room id the store knows as live, disbanded or retired is refused", func(t *testing.T) {
		for _, id := range []string{"live-here", "gone-here", "retired-here"} {
			testShared(t, s, id)
		}
		// Create refuses a room under the id of a copy, so the local rooms beside the copies are written into the file directly
		testExec(t, s, `INSERT INTO rooms (id, name, members, authority, created_at, updated_at) VALUES ('live-here', 'Room live-here', `+
			`'[]', ?, ?, ?)`, self, testPast(), testPast())
		testExec(t, s, `INSERT INTO rooms (id, name, members, authority, created_at, updated_at, disbanded_at) VALUES ('gone-here', `+
			`'Room gone-here', '[]', ?, ?, ?, ?)`, self, testPast(), testPast(), testPast())
		testExec(t, s, `INSERT INTO retired (room_id, retired_at) VALUES ('retired-here', ?)`, testPast())
		for _, id := range []string{"live-here", "gone-here", "retired-here"} {
			_, err := s.Promote(ctx, id, "", "carol")
			testRefused(t, "promoting the copy "+id, err, ErrRoomTaken)
			_, err = s.Replica(ctx, id, false)
			testOK(t, "reading the copy "+id+" after the refused promotion", err)
			_, ok := testOwner(t, s, id)
			testTrue(t, "the room "+id+" has no owner after the refused promotion", !ok)
		}
	})
}
